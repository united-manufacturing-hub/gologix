package gologix

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"time"
)

const (
	connSizeLargeDefault    = 4000   // default large connection size
	connSizeStandardDefault = 511    // default small connection size
	connSizeStandardMax     = 511    // maximum size of connection for standard
	portDefault             = 44818  // default CIP port
	vendorIdDefault         = 0x9999 // default vendor id. Used to prevent vendor ID conflicts
	socketTimeoutDefault    = time.Second * 10
	rpiDefault              = time.Millisecond * 2500
)

func (client *Client) startConnect() error {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	switch client.connStatus {
	case connectionStatusConnected:
		return fmt.Errorf("already connected")
	case connectionStatusConnecting:
		return fmt.Errorf("connection is already in progress")
	case connectionStatusDisconnecting:
		return fmt.Errorf("connection is currently disconnecting")
	case connectionStatusDisconnected:
		client.connStatus = connectionStatusConnecting
		return nil
	default:
		return fmt.Errorf("unknown connection status: %d", client.connStatus)
	}
}

// Connect establishes a CIP connection to the PLC.
//
// The client must be created with NewClient() before calling Connect().
// Connection parameters like IP address, port, path, and timeouts should be
// configured on the client before connecting.
//
// Example:
//
//	client := gologix.NewClient("192.168.1.100")
//
//	// Optional: configure non-default settings
//	client.Controller.Port = 44818
//	client.SocketTimeout = time.Second * 30
//
//	err := client.Connect()
//	if err != nil {
//	    log.Fatal("Failed to connect:", err)
//	}
//	defer client.Disconnect()  // Always disconnect when done
//
// Connect can be called multiple times safely - if already connected, it returns an error.
// Use Connected() to check connection status, or enable AutoConnect for automatic reconnection.
//
// For devices that aren't in a ControlLogix/CompactLogix rack (like Micro800 series),
// you may need to set an empty path: client.Controller.Path = &bytes.Buffer{}
//
// Returns an error if the connection fails due to network issues, invalid configuration,
// PLC unavailability, or CIP protocol errors.
func (client *Client) Connect() error {
	err := client.startConnect()
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			// Close the socket here or it is unreachable: the caller's
			// Disconnect refuses when connStatus is disconnected, so it never
			// reaches its own conn.Close, and the next Connect overwrites the
			// field. Every error return below the dial arrives here.
			if client.conn != nil {
				_ = client.conn.Close()
			}
			client.mutex.Lock()
			client.connStatus = connectionStatusDisconnected
			client.mutex.Unlock()
		}
		if success {
			client.mutex.Lock()
			client.connStatus = connectionStatusConnected
			client.mutex.Unlock()
		}
	}()

	if client.Logger != nil {
		if !client.logger_ip_set {
			if cl, ok := client.Logger.(LoggerInterfaceWith); ok && cl != nil {
				client.Logger = cl.With(slog.String("controllerIp", client.Controller.IpAddress))
			}
			client.logger_ip_set = true
		}
	}
	if client.ConnectionSize == 0 {
		client.ConnectionSize = connSizeLargeDefault
	}

	if client.Controller.Port == 0 {
		client.Controller.Port = portDefault
	}
	if client.Controller.VendorId == 0 {
		client.Controller.VendorId = vendorIdDefault
	}
	if client.SocketTimeout == 0 {
		client.SocketTimeout = socketTimeoutDefault
	}
	if client.RPI == 0 {
		client.RPI = rpiDefault
	}
	client.sequenceNumber.Add(uint32(time.Now().UnixMilli()))

	// default path is back plane -> slot 0
	if client.Controller.Path == nil {
		client.Controller.Path, err = Serialize(CIPPort{PortNo: 1}, CIPAddress(0))
		if err != nil {
			msg := "cannot setup default path"
			client.Logger.Error(msg, slog.Any("err", err))
			return fmt.Errorf("%s: %w", msg, err)
		}
	}

	if client.ioi_cache == nil {
		client.ioi_cache = make(map[string]*tagIOI)
	}

	address := fmt.Sprintf("%s:%v", client.Controller.IpAddress, client.Controller.Port)
	client.conn, err = net.DialTimeout("tcp", address, client.SocketTimeout)
	if err != nil {
		msg := "cannot connect to controller"
		client.Logger.Error(msg, slog.Any("err", err))
		return fmt.Errorf("%s: %w", msg, err)
	}

	err = client.registerSession()
	if err != nil {
		return err
	}

	if client.ConnectionSize > connSizeStandardMax {
		item, err := client.newForwardOpenLarge()
		if err != nil {
			return err
		}
		err = client.forwardOpen(item)
		if err != nil {
			if !isConnectionSizeRefusal(err) {
				client.Logger.Error("large forward open refused", slog.Any("err", err))
				return err
			}
			client.Logger.Warn("Large forward open failed. Not all devices support this.  Falling back to standard forward open", slog.Any("err", err))
			client.ConnectionSize = connSizeStandardDefault
		}
	}
	if client.ConnectionSize <= connSizeStandardMax {
		item, err := client.newForwardOpenStandard()
		if err != nil {
			return err
		}
		err = client.forwardOpen(item)
		if err != nil {
			client.Logger.Error("unable to open connection", slog.Any("err", err))
			return err
		}
	}

	success = true
	if client.KeepAliveAutoStart {
		go client.KeepAlive()
	}
	return nil
}

