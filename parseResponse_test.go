package gologix

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// buildForwardOpenReply builds the inputs parseResponse expects for a
// SendRRData reply carrying a Forward Open (or Forward Close) message router
// response.
//
// The item body is the message router response header (service, reserved,
// status, additional-status word count), followed by the additional status
// words in wire order, followed by tail, which holds whatever came after the
// additional status words (connection serial number, vendor id, originator
// serial number, optionally the Remaining Path Size, then the Reserved byte).
func buildForwardOpenReply(t *testing.T, status CIPStatus, additional []uint16, tail []byte) (*eipHeader, *bytes.Buffer) {
	t.Helper()

	item := newItem(cipItem_UnconnectedData, msgCIPMessageRouterResponse{
		Service:   CIPService_ForwardOpen | 0x80, // reply
		Reserved:  0,
		Status:    status,
		StatusLen: byte(len(additional)),
	})
	for _, w := range additional {
		if err := item.Serialize(w); err != nil {
			t.Fatalf("serializing additional status word: %v", err)
		}
	}
	if err := item.Serialize(tail); err != nil {
		t.Fatalf("serializing tail: %v", err)
	}

	data := new(bytes.Buffer)
	if err := binary.Write(data, binary.LittleEndian, msgPreItemData{Handle: 1, Timeout: 0}); err != nil {
		t.Fatalf("serializing pre-item data: %v", err)
	}
	if err := binary.Write(data, binary.LittleEndian, uint16(2)); err != nil { // item count
		t.Fatalf("serializing item count: %v", err)
	}
	// item 0: null item
	if err := binary.Write(data, binary.LittleEndian, cipItemHeader{ID: cipItem_Null, Length: 0}); err != nil {
		t.Fatalf("serializing null item header: %v", err)
	}
	// item 1: the response
	if err := binary.Write(data, binary.LittleEndian, item.Header); err != nil {
		t.Fatalf("serializing response item header: %v", err)
	}
	if _, err := data.Write(item.Data); err != nil {
		t.Fatalf("writing response item data: %v", err)
	}

	// the encapsulation status must be OK so parseResponse reads past it
	return &eipHeader{}, data
}

// forwardOpenRefusalTail returns the bytes that follow the additional status
// words in an unsuccessful Forward Open response body (ODVA Volume 1,
// Table 3-5.18): connection serial number, originator vendor id, originator
// serial number, optionally the Remaining Path Size, then the Reserved byte,
// which is unconditional.
func forwardOpenRefusalTail(pathSize *byte) []byte {
	tail := []byte{}
	tail = binary.LittleEndian.AppendUint16(tail, 0x1234) // connection serial number
	tail = binary.LittleEndian.AppendUint16(tail, 0x0CEC) // originator vendor id
	tail = binary.LittleEndian.AppendUint32(tail, 0xDEADBEEF)
	if pathSize != nil {
		tail = append(tail, *pathSize)
	}
	tail = append(tail, 0x00) // Reserved, always present
	return tail
}

func TestParseResponseRefusalMultipleAdditionalStatusWords(t *testing.T) {
	// A Large Forward Open refused because of the connection size reports
	// 0x0109 followed by the controller's maximum connection size. Both words
	// must survive, in wire order.
	client := NewClient("127.0.0.1")
	header, data := buildForwardOpenReply(t,
		CIPStatus_ConnectionFailure,
		[]uint16{0x0109, 0x0FDE},
		forwardOpenRefusalTail(nil),
	)

	_, err := client.parseResponse(header, data)
	if err == nil {
		t.Fatal("expected an error for a refused forward open")
	}

	var cipErr *CIPError
	if !errors.As(err, &cipErr) {
		t.Fatalf("expected a *CIPError in the chain, got %T: %v", err, err)
	}
	if cipErr.Code != 0x01 {
		t.Errorf("general status: got %#x, want 0x01", cipErr.Code)
	}
	want := []uint16{0x0109, 0x0FDE}
	if len(cipErr.Extended) != len(want) || cipErr.Extended[0] != want[0] || cipErr.Extended[1] != want[1] {
		t.Errorf("additional status words: got %#04x, want %#04x (wire order)", cipErr.Extended, want)
	}
}

func TestParseResponseRoutingErrorCarriesRemainingPathSize(t *testing.T) {
	// Routing type errors carry a Remaining Path Size after the originator
	// serial number. Presence is keyed off the additional status, not the
	// body length.
	client := NewClient("127.0.0.1")
	pathSize := byte(7)
	header, data := buildForwardOpenReply(t,
		CIPStatus_ConnectionFailure,
		[]uint16{0x0312}, // routing type error: invalid segment type
		forwardOpenRefusalTail(&pathSize),
	)

	_, err := client.parseResponse(header, data)
	if err == nil {
		t.Fatal("expected an error for a refused forward open")
	}

	var cipErr *CIPError
	if !errors.As(err, &cipErr) {
		t.Fatalf("expected a *CIPError in the chain, got %T: %v", err, err)
	}
	if cipErr.Code != 0x01 {
		t.Errorf("general status: got %#x, want 0x01", cipErr.Code)
	}
	if !cipErr.RemainingPath.Present {
		t.Fatalf("routing type error should carry a Remaining Path Size: %+v", cipErr)
	}
	if cipErr.RemainingPath.Words != 7 {
		t.Errorf("remaining path size: got %d, want 7", cipErr.RemainingPath.Words)
	}
}

