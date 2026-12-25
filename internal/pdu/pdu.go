// Package pdu encodes and decodes the short message transfer PDUs of
// 3GPP TS 23.040 as a modem exchanges them in PDU mode (TS 27.005).
package pdu

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

// Concat places a part within a concatenated message (TS 23.040 section
// 9.2.3.24.1).
type Concat struct {
	Ref   uint16
	Total uint8
	Seq   uint8 // from 1
}

// Ports are the application ports a message is addressed with (section
// 9.2.3.24.4).
type Ports struct {
	Dst, Src uint16
}

// Deliver is a received message (SMS-DELIVER).
type Deliver struct {
	From string // "+" marks an international number
	Time time.Time
	Text string // for a text message
	// Units is the text of a message in UCS-2 as it came: a character of two
	// of them may be split between the parts of a concatenated message.
	Units  []uint16
	Data   []byte // for an 8-bit data message
	Concat *Concat
	Ports  *Ports
}

var errShort = errors.New("pdu: truncated")

type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil || n < 0 || n > len(r.b) {
		r.err = errShort
		return make([]byte, max(n, 0))
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) byte() byte { return r.take(1)[0] }

// bcd decodes swapped semi-octets, stopping at the filler 0xF.
func bcd(b []byte) string {
	const digits = "0123456789*#abc"
	var s strings.Builder
	for _, o := range b {
		for _, n := range []byte{o & 0x0f, o >> 4} {
			if n == 0x0f {
				return s.String()
			}
			s.WriteByte(digits[n])
		}
	}
	return s.String()
}

// address decodes an address field (section 9.1.2.5).
func (r *reader) address() string {
	n := int(r.byte()) // semi-octets
	toa := r.byte()
	raw := r.take((n + 1) / 2)
	switch toa >> 4 & 7 {
	case 5: // alphanumeric
		return fromSeptets(unpack(raw, 0, n*4/7))
	case 1:
		return "+" + bcd(raw)[:min(n, len(bcd(raw)))]
	}
	s := bcd(raw)
	return s[:min(n, len(s))]
}

func semi(o byte) int { return int(o&0x0f)*10 + int(o>>4) }

// timestamp decodes a service centre time stamp (section 9.2.3.11).
func (r *reader) timestamp() time.Time {
	b := r.take(7)
	zone := (int(b[6]&0x07)*10 + int(b[6]>>4)) * 15 * 60
	if b[6]&0x08 != 0 {
		zone = -zone
	}
	return time.Date(2000+semi(b[0]), time.Month(semi(b[1])), semi(b[2]), semi(b[3]), semi(b[4]), semi(b[5]), 0,
		time.FixedZone("", zone))
}

const (
	codingDefault = iota
	coding8bit
	codingUCS2
)

// coding returns the alphabet a data coding scheme selects (TS 23.038
// section 4).
func coding(dcs byte) (int, error) {
	switch {
	case dcs == 0x84:
		// Reserved, and what networks in Korea mark text in KS C 5601 with:
		// its octets, which nothing here converts, go on as they are.
		return coding8bit, nil
	case dcs&0xc0 == 0x00, dcs&0xc0 == 0x40: // general, and automatic deletion
		if dcs&0x20 != 0 {
			return 0, errors.New("pdu: compressed text is not supported")
		}
		if c := int(dcs >> 2 & 3); c != 3 {
			return c, nil
		}
		return codingDefault, nil
	case dcs&0xf0 == 0xe0: // message waiting, UCS2
		return codingUCS2, nil
	case dcs&0xf0 == 0xf0: // data coding and message class
		return int(dcs >> 2 & 1), nil
	}
	return codingDefault, nil // message waiting groups and reserved ones
}

