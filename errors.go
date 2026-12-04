package gologix

import (
	"errors"
	"fmt"
	"strings"
)

// CIPError is a refused CIP request: its general status, additional status
// words and, for a routing error, the Remaining Path Size.
type CIPError struct {
	// Code is the general status code from the CIP message router response.
	Code byte
	// Extended holds the additional status words carried by the response, in
	// wire order. The first word is the primary extended error code; any words
	// after it are its parameters (e.g. 0x0109 may be followed by the
	// controller's maximum connection size).
	Extended []uint16
	// RemainingPath holds the Remaining Path Size from an unsuccessful
	// Forward_Open or Forward_Close response. Only routing errors carry it;
	// check Present before using Words.
	RemainingPath RemainingPath
}

// RemainingPath is the Remaining Path Size field of an unsuccessful
// Forward_Open or Forward_Close response (ODVA Volume 1, Tables 3-5.18 and 3-5.21).
// It is a struct rather than a byte because zero is a valid size.
type RemainingPath struct {
	// Words is the Remaining Path Size value, in 16-bit words.
	Words byte
	// Present reports whether the response actually carried the field.
	Present bool
}

// Error renders the error as, for example,
// "general status 0x01 (connection failure), additional status 0x0109 0x0FDE".
func (err *CIPError) Error() string {
	// The first additional status word is the extended error code; any words
	// after it are its parameters.
	var ext uint16
	if len(err.Extended) > 0 {
		ext = err.Extended[0]
	}
	desc := ""
	switch err.Code {
	case 0x00:
		desc = "no error?  This shouldn't happen :/"
	case 0x01:
		desc = "connection failure"
	case 0x02:
		desc = "resource unavailable"
	case 0x03:
		desc = "bad parameter, size > 12 or size greater than size of element."
	case 0x04:
		desc = "a syntax error was detected decoding the request path"
	case 0x05:
		desc = "request path destination unknown: probably instance number is not present"
	case 0x06:
		desc = "insufficient packet space: not enough room in the response buffer for all the data"
	case 0x07:
		desc = "connection lost"
	case 0x08:
		desc = "service is not supported for the object/instance"
	case 0x09:
		desc = "could not write attribute data - possibly in valid or wrong type"
	case 0x0A:
		desc = "attribute list error, generally attribute not supported. the status of the unsupported attribute is 0x14"
	case 0x10:
		switch ext {
		case 0x2101:
			desc = "device state conflict: keyswitch position: the requestor is changing force information in HARD RUN mode"
		case 0x2802:
			desc = "device state conflict: safety status: the controller is in a state in which safety memory cannot be modified"
		}
	case 0x13:
		desc = "insufficient Request Data: Data too short for expected param"
	case 0x16:
		desc = "object does not exist"
	case 0x1A:
		desc = "routing failure: request too large"
	case 0x1B:
		desc = "routing failure: response too large"
	case 0x1C:
		desc = "attribute list shortage: the list of attribute numbers was too few for the number of attributes parameter"
	case 0x26:
		desc = "the request path size received was shorter or longer than expected."
	case 0xFF:
		switch ext {
		case 0x2104:
			desc = "General Error: Offset is beyond end of the requested tag."
		case 0x2105:
			desc = "General Error: Number of Elements or Byte Offset is beyond the end of the requested tag."
		case 0x2107:
			desc = "General Error: Tag type used n request does not match the target tag's data type."
		}
	}
	if desc == "" {
		desc = "unknown"
	}
	msg := fmt.Sprintf("general status 0x%02X (%s)", err.Code, strings.TrimSuffix(desc, "."))
	if len(err.Extended) > 0 {
		words := make([]string, 0, len(err.Extended))
		for _, w := range err.Extended {
			words = append(words, fmt.Sprintf("0x%04X", w))
		}
		msg += ", additional status " + strings.Join(words, " ")
	}
	if err.RemainingPath.Present {
		msg += fmt.Sprintf(", remaining path size %d words", err.RemainingPath.Words)
	}
	return msg
}

func newMultiError(err error) multiError {
	if err != nil {
		return multiError{[]error{err}}
	}
	return multiError{[]error{}}
}

// combine multiple errors together.
type multiError struct {
	errs []error
}

func (e *multiError) Add(err error) {
	e.errs = append(e.errs, err)
}

func (e multiError) Error() string {
	err_str := ""
	for i := range e.errs {
		err_str = fmt.Sprintf("%s: %s", err_str, e.errs[i])
	}
	return err_str
}

func (e multiError) Unwrap() error {
	if len(e.errs) > 2 {
		e.errs = e.errs[1:]
		return e
	}
	if len(e.errs) == 2 {
		return e.errs[1]
	}
	if len(e.errs) == 1 {
		return e.errs[0]
	}
	return nil
}

func (e multiError) Is(target error) bool {
	return errors.Is(e.errs[0], target)
}
