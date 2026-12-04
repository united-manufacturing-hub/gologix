package gologix_test

import (
	"testing"

	"github.com/danomagnum/gologix"
)

// The operator reads this message, so each field is checked in its exact
// rendering. Known general status codes carry their meaning, unknown ones say
// so and keep their hex value.
func TestCIPErrorMessage(t *testing.T) {
	tests := []struct {
		name string
		err  *gologix.CIPError
		want string
	}{
		{
			name: "known code with several additional status words",
			err:  &gologix.CIPError{Code: 0x01, Extended: []uint16{0x0109, 0x0FDE}},
			want: "general status 0x01 (connection failure), additional status 0x0109 0x0FDE",
		},
		{
			name: "routing error with remaining path size",
			err: &gologix.CIPError{
				Code:          0x01,
				Extended:      []uint16{0x0312},
				RemainingPath: gologix.RemainingPath{Words: 7, Present: true},
			},
			want: "general status 0x01 (connection failure), additional status 0x0312, remaining path size 7 words",
		},
		{
			name: "remaining path size of zero is still reported",
			err: &gologix.CIPError{
				Code:          0x02,
				RemainingPath: gologix.RemainingPath{Words: 0, Present: true},
			},
			want: "general status 0x02 (resource unavailable), remaining path size 0 words",
		},
		{
			name: "known code whose meaning depends on the extended code",
			err:  &gologix.CIPError{Code: 0xFF, Extended: []uint16{0x2104}},
			want: "general status 0xFF (General Error: Offset is beyond end of the requested tag), additional status 0x2104",
		},
		{
			name: "unknown code",
			err:  &gologix.CIPError{Code: 0x77},
			want: "general status 0x77 (unknown)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