// header reads the information elements of a user data header.
func header(udh []byte, d *Deliver) {
	for len(udh) >= 2 {
		id, n := udh[0], int(udh[1])
		if 2+n > len(udh) {
			return
		}
		v := udh[2 : 2+n]
		udh = udh[2+n:]
		switch {
		case id == 0x00 && n == 3:
			d.Concat = &Concat{Ref: uint16(v[0]), Total: v[1], Seq: v[2]}
		case id == 0x08 && n == 4:
			d.Concat = &Concat{Ref: uint16(v[0])<<8 | uint16(v[1]), Total: v[2], Seq: v[3]}
		case id == 0x04 && n == 2:
			d.Ports = &Ports{Dst: uint16(v[0]), Src: uint16(v[1])}
		case id == 0x05 && n == 4:
			d.Ports = &Ports{Dst: uint16(v[0])<<8 | uint16(v[1]), Src: uint16(v[2])<<8 | uint16(v[3])}
		}
	}
}

// ParseDeliver decodes a received message from the hexadecimal form a modem
// gives, which starts with the service centre address.
func ParseDeliver(hexPDU string) (*Deliver, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexPDU))
	if err != nil {
		return nil, fmt.Errorf("pdu: %w", err)
	}
	r := &reader{b: raw}
	r.take(int(r.byte())) // service centre address
	first := r.byte()
	if r.err == nil && first&0x03 != 0 {
		return nil, errors.New("pdu: not an SMS-DELIVER")
	}
	d := &Deliver{From: r.address()}
	r.byte() // protocol identifier
	dcs := r.byte()
	d.Time = r.timestamp()
	udl := int(r.byte())
	if r.err != nil {
		return nil, r.err
	}
	alphabet, err := coding(dcs)
	if err != nil {
		return nil, err
	}
	ud := r.b
	skip := 0 // octets of user data header, with its length octet
	if first&0x40 != 0 {
		if len(ud) == 0 || 1+int(ud[0]) > len(ud) {
			return nil, errShort
		}
		skip = 1 + int(ud[0])
		header(ud[1:skip], d)
	}
	switch alphabet {
	case codingDefault:
		// The length counts septets, those of the header included, and the
		// text starts on a septet boundary after it.
		headerSeptets := (skip*8 + 6) / 7
		if udl < headerSeptets || (udl*7+7)/8 > len(ud) {
			return nil, errShort
		}
		d.Text = fromSeptets(unpack(ud, headerSeptets*7, udl-headerSeptets))
	case coding8bit:
		if udl > len(ud) || udl < skip {
			return nil, errShort
		}
		d.Data = append([]byte(nil), ud[skip:udl]...)
	case codingUCS2:
		if udl > len(ud) || udl < skip {
			return nil, errShort
		}
		b := ud[skip:udl]
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		}
		d.Units, d.Text = u, string(utf16.Decode(u))
	}
	return d, nil
}

// Status is what the service centre reports became of a sent message
// (SMS-STATUS-REPORT, section 9.2.2.3).
type Status struct {
	Ref  uint8 // the message reference the sent message was given
	To   string
	Time time.Time // when it became so
	// Delivered means the message was received. Failed means it never
	// will be: neither, and the centre still tries.
	Delivered bool
	Failed    bool
}

// ErrNotStatus means a message is no status report.
var ErrNotStatus = errors.New("pdu: not an SMS-STATUS-REPORT")

// ParseStatus decodes a status report from the hexadecimal form a modem
// gives, which starts with the service centre address.
func ParseStatus(hexPDU string) (*Status, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexPDU))
	if err != nil {
		return nil, fmt.Errorf("pdu: %w", err)
	}
	r := &reader{b: raw}
	r.take(int(r.byte())) // service centre address
	if first := r.byte(); r.err == nil && first&0x03 != 0x02 {
		return nil, ErrNotStatus
	}
	s := &Status{Ref: r.byte(), To: r.address()}
	r.timestamp() // when the centre took the message
	s.Time = r.timestamp()
	// The status (section 9.2.3.15): 0 is received; from 0x40 on, bit 7
	// apart, the centre has given up.
	st := r.byte()
	if r.err != nil {
		return nil, r.err
	}
	s.Delivered, s.Failed = st == 0x00, st&0x7f >= 0x40
	return s, nil
}

// Submit is one SMS-SUBMIT ready to hand to a modem.
type Submit struct {
	Hex    string // with an empty service centre address, so the SIM's is used
	Length int    // octets of the transfer PDU, as "+CMGS" wants it
}

