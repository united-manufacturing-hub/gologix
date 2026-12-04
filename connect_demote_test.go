package gologix

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// ucmmRefusal is the message router response the fake controller sends to an
// unconnected request instead of a success.
type ucmmRefusal struct {
	status     CIPStatus
	additional []uint16
}

// fakeController speaks just enough EIP over TCP for a gologix client to get
// through Connect: Register Session, then SendRRData carrying unconnected
// Forward Open / Forward Close requests. It answers each unconnected service
// from ucmmReplies — a nil entry means a successful Forward Open — and records
// the service byte of every unconnected request it receives, so tests can
// assert exactly how many attempts a connect made and of which kind.
type fakeController struct {
	ln net.Listener

	mu       sync.Mutex
	requests []CIPService
	replies  map[CIPService]*ucmmRefusal

	// closed is closed once the first accepted connection has ended. The
	// client under test never sends UnRegisterSession on a failed connect,
	// so the only thing that ends it is the client closing its socket.
	closed     chan struct{}
	closedOnce sync.Once
}

func newFakeController(t *testing.T, replies map[CIPService]*ucmmRefusal) *fakeController {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	f := &fakeController{ln: ln, replies: replies, closed: make(chan struct{})}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(t, conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeController) handle(t *testing.T, conn net.Conn) {
	defer func() {
		conn.Close()
		f.closedOnce.Do(func() { close(f.closed) })
	}()
	for {
		hdr := eipHeader{}
		if err := binary.Read(conn, binary.LittleEndian, &hdr); err != nil {
			return // EOF when the client closes the socket
		}
		payload := make([]byte, hdr.Length)
		if len(payload) > 0 {
			if err := binary.Read(conn, binary.LittleEndian, &payload); err != nil {
				return
			}
		}

		switch hdr.Command {
		case cipCommandRegisterSession:
			if err := binary.Write(conn, binary.LittleEndian, eipHeader{
				Command:       cipCommandRegisterSession,
				Length:        4,
				SessionHandle: 0xC0FFEE,
				Context:       hdr.Context,
			}); err != nil {
				return
			}
			if err := binary.Write(conn, binary.LittleEndian, msgCIPRegister{ProtocolVersion: 1}); err != nil {
				return
			}

		case cipCommandSendRRData:
			service := unconnectedService(t, payload)
			f.mu.Lock()
			f.requests = append(f.requests, service)
			f.mu.Unlock()

			_, body := f.replyFor(t, service)
			resp := eipHeader{
				Command:       cipCommandSendRRData,
				Length:        uint16(body.Len()),
				SessionHandle: 0xC0FFEE,
				Context:       hdr.Context,
			}
			if err := binary.Write(conn, binary.LittleEndian, &resp); err != nil {
				return
			}
			if _, err := conn.Write(body.Bytes()); err != nil {
				return
			}

		case cipCommandUnRegisterSession:
			return

		default:
			t.Errorf("fake controller got unexpected EIP command 0x%X", hdr.Command)
			return
		}
	}
}

// replyFor builds the SendRRData reply body for an unconnected request: the
// configured refusal, or a successful Forward Open for anything unanswered
// (which also covers Forward Close on Disconnect).
func (f *fakeController) replyFor(t *testing.T, service CIPService) (*eipHeader, *bytes.Buffer) {
	r := f.replies[service]
	if r == nil {
		// successful forward open: router response OK, then the reply
		// body client.forwardOpen deserializes.
		tail := new(bytes.Buffer)
		if err := binary.Write(tail, binary.LittleEndian, msgCipForwardOpenReply{
			OtNetworkConnectionId:  0x20000002,
			TOConnectionId:         0x20000001,
			ConnectionSerialNumber: 0x42,
			OriginatorVendorId:     0x0CEC,
			OriginatorSerialNumber: 0xDEADBEEF,
			OTApiNs:                2500000,
			TOApiNs:                2500000,
		}); err != nil {
			t.Fatalf("serializing forward open reply: %v", err)
		}
		return buildForwardOpenReply(t, CIPStatus_OK, nil, tail.Bytes())
	}
	return buildForwardOpenReply(t, r.status, r.additional, forwardOpenRefusalTail(nil))
}

// unconnectedService pulls the CIP service byte out of the unconnected data
// item of a SendRRData payload, in the layout serializeItems packs it into.
func unconnectedService(t *testing.T, payload []byte) CIPService {
	t.Helper()
	// cipItemsHeader (interface handle, sequence counter, item count), then
	// the null item header, then the unconnected data item header; the
	// item's data starts with the service byte.
	const serviceOffset = 16
	if len(payload) < serviceOffset+1 {
		t.Errorf("SendRRData payload too short: %d bytes", len(payload))
		return 0
	}
	if binary.LittleEndian.Uint16(payload[8:10]) != uint16(cipItem_Null) ||
		binary.LittleEndian.Uint16(payload[12:14]) != uint16(cipItem_UnconnectedData) {
		t.Errorf("unexpected item layout in SendRRData payload: %#v", payload)
	}
	return CIPService(payload[serviceOffset])
}

func (f *fakeController) requestLog() []CIPService {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeController) resetRequestLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

// TestConnectDemotesOnlyOnConnectionSizeRefusal pins down when a Large
// Forward Open failure may drop the client to the standard connection size:
// only on extended status 0x0109 (invalid connection size) or general status
// 0x08 (service not supported — the controller has no Large Forward Open).
// Any other refusal must end the connect carrying the controller's reason
// out to the caller, without demoting and without a second, equally doomed
// standard Forward Open attempt.
func TestConnectDemotesOnlyOnConnectionSizeRefusal(t *testing.T) {
	const (
		extInvalidConnectionSize uint16 = 0x0109 // ODVA Vol 1, Table 3-5.25
		extInvalidNodeAddress    uint16 = 0x0312
	)
	cases := []struct {
		name         string
		largeRefusal *ucmmRefusal
		wantConnect  bool
		wantSize     uint16
		wantRequests []CIPService
	}{
		{
			name: "invalid connection size demotes and retries at standard size",
			// 0x0109 may be followed by the controller's maximum
			// connection size as a parameter word.
			largeRefusal: &ucmmRefusal{
				status:     CIPStatus_ConnectionFailure,
				additional: []uint16{extInvalidConnectionSize, 400},
			},
			wantConnect:  true,
			wantSize:     connSizeStandardDefault,
			wantRequests: []CIPService{CIPService_LargeForwardOpen, CIPService_ForwardOpen},
		},
		{
			name: "service not supported demotes and retries at standard size",
			largeRefusal: &ucmmRefusal{
				status: CIPStatus_ServiceNotSupported,
			},
			wantConnect:  true,
			wantSize:     connSizeStandardDefault,
			wantRequests: []CIPService{CIPService_LargeForwardOpen, CIPService_ForwardOpen},
		},
		{
			name: "any other refusal ends the connect and does not demote",
			largeRefusal: &ucmmRefusal{
				status:     CIPStatus_ConnectionFailure,
				additional: []uint16{extInvalidNodeAddress},
			},
			wantConnect:  false,
			wantSize:     connSizeLargeDefault,
			wantRequests: []CIPService{CIPService_LargeForwardOpen},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeController(t, map[CIPService]*ucmmRefusal{
				CIPService_LargeForwardOpen: tc.largeRefusal,
			})
			client := NewClient(fake.ln.Addr().String())
			client.ConnectionSize = connSizeLargeDefault

			err := client.Connect()
			if tc.wantConnect {
				if err != nil {
					t.Fatalf("connect: %v", err)
				}
				defer func() { _ = client.Disconnect() }()
			} else {
				if err == nil {
					t.Fatalf("connect: expected an error, got none")
				}
				var cipErr *CIPError
				if !errors.As(err, &cipErr) {
					t.Fatalf("connect error is not a *CIPError: %v", err)
				}
				if cipErr.Code != byte(tc.largeRefusal.status) {
					t.Errorf("refusal code = 0x%X; want 0x%X", cipErr.Code, tc.largeRefusal.status)
				}
				if !slices.Equal(cipErr.Extended, tc.largeRefusal.additional) {
					t.Errorf("refusal additional status = %#v; want %#v", cipErr.Extended, tc.largeRefusal.additional)
				}
				if client.Connected() {
					t.Errorf("client reports connected after a refused connect")
				}
				// A failed Connect must close its own socket: the
				// caller cannot, because Disconnect refuses once
				// connStatus is disconnected and so never reaches its
				// conn.Close, and the next Connect overwrites the field.
				select {
				case <-fake.closed:
				case <-time.After(2 * time.Second):
					t.Errorf("the controller still sees the socket open 2s after a refused connect")
				}
			}

			if got := client.ConnectionSize; got != tc.wantSize {
				t.Errorf("ConnectionSize = %d; want %d", got, tc.wantSize)
			}
			if got := fake.requestLog(); !slices.Equal(got, tc.wantRequests) {
				t.Errorf("unconnected requests = %#v; want %#v", got, tc.wantRequests)
			}
		})
	}
}

