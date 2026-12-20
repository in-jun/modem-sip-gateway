// Package rtp implements the parts of RTP and RTCP (RFC 3550) and of the
// telephone-event payload (RFC 4733) that a two-party audio call needs.
package rtp

import (
	"encoding/binary"
	"errors"
)

// HeaderSize is the size of an RTP header without CSRCs or extension.
const HeaderSize = 12

// Packet is one RTP packet.
type Packet struct {
	Marker      bool
	PayloadType uint8
	Sequence    uint16
	Timestamp   uint32
	SSRC        uint32
	Payload     []byte
}

var errShort = errors.New("rtp: packet too short")

// Append appends the wire form of p to b.
func (p *Packet) Append(b []byte) []byte {
	m := p.PayloadType & 0x7f
	if p.Marker {
		m |= 0x80
	}
	b = append(b, 0x80, m)
	b = binary.BigEndian.AppendUint16(b, p.Sequence)
	b = binary.BigEndian.AppendUint32(b, p.Timestamp)
	b = binary.BigEndian.AppendUint32(b, p.SSRC)
	return append(b, p.Payload...)
}

// PayloadOffset returns where the payload starts in the raw packet b and
// where it ends once padding is removed.
func PayloadOffset(b []byte) (start, end int, err error) {
	if len(b) < HeaderSize {
		return 0, 0, errShort
	}
	if b[0]>>6 != 2 {
		return 0, 0, errors.New("rtp: version is not 2")
	}
	start = HeaderSize + 4*int(b[0]&0x0f)
	if b[0]&0x10 != 0 {
		if len(b) < start+4 {
			return 0, 0, errShort
		}
		start += 4 + 4*int(binary.BigEndian.Uint16(b[start+2:]))
	}
	end = len(b)
	if b[0]&0x20 != 0 {
		if end <= start {
			return 0, 0, errShort
		}
		end -= int(b[end-1])
	}
	if start > end {
		return 0, 0, errShort
	}
	return start, end, nil
}

// Parse decodes b. The payload aliases b.
func Parse(b []byte) (Packet, error) {
	start, end, err := PayloadOffset(b)
	if err != nil {
		return Packet{}, err
	}
	return Packet{
		Marker:      b[1]&0x80 != 0,
		PayloadType: b[1] & 0x7f,
		Sequence:    binary.BigEndian.Uint16(b[2:]),
		Timestamp:   binary.BigEndian.Uint32(b[4:]),
		SSRC:        binary.BigEndian.Uint32(b[8:]),
		Payload:     b[start:end],
	}, nil
}