func (client *Client) Connected() bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return client.connStatus == connectionStatusConnected
}

func (client *Client) registerSession() error {
	reg_msg := msgCIPRegister{
		ProtocolVersion: 1,
		OptionFlag:      0,
	}

	header, _, err := client.send_recv_data(context.Background(), cipCommandRegisterSession, reg_msg)
	if err != nil {
		msg := "cannot get connect response"
		client.Logger.Error(msg, slog.Any("err", err))
		return fmt.Errorf("%s: %w", msg, err)
	}
	client.SessionHandle = header.SessionHandle
	client.Logger.Info("Session connected", slog.Any("sessionHandle", client.SessionHandle))
	return nil
}

func (client *Client) KeepAlive() {
	if !client.KeepAliveAutoStart || client.SocketTimeout == 0 {
		return
	}
	if client.keepAliveRunning {
		err := errors.New("keepalive already running")
		client.Logger.Warn(err.Error())
	}
	client.Logger.Debug("starting keep alive")
	client.cancel_keepalive = make(chan struct{})
	client.keepAliveRunning = true
	defer func() { client.keepAliveRunning = false }()

	originalProps, err := client.GetAttrList(CipObject_ControllerInfo, 1, client.KeepAliveProps...)
	if err != nil {
		client.Logger.Error(
			"initial keep alive property get failed",
			slog.Any("client.KeepAliveProps", client.KeepAliveProps),
			slog.Any("err", err),
		)
		return
	}

	if client.KeepAlivePollTags {
		err = client.ListAllTags(0)
		if err != nil {
			client.Logger.Error("keepalive list tags failed", slog.Any("err", err))
			return
		}
	}

	t := time.NewTicker(client.KeepAliveFrequency)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if !client.Connected() {
				client.Logger.Warn("keepalive failed. not connected")
				return
			}

			newProps, err := client.GetAttrList(CipObject_ControllerInfo, 1, client.KeepAliveProps...)
			if err != nil {
				client.Logger.Error("keepalive failed", slog.Any("err", err))
				err = client.Disconnect()
				if err != nil {
					client.Logger.Warn("keepalive disconnect failed", slog.Any("err", err))
				}
				return
			}
			if !slices.Equal(newProps.Rest(), originalProps.Rest()) {
				if client.KeepAlivePollTags {
					client.Logger.Debug(
						"controller change detected. re-analyzing types",
						slog.Any("originalProps", originalProps.Rest()),
						slog.Any("newProps", newProps.Rest()),
					)
					err := client.ListAllTags(0)
					if err != nil {
						client.Logger.Warn("keepalive list tags failed.", "error", err)
						return
					}
				} else {
					client.Logger.Debug(
						"controller change detected.",
						slog.Any("originalProps", originalProps.Rest()),
						slog.Any("newProps", newProps.Rest()),
					)
				}
				originalProps = newProps
			}

		case <-client.cancel_keepalive:
			client.KeepAliveAutoStart = false
			return
		}
	}
}

type msgPreItemData struct {
	Handle  uint32
	Timeout uint16
}

type msgCIPMessageRouterResponse struct {
	Service   CIPService
	Reserved  byte      // always 0
	Status    CIPStatus // result status
	StatusLen byte      // additional result word count - can be zero
}

type msgEIPForwardClose struct {
	Service                CIPService
	PathSize               byte
	ClassType              byte
	Class                  byte
	InstanceType           byte
	Instance               byte
	Priority               byte
	TimeoutTicks           byte
	ConnectionSerialNumber uint16
	VendorID               uint16
	OriginatorSerialNumber uint32
	ConnPathSize           byte
}