// TestConnectSizeDemotionSurvivesReconnect pins the stickiness of the demotion
// to the client, which the caller keeps across reconnects: once a controller
// refused the size, a plain reconnect must go straight to the standard
// Forward Open — no doomed Large attempt in front of every real one — and must
// not be re-raised to the large default by the zero-check in Connect.
func TestConnectSizeDemotionSurvivesReconnect(t *testing.T) {
	const extInvalidConnectionSize uint16 = 0x0109 // ODVA Vol 1, Table 3-5.25
	fake := newFakeController(t, map[CIPService]*ucmmRefusal{
		CIPService_LargeForwardOpen: {
			status:     CIPStatus_ConnectionFailure,
			additional: []uint16{extInvalidConnectionSize, 400},
		},
	})
	client := NewClient(fake.ln.Addr().String())
	client.ConnectionSize = connSizeLargeDefault

	if err := client.Connect(); err != nil {
		t.Fatalf("first connect: %v", err)
	}
	if got := client.ConnectionSize; got != connSizeStandardDefault {
		t.Fatalf("ConnectionSize after demotion = %d; want %d", got, connSizeStandardDefault)
	}
	if err := client.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}

	fake.resetRequestLog()
	if err := client.Connect(); err != nil {
		t.Fatalf("second connect: %v", err)
	}
	defer func() { _ = client.Disconnect() }()

	if got := fake.requestLog(); !slices.Equal(got, []CIPService{CIPService_ForwardOpen}) {
		t.Errorf("unconnected requests on reconnect = %#v; want just a standard forward open", got)
	}
	if got := client.ConnectionSize; got != connSizeStandardDefault {
		t.Errorf("ConnectionSize after reconnect = %d; want %d", got, connSizeStandardDefault)
	}
}
