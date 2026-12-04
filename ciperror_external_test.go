package gologix_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/danomagnum/gologix"
)

// parseResponse reports refusals as an error wrapping *gologix.CIPError in
// the shape fmt.Errorf("%s status: %v: %w", "bad status on response",
// respHeader.Status, &gologix.CIPError{...}). This test verifies that a caller
// outside package gologix can recover the general status, every additional
// status word in wire order and the Remaining Path Size through errors.As,
// through that exact wrapping.
func TestErrorsAsRecoversCIPErrorOutsidePackage(t *testing.T) {
	cipErr := &gologix.CIPError{
		Code:          0x01,
		Extended:      []uint16{0x0311, 0x0FDE},
		RemainingPath: gologix.RemainingPath{Words: 7, Present: true},
	}
	wrapped := fmt.Errorf("%s status: %v: %w", "bad status on response", gologix.CIPStatus_ConnectionFailure, cipErr)
	// the substring benthos-umh's eip_plugin pins and matches on must survive
	// verbatim, with the richer detail appended after it
	if !strings.Contains(wrapped.Error(), "bad status on response status: Connection failure") {
		t.Errorf("message must keep the pinned prefix verbatim, got: %q", wrapped.Error())
	}

	var got *gologix.CIPError
	if !errors.As(wrapped, &got) {
		t.Fatalf("errors.As failed to recover *gologix.CIPError from %T", wrapped)
	}
	if got.Code != 0x01 {
		t.Errorf("general status: got %#x, want 0x01", got.Code)
	}
	if len(got.Extended) != 2 || got.Extended[0] != 0x0311 || got.Extended[1] != 0x0FDE {
		t.Errorf("additional status words: got %#04x, want [0x0311 0x0FDE] in wire order", got.Extended)
	}
	if got.RemainingPath != (gologix.RemainingPath{Words: 7, Present: true}) {
		t.Errorf("remaining path size: got %+v, want {Words:7 Present:true}", got.RemainingPath)
	}
}

// errors.As must also work on the bare *CIPError, since Error() has a pointer
// receiver and only *CIPError implements error.
func TestErrorsAsOnBareCIPError(t *testing.T) {
	err := &gologix.CIPError{Code: 0x16}
	var got *gologix.CIPError
	if !errors.As(err, &got) {
		t.Fatalf("errors.As failed on a bare *gologix.CIPError")
	}
	if got.Code != 0x16 {
		t.Errorf("general status: got %#x, want 0x16", got.Code)
	}
}

// The message the operator reads must carry the general status meaning, the
// additional status words and, when present, the Remaining Path Size. Unknown
// general status codes must be reported as unknown with their hex value.
func TestCIPErrorMessageContent(t *testing.T) {
	tests := []struct {
		name string
		err  *gologix.CIPError
		want []string
	}{
		{
			name: "known code with multiple additional words",
			err: &gologix.CIPError{
				Code:     0x01,
				Extended: []uint16{0x0109, 0x0FDE},
			},
			want: []string{"connection failure", "0x0109", "0x0FDE"},
		},
		{
			name: "routing error with remaining path size",
			err: &gologix.CIPError{
				Code:          0x01,
				Extended:      []uint16{0x0312},
				RemainingPath: gologix.RemainingPath{Words: 7, Present: true},
			},
			want: []string{"connection failure", "0x0312", "remaining path size: 7"},
		},
		{
			name: "unknown code reported as unknown with hex value",
			err:  &gologix.CIPError{Code: 0x77},
			want: []string{"Unknown Error", "error 77"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := tt.err.Error()
			for _, want := range tt.want {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q missing %q", msg, want)
				}
			}
		})
	}
}