const (
	maxSeptets     = 160
	maxPartSeptets = 153
	maxUCS2        = 70
	maxPartUCS2    = 67
	maxParts       = 255
)

// EncodeSubmit builds the messages that carry text to a number: one, or the
// parts of a concatenated message with reference ref if it is too long for
// one. Text outside the default alphabet is sent as UCS2. report asks the
// service centre for a status report on each.
func EncodeSubmit(to, text string, ref uint8, report bool) ([]Submit, error) {
	international := strings.HasPrefix(to, "+")
	digits := strings.TrimPrefix(to, "+")
	if digits == "" || len(digits) > 20 {
		return nil, fmt.Errorf("pdu: bad number %q", to)
	}
	addr := []byte{byte(len(digits)), 0x81}
	if international {
		addr[1] = 0x91
	}
	for i := 0; i < len(digits); i += 2 {
		nib := func(c byte) (byte, error) {
			switch {
			case c >= '0' && c <= '9':
				return c - '0', nil
			case c == '*':
				return 0x0a, nil
			case c == '#':
				return 0x0b, nil
			case c >= 'A' && c <= 'C':
				return c - 'A' + 0x0c, nil
			}
			return 0, fmt.Errorf("pdu: bad number %q", to)
		}
		l, err := nib(digits[i])
		if err != nil {
			return nil, err
		}
		h := byte(0x0f) // fills the last octet of an odd number
		if i+1 < len(digits) {
			if h, err = nib(digits[i+1]); err != nil {
				return nil, err
			}
		}
		addr = append(addr, h<<4|l)
	}

	// Split the text into the user data of each part.
	var parts [][]byte // septets, or UCS2 octets
	var dcs byte
	if s, ok := septets(text); ok {
		if len(s) <= maxSeptets {
			parts = [][]byte{s}
		} else {
			for len(s) > 0 {
				n := min(maxPartSeptets, len(s))
				if n < len(s) && s[n-1] == escape {
					n-- // keep an escape with its character
				}
				parts = append(parts, s[:n])
				s = s[n:]
			}
		}
	} else {
		dcs = 0x08
		u := utf16.Encode([]rune(text))
		limit := maxUCS2
		if len(u) > maxUCS2 {
			limit = maxPartUCS2
		}
		for first := true; first || len(u) > 0; first = false {
			n := min(limit, len(u))
			if n < len(u) && utf16.IsSurrogate(rune(u[n-1])) && u[n-1] < 0xdc00 {
				n-- // keep a surrogate pair together
			}
			b := make([]byte, 0, 2*n)
			for _, c := range u[:n] {
				b = append(b, byte(c>>8), byte(c))
			}
			parts = append(parts, b)
			u = u[n:]
		}
	}
	if len(parts) > maxParts {
		return nil, errors.New("pdu: the text is too long")
	}

	out := make([]Submit, 0, len(parts))
	for i, part := range parts {
		first := byte(0x01) // SMS-SUBMIT, no validity period
		if report {
			first |= 0x20 // TP-Status-Report-Request
		}
		var udh []byte
		if len(parts) > 1 {
			first |= 0x40
			udh = []byte{0x05, 0x00, 0x03, ref, byte(len(parts)), byte(i + 1)}
		}
		tpdu := append([]byte{first, 0x00}, addr...)
		tpdu = append(tpdu, 0x00, dcs)
		if dcs == 0 {
			headerSeptets := (len(udh)*8 + 6) / 7
			tpdu = append(tpdu, byte(headerSeptets+len(part)))
			body := pack(part, headerSeptets*7)
			copy(body, udh)
			tpdu = append(tpdu, body...)
		} else {
			tpdu = append(tpdu, byte(len(udh)+len(part)))
			tpdu = append(tpdu, udh...)
			tpdu = append(tpdu, part...)
		}
		out = append(out, Submit{Hex: "00" + strings.ToUpper(hex.EncodeToString(tpdu)), Length: len(tpdu)})
	}
	return out, nil
}
