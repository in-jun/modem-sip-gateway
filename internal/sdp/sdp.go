// Package sdp reads and writes the session descriptions (RFC 8866) used in
// the offer/answer exchange (RFC 3264) of an audio call, including the SDES
// crypto attribute (RFC 4568).
package sdp

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Transport protocols of an audio stream.
const (
	ProtoAVP  = "RTP/AVP"
	ProtoSAVP = "RTP/SAVP"
)

// Format is one payload format of a media stream.
type Format struct {
	PayloadType uint8
	Name        string // encoding name, e.g. "PCMU"; empty if no rtpmap was given
	ClockRate   int
	Params      string // fmtp
}

// Crypto is one SDES crypto attribute.
type Crypto struct {
	Tag     int
	Suite   string
	KeyInfo string // "inline:..."
}

// Media is one media description.
type Media struct {
	Type  string
	Port  int
	Proto string
	Addr  string // connection address; empty to use the session's
	// Formats are the RTP payload types of the stream; Fmt is its format
	// list as it was written, which need not be payload types.
	Formats   []Format
	Fmt       []string
	Crypto    []Crypto
	Direction string // sendrecv, sendonly, recvonly or inactive; empty means sendrecv
	Ptime     int
	RTCPMux   bool
}

// Session is a session description.
type Session struct {
	User    string
	ID      uint64
	Version uint64
	Origin  string // origin address
	Addr    string // session-level connection address
	// Direction is the direction of the streams that name none.
	Direction string
	Media     []Media
}

// The payload types RFC 3551 assigns statically; an rtpmap may be omitted
// for them.
var static = map[uint8]Format{
	0: {0, "PCMU", 8000, ""},
	8: {8, "PCMA", 8000, ""},
	9: {9, "G722", 8000, ""},
}

func addrType(addr string) string {
	if strings.Contains(addr, ":") {
		return "IP6"
	}
	return "IP4"
}

// Marshal returns the wire form of s.
func (s *Session) Marshal() []byte {
	var b strings.Builder
	user := s.User
	if user == "" {
		user = "-"
	}
	fmt.Fprintf(&b, "v=0\r\no=%s %d %d IN %s %s\r\ns=-\r\n", user, s.ID, s.Version, addrType(s.Origin), s.Origin)
	if s.Addr != "" {
		fmt.Fprintf(&b, "c=IN %s %s\r\n", addrType(s.Addr), s.Addr)
	}
	b.WriteString("t=0 0\r\n")
	for _, m := range s.Media {
		fmt.Fprintf(&b, "m=%s %d %s", m.Type, m.Port, m.Proto)
		for _, f := range m.Formats {
			fmt.Fprintf(&b, " %d", f.PayloadType)
		}
		if len(m.Formats) == 0 {
			for _, f := range m.Fmt {
				b.WriteString(" " + f)
			}
		}
		b.WriteString("\r\n")
		if m.Addr != "" {
			fmt.Fprintf(&b, "c=IN %s %s\r\n", addrType(m.Addr), m.Addr)
		}
		for _, f := range m.Formats {
			if f.Name != "" {
				fmt.Fprintf(&b, "a=rtpmap:%d %s/%d\r\n", f.PayloadType, f.Name, f.ClockRate)
			}
			if f.Params != "" {
				fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", f.PayloadType, f.Params)
			}
		}
		if m.Ptime > 0 {
			fmt.Fprintf(&b, "a=ptime:%d\r\n", m.Ptime)
		}
		for _, c := range m.Crypto {
			fmt.Fprintf(&b, "a=crypto:%d %s %s\r\n", c.Tag, c.Suite, c.KeyInfo)
		}
		if m.RTCPMux {
			b.WriteString("a=rtcp-mux\r\n")
		}
		if m.Direction != "" {
			fmt.Fprintf(&b, "a=%s\r\n", m.Direction)
		}
	}
	return []byte(b.String())
}