// message for opening either a large or standard connection
// in this message T is for target and O is for originator so
// TO is target -> originator and OT is originator -> target
type cipForwardOpen[T uint16 | uint32] struct {
	Service      CIPService
	PathSize     byte // length in words
	ClassType    cipClassSize
	Class        byte
	InstanceType cipInstanceSize
	Instance     byte

	Priority               byte // 0x0A means normal multiplier (about 1 second)
	TimeoutTicks           byte // number of "priority" ticks (Ex: 0x0E = 14 * Priority = ~1 sec => ~ 14 seconds.)
	OTConnectionID         uint32
	TOConnectionID         uint32
	ConnectionSerialNumber uint16
	VendorID               uint16
	OriginatorSerialNumber uint32
	Multiplier             uint32
	OtRpi                  uint32
	OTNetworkConnParams    T // uint16 if standard, uint32 if large
	ToRpi                  uint32
	TONetworkConnParams    T // uint16 if standard, uint32 if large
	TransportTrigger       byte
	ConnPathSize           byte
}

func (client *Client) newForwardOpenLarge() (CIPItem, error) {
	item := CIPItem{Header: cipItemHeader{ID: cipItem_UnconnectedData}}
	if client.ConnectionSize == 0 {
		client.ConnectionSize = connSizeLargeDefault
	}
	if client.ConnectionSize <= connSizeStandardMax {
		client.Logger.Info(
			"The size could be a standard connection",
			slog.Any("standardMaxSize", connSizeStandardMax),
			slog.Any("size", client.ConnectionSize),
		)
	}

	path, err := Serialize(
		client.Controller.Path,
		CipObject_MessageRouter,
		CIPInstance(1),
	)
	if err != nil {
		return item, fmt.Errorf("couldn't build path. %w", err)
	}

	client.ConnectionSerialNumber = uint16(client.sequenceNumber.Add(1))
	const (
		redundantOwner     uint32 = 0 // 0 = no-redundant, 1 = redundant
		connectionType     uint32 = 2 // 0 = null, 1 = multicast, 2 = point to point, 3 = reserved
		priority           uint32 = 0 // 0 = low, 1 = high, 2 = scheduled, 3 = urgent
		connectionSizeType uint32 = 1 // 1 = variable, 0 = fixed
	)
	connectionParameters := uint32(
		redundantOwner<<31 |
			connectionType<<29 |
			priority<<26 |
			connectionSizeType<<25 |
			uint32(client.ConnectionSize),
	)

	var msg cipForwardOpen[uint32]
	msg.Service = CIPService_LargeForwardOpen
	// this next section is the path
	msg.PathSize = 0x02
	msg.ClassType = cipClass_8bit
	msg.Class = byte(CipObject_ConnectionManager)
	msg.InstanceType = cipInstance_8bit
	msg.Instance = 0x01
	// this next section is the path
	msg.Priority = 0x0A
	msg.TimeoutTicks = 0x0E
	msg.OTConnectionID = client.sequenceNumber.Add(1) // pyLogix always uses 0x20000002
	msg.TOConnectionID = client.sequenceNumber.Add(1)
	msg.ConnectionSerialNumber = client.ConnectionSerialNumber
	msg.VendorID = client.VendorId
	msg.OriginatorSerialNumber = client.SerialNumber
	msg.Multiplier = 0x03
	msg.OtRpi = uint32(client.RPI / time.Microsecond)
	msg.OTNetworkConnParams = connectionParameters
	msg.ToRpi = uint32(client.RPI / time.Microsecond)
	msg.TONetworkConnParams = connectionParameters
	msg.TransportTrigger = 0xA3
	msg.ConnPathSize = byte(path.Len() / 2)

	err = item.Serialize(msg)
	if err != nil {
		return item, fmt.Errorf("error serializing forward open message. %w", err)
	}

	err = item.Serialize(path.Bytes())
	if err != nil {
		return item, fmt.Errorf("error serializing forward open path. %w", err)
	}
	return item, nil
}

type msgCIPRegister struct {
	ProtocolVersion uint16
	OptionFlag      uint16
}