func TestParseResponseNonRoutingRefusalReservedNotPathSize(t *testing.T) {
	// A non-routing refusal has no Remaining Path Size but still carries the
	// unconditional Reserved byte. That byte must not be read as a path size,
	// which is what a parser inferring presence from the body length would do.
	client := NewClient("127.0.0.1")
	header, data := buildForwardOpenReply(t,
		CIPStatus_ConnectionFailure,
		[]uint16{0x0109}, // not a routing type error
		forwardOpenRefusalTail(nil),
	)

	_, err := client.parseResponse(header, data)
	if err == nil {
		t.Fatal("expected an error for a refused forward open")
	}

	var cipErr *CIPError
	if !errors.As(err, &cipErr) {
		t.Fatalf("expected a *CIPError in the chain, got %T: %v", err, err)
	}
	if cipErr.RemainingPath != (RemainingPath{}) {
		t.Errorf("non-routing refusal must not report a Remaining Path Size (the trailing byte is Reserved), got %+v", cipErr.RemainingPath)
	}
}

func TestParseResponseSuccessUnchanged(t *testing.T) {
	// A successful reply must still parse, and the response item must be left
	// positioned at the start of its data so forwardOpen can deserialize the
	// reply content.
	client := NewClient("127.0.0.1")

	reply := msgCipForwardOpenReply{
		OtNetworkConnectionId:  0x20202020,
		TOConnectionId:         0x0FAC0FAC,
		ConnectionSerialNumber: 0x1234,
		OriginatorVendorId:     0x0CEC,
		OriginatorSerialNumber: 0xDEADBEEF,
		OTApiNs:                0,
		TOApiNs:                0,
		ApplicationReply:       0,
		Reserved:               0,
	}
	header, data := buildForwardOpenReply(t, CIPStatus_OK, nil, func() []byte {
		b := new(bytes.Buffer)
		if err := binary.Write(b, binary.LittleEndian, reply); err != nil {
			t.Fatalf("serializing forward open reply: %v", err)
		}
		return b.Bytes()
	}())

	items, err := client.parseResponse(header, data)
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	var content msgCipForwardOpenReply
	if err := items[1].DeSerialize(&content); err != nil {
		t.Fatalf("deserializing reply content: %v", err)
	}
	if content.OtNetworkConnectionId != reply.OtNetworkConnectionId {
		t.Errorf("OT connection id: got %#x, want %#x", content.OtNetworkConnectionId, reply.OtNetworkConnectionId)
	}
}

// A consumer (benthos-umh's eip_plugin) matches on the exact substring
// "bad status on response status: <status.String()>", so the richer detail
// must be appended after the old rendering, not replace it.
func TestParseResponseRefusalMessageKeepsPinnedPrefix(t *testing.T) {
	client := NewClient("127.0.0.1")
	header, data := buildForwardOpenReply(t,
		CIPStatus_ConnectionFailure,
		[]uint16{0x0312},
		forwardOpenRefusalTail(nil),
	)

	_, err := client.parseResponse(header, data)
	if err == nil {
		t.Fatal("expected an error for a refused forward open")
	}
	// the pinned consumer substring, verbatim
	if !strings.Contains(err.Error(), "bad status on response status: Connection failure") {
		t.Errorf("message must keep the pinned prefix verbatim, got: %q", err.Error())
	}
	// ...followed by the richer CIPError detail, still recoverable
	var cipErr *CIPError
	if !errors.As(err, &cipErr) {
		t.Fatalf("expected a *CIPError in the chain, got %T: %v", err, err)
	}
}

func TestParseResponseTruncatedAdditionalStatusErrors(t *testing.T) {
	// If the item runs out of data mid-word the parser must say which word
	// it was on, not silently misalign the rest of the body.
	client := NewClient("127.0.0.1")
	// header claims 2 additional words but only 1 (plus nothing else) follows
	item := newItem(cipItem_UnconnectedData, msgCIPMessageRouterResponse{
		Service:   CIPService_ForwardOpen | 0x80,
		Status:    CIPStatus_ConnectionFailure,
		StatusLen: 2,
	})
	if err := item.Serialize(uint16(0x0109)); err != nil {
		t.Fatalf("serializing additional status word: %v", err)
	}
	data := new(bytes.Buffer)
	if err := binary.Write(data, binary.LittleEndian, msgPreItemData{Handle: 1, Timeout: 0}); err != nil {
		t.Fatalf("serializing pre-item data: %v", err)
	}
	if err := binary.Write(data, binary.LittleEndian, uint16(2)); err != nil {
		t.Fatalf("serializing item count: %v", err)
	}
	if err := binary.Write(data, binary.LittleEndian, cipItemHeader{ID: cipItem_Null, Length: 0}); err != nil {
		t.Fatalf("serializing null item header: %v", err)
	}
	if err := binary.Write(data, binary.LittleEndian, item.Header); err != nil {
		t.Fatalf("serializing response item header: %v", err)
	}
	if _, err := data.Write(item.Data); err != nil {
		t.Fatalf("writing response item data: %v", err)
	}

	_, err := client.parseResponse(&eipHeader{}, data)
	if err == nil {
		t.Fatal("expected an error for a truncated response")
	}
	if want := "additional status word 1"; !bytes.Contains([]byte(err.Error()), []byte(want)) {
		t.Errorf("error should name the truncated word, got: %v", err)
	}
}