// Parse decodes a session description. Lines it has no use for are skipped.
func Parse(data []byte) (*Session, error) {
	s := &Session{}
	var m *Media
	sawVersion, sawOrigin := false, false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 2 || line[1] != '=' {
			if strings.TrimSpace(line) == "" {
				continue
			}
			return nil, fmt.Errorf("sdp: malformed line %q", line)
		}
		val := line[2:]
		switch line[0] {
		case 'v':
			if val != "0" {
				return nil, fmt.Errorf("sdp: unsupported version %q", val)
			}
			sawVersion = true
		case 'o':
			f := strings.Fields(val)
			if len(f) != 6 {
				return nil, fmt.Errorf("sdp: malformed origin %q", val)
			}
			sawOrigin = true
			s.User = f[0]
			s.ID, _ = strconv.ParseUint(f[1], 10, 64)
			s.Version, _ = strconv.ParseUint(f[2], 10, 64)
			s.Origin = f[5]
		case 'c':
			f := strings.Fields(val)
			if len(f) != 3 || f[0] != "IN" {
				return nil, fmt.Errorf("sdp: malformed connection %q", val)
			}
			addr, _, _ := strings.Cut(f[2], "/")
			if m != nil {
				m.Addr = addr
			} else {
				s.Addr = addr
			}
		case 'm':
			f := strings.Fields(val)
			if len(f) < 3 {
				return nil, fmt.Errorf("sdp: malformed media %q", val)
			}
			portStr, _, _ := strings.Cut(f[1], "/")
			port, err := strconv.Atoi(portStr)
			if err != nil || port < 0 || port > 65535 {
				return nil, fmt.Errorf("sdp: bad port in %q", val)
			}
			s.Media = append(s.Media, Media{Type: f[0], Port: port, Proto: f[2], Fmt: f[3:]})
			m = &s.Media[len(s.Media)-1]
			for _, pt := range f[3:] {
				n, err := strconv.ParseUint(pt, 10, 7)
				if err != nil {
					continue // not an RTP payload type
				}
				format := Format{PayloadType: uint8(n)}
				if st, ok := static[uint8(n)]; ok {
					format = st
				}
				m.Formats = append(m.Formats, format)
			}
		case 'a':
			if m != nil {
				m.attribute(val)
			} else if val == "sendrecv" || val == "sendonly" || val == "recvonly" || val == "inactive" {
				s.Direction = val
			}
		}
	}
	if !sawVersion || !sawOrigin {
		return nil, errors.New("sdp: no version or origin line")
	}
	return s, nil
}

func (m *Media) format(pt string) *Format {
	n, err := strconv.ParseUint(pt, 10, 7)
	if err != nil {
		return nil
	}
	for i := range m.Formats {
		if m.Formats[i].PayloadType == uint8(n) {
			return &m.Formats[i]
		}
	}
	return nil
}

func (m *Media) attribute(val string) {
	name, rest, _ := strings.Cut(val, ":")
	switch name {
	case "rtpmap":
		pt, enc, _ := strings.Cut(rest, " ")
		if f := m.format(pt); f != nil {
			parts := strings.Split(strings.TrimSpace(enc), "/")
			f.Name = parts[0]
			if len(parts) > 1 {
				f.ClockRate, _ = strconv.Atoi(parts[1])
			}
		}
	case "fmtp":
		pt, params, _ := strings.Cut(rest, " ")
		if f := m.format(pt); f != nil {
			f.Params = strings.TrimSpace(params)
		}
	case "ptime":
		m.Ptime, _ = strconv.Atoi(strings.TrimSpace(rest))
	case "crypto":
		f := strings.Fields(rest)
		if len(f) >= 3 && !slices.ContainsFunc(f[3:], demanded) {
			tag, _ := strconv.Atoi(f[0])
			// Of several keys separated by ";" the first is used.
			key, _, _ := strings.Cut(f[2], ";")
			m.Crypto = append(m.Crypto, Crypto{Tag: tag, Suite: f[1], KeyInfo: key})
		}
	case "rtcp-mux":
		m.RTCPMux = true
	case "sendrecv", "sendonly", "recvonly", "inactive":
		m.Direction = name
	}
}

// demanded reports whether a session parameter of a crypto attribute has to
// be supported for the attribute to be taken (RFC 4568 section 6.3): one is
// that does not start with "-", but for WSH, which only tells of the
// sender's own replay window.
func demanded(param string) bool {
	return !strings.HasPrefix(param, "-") && !strings.HasPrefix(param, "WSH=")
}

// Audio returns the first audio stream, or nil.
func (s *Session) Audio() *Media {
	for i := range s.Media {
		if s.Media[i].Type == "audio" {
			return &s.Media[i]
		}
	}
	return nil
}

// Dir returns the direction of stream m as the one that described it sees
// it: sendrecv, sendonly, recvonly or inactive (RFC 4566 section 6).
func (s *Session) Dir(m *Media) string {
	switch {
	case m.Direction != "":
		return m.Direction
	case s.Direction != "":
		return s.Direction
	}
	return "sendrecv"
}

// ConnAddr returns the address media m is to be sent to.
func (s *Session) ConnAddr(m *Media) string {
	if m.Addr != "" {
		return m.Addr
	}
	return s.Addr
}

// Find returns the format with the given encoding name and clock rate.
func (m *Media) Find(name string, clockRate int) *Format {
	for i := range m.Formats {
		if strings.EqualFold(m.Formats[i].Name, name) && m.Formats[i].ClockRate == clockRate {
			return &m.Formats[i]
		}
	}
	return nil
}