func (client *Client) newForwardOpenStandard() (CIPItem, error) {
	if client.ConnectionSize == 0 {
		client.ConnectionSize = connSizeStandardDefault
	}
	if client.ConnectionSize > connSizeStandardMax {
		client.Logger.Warn(
			"connection size too large. resetting to max size",
			slog.Any("oldConnectionSize", client.ConnectionSize),
			slog.Any("newConnectionSize", connSizeStandardMax),
		)
		client.ConnectionSize = connSizeStandardMax
	}
	item := CIPItem{Header: cipItemHeader{ID: cipItem_UnconnectedData}}

	path, err := Serialize(
		client.Controller.Path,
		CipObject_MessageRouter,
		CIPInstance(1),
	)
	if err != nil {
		return item, fmt.Errorf("couldn't build path. %w", err)
	}

	client.ConnectionSerialNumber = uint16(client.sequenceNumber.Add(1))
	const (
		redundantOwner     uint16 = 0 // 0 = no-redundant, 1 = redundant
		connectionType     uint16 = 2 // 0 = null, 1 = multicast, 2 = point to point, 3 = reserved
		priority           uint16 = 0 // 0 = low, 1 = high, 2 = scheduled, 3 = urgent
		connectionSizeType uint16 = 1 // 1 = variable, 0 = fixed
	)
	connectionParameters := uint16(
		redundantOwner<<15 |
			connectionType<<13 |
			priority<<10 |
			connectionSizeType<<9 |
			client.ConnectionSize,
	)

	var msg cipForwardOpen[uint16]
	msg.Service = CIPService_ForwardOpen
	// this next section is the path
	msg.PathSize = 0x02
	msg.ClassType = cipClass_8bit
	msg.Class = byte(CipObject_ConnectionManager)
	msg.InstanceType = cipInstance_8bit
	msg.Instance = 0x01
	// end of path
	msg.Priority = 0x07
	msg.TimeoutTicks = 0xE9
	msg.OTConnectionID = client.sequenceNumber.Add(1)
	msg.TOConnectionID = client.sequenceNumber.Add(1)
	msg.ConnectionSerialNumber = client.ConnectionSerialNumber
	msg.VendorID = client.VendorId
	msg.OriginatorSerialNumber = client.SerialNumber
	msg.Multiplier = 0x00
	msg.OtRpi = uint32(client.RPI / time.Microsecond)
	msg.OTNetworkConnParams = connectionParameters
	msg.ToRpi = uint32(client.RPI / time.Microsecond)
	msg.TONetworkConnParams = connectionParameters
	msg.TransportTrigger = 0xA3
	msg.ConnPathSize = byte(path.Len() / 2)
	err = item.Serialize(msg)
	if err != nil {
		return item, fmt.Errorf("error serializing forward open message. %w", err)
	}
	err = item.Serialize(path.Bytes())
	if err != nil {
		return item, fmt.Errorf("error serializing forward open path. %w", err)
	}

	return item, nil
}

func (client *Client) forwardOpen(forwardOpenMsg CIPItem) error {
	reqItems := make([]CIPItem, 2)
	reqItems[0] = CIPItem{Header: cipItemHeader{ID: cipItem_Null}}
	reqItems[1] = forwardOpenMsg
	itemData, err := serializeItems(reqItems)
	if err != nil {
		client.Logger.Error("error serializing items", slog.Any("err", err))
		return err
	}

	header, data, err := client.send_recv_data(context.Background(), cipCommandSendRRData, itemData)
	if err != nil {
		client.Logger.Error("error sending data", slog.Any("err", err))
		return err
	}

	items, err := client.parseResponse(&header, data)
	if err != nil {
		client.Logger.Error("error parsing response", slog.Any("err", err))
		return err
	}

	respContent := msgCipForwardOpenReply{}
	err = items[1].DeSerialize(&respContent)
	if err != nil {
		client.Logger.Error("error deserializing forward open response", slog.Any("err", err))
		return fmt.Errorf("error deserializing forward open response content. %w", err)
	}

	client.OTNetworkConnectionID = respContent.OtNetworkConnectionId

	client.Logger.Info(
		"successfully opened connection",
		slog.Any("ConnectionSize", uint32(client.ConnectionSize)),
		slog.Any("OTNetworkConnectionId", respContent.OtNetworkConnectionId),
	)

	return nil
}

type msgCipForwardOpenReply struct {
	OtNetworkConnectionId  uint32
	TOConnectionId         uint32
	ConnectionSerialNumber uint16
	OriginatorVendorId     uint16
	OriginatorSerialNumber uint32
	OTApiNs                uint32
	TOApiNs                uint32
	ApplicationReply       uint8
	Reserved               uint8
}

type msgEIPForwardOpen_Standard_Reply struct {
	Service                CIPService
	Reserved               byte
	Status                 CIPStatus
	StatusLen              byte
	OTConnectionID         uint32
	TOConnectionID         uint32
	ConnectionSerialNumber uint16
	VendorID               uint16
	OriginatorSerialNumber uint32
	OTApi                  uint32
	TOApi                  uint32
	ReplySize              byte
	Reserved2              byte
}

func (client *Client) checkConnection() error {
	if !client.Connected() {
		if client.AutoConnect {
			err := client.Connect()
			if err != nil {
				return fmt.Errorf("not connected and connect attempt failed: %w", err)
			}
		} else {
			return fmt.Errorf("not connected and AutoConnect not enabled")
		}
	}
	return nil
}

