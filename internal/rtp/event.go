package rtp

import (
	"encoding/binary"
	"errors"
	"strings"
)

// Event is a telephone-event payload (RFC 4733 section 2.3).
type Event struct {
	Code     uint8
	End      bool
	Volume   uint8
	Duration uint16
}

const eventDigits = "0123456789*#ABCD"

// EventCode returns the event code of a DTMF digit.
func EventCode(digit byte) (uint8, bool) {
	if digit >= 'a' && digit <= 'd' {
		digit -= 'a' - 'A'
	}
	i := strings.IndexByte(eventDigits, digit)
	return uint8(i), i >= 0
}

// Digit returns the DTMF digit of the event, or 0 if it is not a DTMF event.
func (e Event) Digit() byte {
	if int(e.Code) < len(eventDigits) {
		return eventDigits[e.Code]
	}
	return 0
}

// Append appends the wire form of e to b.
func (e Event) Append(b []byte) []byte {
	v := e.Volume & 0x3f
	if e.End {
		v |= 0x80
	}
	b = append(b, e.Code, v)
	return binary.BigEndian.AppendUint16(b, e.Duration)
}

// ParseEvent decodes a telephone-event payload.
func ParseEvent(b []byte) (Event, error) {
	if len(b) < 4 {
		return Event{}, errors.New("rtp: telephone-event too short")
	}
	return Event{
		Code:     b[0],
		End:      b[1]&0x80 != 0,
		Volume:   b[1] & 0x3f,
		Duration: binary.BigEndian.Uint16(b[2:]),
	}, nil
}