func (client *Client) parseResponse(header *eipHeader, data *bytes.Buffer) ([]CIPItem, error) {
	if header.Status != 0 {
		return nil, fmt.Errorf("forward open failed. status: %v", header.Status)
	}

	preItem := msgPreItemData{}
	err := binary.Read(data, binary.LittleEndian, &preItem)
	if err != nil {
		return nil, fmt.Errorf("problem reading items header from forward open request. %w", err)
	}

	items, err := readItems(data)
	if err != nil {
		return nil, fmt.Errorf("problem reading items from forward open request. %w", err)
	}

	respHeader := msgCIPMessageRouterResponse{}
	err = items[1].DeSerialize(&respHeader)
	if err != nil {
		return nil, fmt.Errorf("error deserializing forward open response header. %w", err)
	}

	extended := make([]uint16, respHeader.StatusLen)
	for i := range extended {
		extended[i], err = items[1].Uint16()
		if err != nil {
			return nil, fmt.Errorf("error deserializing additional status word %d. %w", i, err)
		}
	}
	if respHeader.Status != CIPStatus_OK {
		errMsg := "bad status on response"
		client.Logger.Error(errMsg,
			slog.Any("status", respHeader.Status),
			slog.String("statusDesc", respHeader.Status.String()),
		)
		return nil, fmt.Errorf("%s status: %v: %w", errMsg, respHeader.Status, &CIPError{
			Code:          byte(respHeader.Status),
			Extended:      extended,
			RemainingPath: remainingPathSize(respHeader.Status, extended, items[1].Rest()),
		})
	}
	return items, nil
}

// remainingPathSize reads the Remaining Path Size from the body of an
// unsuccessful Forward_Open or Forward_Close response (ODVA Volume 1,
// Tables 3-5.18 and 3-5.21). rest is the body after the additional status words.
//
// The field is only present with routing type errors, and the Reserved byte
// after it is always present, so presence keys on the status.
func remainingPathSize(status CIPStatus, extended []uint16, rest []byte) RemainingPath {
	// connection serial (2), vendor ID (2), originator serial (4), path size (1), reserved (1)
	const pathSizeOffset, bodyLen = 8, 10
	if !isRoutingError(status, extended) || len(rest) < bodyLen {
		return RemainingPath{}
	}
	return RemainingPath{Words: rest[pathSizeOffset], Present: true}
}

// isRoutingError reports whether a general status and its additional status
// words are one of the routing errors in ODVA Volume 1, Table 3-5.25.
func isRoutingError(status CIPStatus, extended []uint16) bool {
	switch status {
	case CIPStatus_ConnectionFailure:
		if len(extended) == 0 {
			return false
		}
		switch extended[0] {
		case cmExtStatus_Timeout, cmExtStatus_InvalidPortID, cmExtStatus_InvalidNodeAddress, cmExtStatus_InvalidSegmentType:
			return true
		}
	case CIPStatus_ResourceUnavailable, CIPStatus_PathSegmentError:
		return len(extended) == 0
	}
	return false
}

// Connection Manager extended status codes that are routing errors
// (ODVA Volume 1, Table 3-5.25).
const (
	cmExtStatus_Timeout            uint16 = 0x0204
	cmExtStatus_InvalidPortID      uint16 = 0x0311
	cmExtStatus_InvalidNodeAddress uint16 = 0x0312
	cmExtStatus_InvalidSegmentType uint16 = 0x0315
)

// Connection Manager extended status code for an invalid connection size
// (ODVA Volume 1, Table 3-5.25). The controller may follow it with its own
// maximum connection size as a parameter word.
const cmExtStatus_InvalidConnectionSize uint16 = 0x0109

// isConnectionSizeRefusal reports whether a Large Forward Open refusal is
// about the connection size: either extended status 0x0109 (invalid connection
// size) or general status 0x08 (service not supported — the controller does
// not implement the optional Large Forward Open, ODVA Volume 1 Table 3-5.7).
// Only these demote the client to the standard connection size; any other
// failure — transport, timeout or an unrelated refusal — ends the connect
// with the error it produced.
func isConnectionSizeRefusal(err error) bool {
	var cipErr *CIPError
	if !errors.As(err, &cipErr) {
		return false
	}
	if cipErr.Code == byte(CIPStatus_ServiceNotSupported) {
		return true
	}
	// The first additional status word is the extended error code; any words
	// after it (e.g. the controller's maximum connection size) are parameters.
	return len(cipErr.Extended) > 0 && cipErr.Extended[0] == cmExtStatus_InvalidConnectionSize
}
