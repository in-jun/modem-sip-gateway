// Package sip implements a SIP user agent (RFC 3261): message syntax, digest
// authentication, the UDP, TCP and TLS transports, transactions, dialogs,
// registration and the MESSAGE method (RFC 3428).
package sip

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Request methods.
const (
	INVITE   = "INVITE"
	ACK      = "ACK"
	BYE      = "BYE"
	CANCEL   = "CANCEL"
	OPTIONS  = "OPTIONS"
	REGISTER = "REGISTER"
	MESSAGE  = "MESSAGE"
)

const version = "SIP/2.0"

// Limits on what is accepted from the network.
const (
	maxLineLen    = 8192
	maxHeaders    = 256
	maxBodyLen    = 64 << 10
	maxMessageLen = 128 << 10
)

// Header is one header field.
type Header struct {
	Name, Value string
}

// Message is a SIP request or response.
type Message struct {
	// A request has Method and URI set; a response has Status and Reason.
	Method string
	URI    string
	Status int
	Reason string

	Headers []Header
	Body    []byte
}

// IsRequest reports whether m is a request.
func (m *Message) IsRequest() bool { return m.Method != "" }

// The compact header forms of RFC 3261 section 7.3.3 and of the extensions
// in use here.
var compact = map[string]string{
	"i": "call-id", "m": "contact", "e": "content-encoding", "l": "content-length",
	"c": "content-type", "f": "from", "s": "subject", "k": "supported", "t": "to", "v": "via",
}

func canonical(name string) string {
	name = strings.ToLower(name)
	if long, ok := compact[name]; ok {
		return long
	}
	return name
}

// Get returns the first value of the header, or "".
func (m *Message) Get(name string) string {
	name = canonical(name)
	for _, h := range m.Headers {
		if canonical(h.Name) == name {
			return h.Value
		}
	}
	return ""
}

// Values returns every value of the header in order, with comma-separated
// lists split into their elements.
func (m *Message) Values(name string) []string {
	name = canonical(name)
	var out []string
	for _, h := range m.Headers {
		if canonical(h.Name) == name {
			out = append(out, splitList(h.Value)...)
		}
	}
	return out
}

// Fields returns the value of every field of the header, unsplit, for
// headers such as the authentication ones whose value contains commas.
func (m *Message) Fields(name string) []string {
	name = canonical(name)
	var out []string
	for _, h := range m.Headers {
		if canonical(h.Name) == name {
			out = append(out, h.Value)
		}
	}
	return out
}

// Set replaces every value of the header with one value.
func (m *Message) Set(name, value string) {
	m.Del(name)
	m.Headers = append(m.Headers, Header{name, value})
}

// Add appends a header field.
func (m *Message) Add(name, value string) {
	m.Headers = append(m.Headers, Header{name, value})
}

// Del removes every value of the header.
func (m *Message) Del(name string) {
	name = canonical(name)
	out := m.Headers[:0]
	for _, h := range m.Headers {
		if canonical(h.Name) != name {
			out = append(out, h)
		}
	}
	m.Headers = out
}

// splitList splits a header value at the commas that are outside quoted
// strings and angle brackets.
func splitList(s string) []string {
	var out []string
	quoted, angle, start := false, false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quoted:
			if c == '\\' {
				i++
			} else if c == '"' {
				quoted = false
			}
		case c == '"':
			quoted = true
		case c == '<':
			angle = true
		case c == '>':
			angle = false
		case c == ',' && !angle:
			out = append(out, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// CSeq returns the sequence number and method of the CSeq header.
func (m *Message) CSeq() (uint32, string) {
	num, method, _ := strings.Cut(strings.TrimSpace(m.Get("CSeq")), " ")
	n, _ := strconv.ParseUint(num, 10, 32)
	return uint32(n), strings.TrimSpace(method)
}

// Marshal returns the wire form of m. Content-Length is always written from
// the body.
func (m *Message) Marshal() []byte {
	var b bytes.Buffer
	if m.IsRequest() {
		fmt.Fprintf(&b, "%s %s %s\r\n", m.Method, m.URI, version)
	} else {
		fmt.Fprintf(&b, "%s %d %s\r\n", version, m.Status, m.Reason)
	}
	for _, h := range m.Headers {
		if canonical(h.Name) == "content-length" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", h.Name, h.Value)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(m.Body))
	b.Write(m.Body)
	return b.Bytes()
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull || len(line) > maxLineLen {
		return "", errors.New("sip: line too long")
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// Read reads one message from a stream. Empty lines before the start line,
// which are keep-alives (RFC 5626 section 3.5.1), are skipped; blank is
// called for each of them.
func Read(r *bufio.Reader, blank func()) (*Message, error) {
	var line string
	var err error
	for {
		if line, err = readLine(r); err != nil {
			return nil, err
		}
		if line != "" {
			break
		}
		if blank != nil {
			blank()
		}
	}
	size := len(line)
	m, err := parseHead(line, func() (string, error) {
		line, err := readLine(r)
		if size += len(line); size > maxMessageLen {
			return "", errors.New("sip: message too long")
		}
		return line, err
	})
	if err != nil {
		return nil, err
	}
	cl := m.Get("Content-Length")
	if cl == "" {
		return nil, errors.New("sip: no Content-Length on a stream")
	}
	n, err := strconv.Atoi(strings.TrimSpace(cl))
	if err != nil || n < 0 || n > maxBodyLen {
		return nil, fmt.Errorf("sip: bad Content-Length %q", cl)
	}
	m.Body = make([]byte, n)
	if _, err := io.ReadFull(r, m.Body); err != nil {
		return nil, err
	}
	return m, nil
}

// Parse decodes one message from a datagram.
func Parse(data []byte) (*Message, error) {
	if len(data) > maxMessageLen {
		return nil, errors.New("sip: message too long")
	}
	data = bytes.TrimLeft(data, "\r\n")
	head, body, found := bytes.Cut(data, []byte("\r\n\r\n"))
	if !found {
		if head, body, found = bytes.Cut(data, []byte("\n\n")); !found {
			return nil, errors.New("sip: no end of headers")
		}
	}
	lines := strings.Split(string(head), "\n")
	i := 0
	next := func() (string, error) {
		i++
		if i >= len(lines) {
			return "", nil
		}
		return strings.TrimRight(lines[i], "\r"), nil
	}
	m, err := parseHead(strings.TrimRight(lines[0], "\r"), next)
	if err != nil {
		return nil, err
	}
	if cl := m.Get("Content-Length"); cl != "" {
		n, err := strconv.Atoi(strings.TrimSpace(cl))
		if err != nil || n < 0 || n > len(body) {
			return nil, fmt.Errorf("sip: bad Content-Length %q", cl)
		}
		body = body[:n]
	}
	m.Body = append([]byte(nil), body...)
	return m, nil
}

// parseHead parses the start line and the header lines that next returns
// until it returns an empty line.
func parseHead(start string, next func() (string, error)) (*Message, error) {
	m := &Message{}
	if rest, ok := strings.CutPrefix(start, version+" "); ok {
		code, reason, _ := strings.Cut(rest, " ")
		n, err := strconv.Atoi(code)
		if err != nil || n < 100 || n > 699 {
			return nil, fmt.Errorf("sip: bad status line %q", start)
		}
		m.Status, m.Reason = n, reason
	} else {
		f := strings.Split(start, " ")
		if len(f) != 3 || f[2] != version || f[0] == "" || f[1] == "" {
			return nil, fmt.Errorf("sip: bad request line %q", start)
		}
		m.Method, m.URI = f[0], f[1]
	}
	for {
		line, err := next()
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			// A folded line continues the previous header.
			if len(m.Headers) == 0 {
				return nil, errors.New("sip: continuation before any header")
			}
			m.Headers[len(m.Headers)-1].Value += " " + strings.TrimSpace(line)
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimRight(name, " \t")
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return nil, fmt.Errorf("sip: bad header line %q", line)
		}
		if len(m.Headers) >= maxHeaders {
			return nil, errors.New("sip: too many headers")
		}
		m.Headers = append(m.Headers, Header{name, strings.TrimSpace(value)})
	}
	for _, name := range []string{"Via", "From", "To", "Call-ID", "CSeq"} {
		if m.Get(name) == "" {
			return nil, fmt.Errorf("sip: no %s header", name)
		}
	}
	// These say whose message it is and where it ends: a second one, or
	// one that cannot be read, leaves that open (RFC 3261 section 7.3.1).
	for _, name := range []string{"From", "To", "Call-ID", "CSeq", "Max-Forwards", "Content-Length"} {
		if len(m.Fields(name)) > 1 {
			return nil, fmt.Errorf("sip: more than one %s header", name)
		}
	}
	for _, name := range []string{"From", "To"} {
		if !balanced(m.Get(name)) {
			return nil, fmt.Errorf("sip: bad %s header %q", name, m.Get(name))
		}
	}
	if seq, method := m.CSeq(); method == "" || (m.IsRequest() && method != m.Method) || seq > 1<<31 {
		return nil, fmt.Errorf("sip: bad CSeq %q", m.Get("CSeq"))
	}
	return m, nil
}

// Received marks the topmost Via of the request m with where the request
// came from: "received" if that is not the host the Via names, and with a
// "rport" that asks for it both that and the port (RFC 3261 section 18.2.1,
// RFC 3581 section 4). It reports whether the port was asked for.
func (m *Message) Received(ip net.IP, port int) (rport bool) {
	for i, h := range m.Headers {
		if canonical(h.Name) != "via" {
			continue
		}
		list := splitList(h.Value)
		if len(list) == 0 {
			return false
		}
		v, err := ParseVia(list[0])
		if err != nil {
			return false
		}
		sentBy, _, _ := strings.Cut(list[0], ";")
		top := strings.TrimSpace(sentBy)
		for _, p := range strings.Split(v.Params, ";") {
			k, _, valued := strings.Cut(strings.TrimSpace(p), "=")
			switch k = strings.TrimSpace(k); {
			case k == "" || strings.EqualFold(k, "received"):
			case strings.EqualFold(k, "rport") && !valued:
				rport = true
				top += ";rport=" + strconv.Itoa(port)
			default:
				top += ";" + strings.TrimSpace(p)
			}
		}
		if rport || !strings.EqualFold(strings.Trim(v.Host, "[]"), ip.String()) {
			top += ";received=" + ip.String()
		}
		list[0] = top
		m.Headers[i].Value = strings.Join(list, ", ")
		return rport
	}
	return false
}

// Response returns a response to the request m with the headers that
// RFC 3261 section 8.2.6 copies from it. toTag is added to the To header if
// that has no tag yet.
func (m *Message) Response(status int, reason, toTag string) *Message {
	r := &Message{Status: status, Reason: reason}
	for _, h := range m.Headers {
		switch canonical(h.Name) {
		case "via":
			r.Add("Via", h.Value)
		case "record-route":
			r.Add("Record-Route", h.Value)
		}
	}
	r.Add("From", m.Get("From"))
	to := m.Get("To")
	if toTag != "" && status != 100 {
		if a, err := ParseAddr(to); err == nil && a.Param("tag") == "" {
			to += ";tag=" + toTag
		}
	}
	r.Add("To", to)
	r.Add("Call-ID", m.Get("Call-ID"))
	r.Add("CSeq", m.Get("CSeq"))
	return r
}

// URI is a SIP or SIPS URI.
type URI struct {
	Scheme string // "sip" or "sips"
	User   string
	Host   string
	Port   int    // 0 when absent
	Params string // ";name=value" parameters, including the leading ";"
}

// ParseURI parses a SIP or SIPS URI. URI headers ("?name=value") are dropped.
func ParseURI(s string) (URI, error) {
	var u URI
	scheme, rest, ok := strings.Cut(s, ":")
	u.Scheme = strings.ToLower(scheme)
	if !ok || (u.Scheme != "sip" && u.Scheme != "sips") {
		return u, fmt.Errorf("sip: not a SIP URI: %q", s)
	}
	// A user may hold "?" and ";" as they are, and nothing after it "@".
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		user, _, _ := strings.Cut(rest[:at], ":")
		var err error
		if u.User, err = url.PathUnescape(user); err != nil {
			return u, fmt.Errorf("sip: bad user in %q", s)
		}
		rest = rest[at+1:]
	}
	rest, _, _ = strings.Cut(rest, "?")
	hostport := rest
	if i := strings.Index(rest, ";"); i >= 0 {
		hostport, u.Params = rest[:i], rest[i:]
	}
	u.Host = hostport
	if strings.HasPrefix(hostport, "[") {
		end := strings.Index(hostport, "]")
		if end < 0 {
			return u, fmt.Errorf("sip: bad host in %q", s)
		}
		u.Host, hostport = hostport[:end+1], hostport[end+1:]
		if hostport != "" && hostport[0] != ':' {
			return u, fmt.Errorf("sip: bad host in %q", s)
		}
		hostport = "x" + hostport
	}
	if h, p, ok := strings.Cut(hostport, ":"); ok {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return u, fmt.Errorf("sip: bad port in %q", s)
		}
		u.Port = port
		if !strings.HasPrefix(u.Host, "[") {
			u.Host = h
		}
	}
	if !validHost(u.Host) {
		return u, fmt.Errorf("sip: bad host in %q", s)
	}
	return u, nil
}

// validHost reports whether s is a host as RFC 3261 section 25.1 writes
// one: a name or an IPv4 address, or an IPv6 address in brackets.
func validHost(s string) bool {
	if inner, ok := strings.CutPrefix(s, "["); ok {
		addr, err := netip.ParseAddr(strings.TrimSuffix(inner, "]"))
		return err == nil && addr.Is6() && addr.Zone() == ""
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	return s != ""
}

// Param returns the value of a URI parameter and whether it is present.
func (u URI) Param(name string) (string, bool) {
	return param(u.Params, name)
}

func (u URI) String() string {
	if u.Scheme == "tel" {
		return "tel:" + u.User + u.Params
	}
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteByte(':')
	if u.User != "" {
		// What may stand in a user as it is (RFC 3261 section 25.1); the
		// rest is escaped.
		for _, c := range []byte(u.User) {
			switch {
			case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', strings.IndexByte("-_.!~*'()&=+$,;?/", c) >= 0:
				b.WriteByte(c)
			default:
				fmt.Fprintf(&b, "%%%02X", c)
			}
		}
		b.WriteByte('@')
	}
	b.WriteString(u.Host)
	if u.Port != 0 {
		fmt.Fprintf(&b, ":%d", u.Port)
	}
	b.WriteString(u.Params)
	return b.String()
}

// param looks a parameter up in a ";name=value;name" list.
func param(params, name string) (string, bool) {
	for _, p := range strings.Split(params, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(strings.TrimSpace(k), name) && k != "" {
			v = strings.TrimSpace(v)
			if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
				v = v[1 : len(v)-1]
			}
			return v, true
		}
	}
	return "", false
}

// Addr is the value of a From, To, Contact, Route or Record-Route header:
// a URI with an optional display name and header parameters.
type Addr struct {
	Display string
	URI     URI
	Params  string // header parameters, including the leading ";"
}

// ParseAddr parses a name-addr or addr-spec with its header parameters.
func ParseAddr(s string) (Addr, error) {
	var a Addr
	s = strings.TrimSpace(s)
	var uri string
	if lt := indexUnquoted(s, '<'); lt >= 0 {
		gt := strings.IndexByte(s[lt:], '>')
		if gt < 0 {
			return a, fmt.Errorf("sip: unbalanced <> in %q", s)
		}
		a.Display = unquote(strings.TrimSpace(s[:lt]))
		uri = s[lt+1 : lt+gt]
		a.Params = strings.TrimSpace(s[lt+gt+1:])
	} else {
		// Without brackets every parameter belongs to the header.
		uri = s
		if i := strings.Index(s, ";"); i >= 0 {
			uri, a.Params = s[:i], s[i:]
		}
	}
	uri = strings.TrimSpace(uri)
	if scheme, number, _ := strings.Cut(uri, ":"); strings.EqualFold(scheme, "tel") && telephone(number) {
		// A telephone number (RFC 3966) names a party as a SIP URI does.
		a.URI.Scheme = "tel"
		if i := strings.Index(number, ";"); i >= 0 {
			number, a.URI.Params = number[:i], number[i:]
		}
		a.URI.User = number
		return a, nil
	}
	var err error
	a.URI, err = ParseURI(uri)
	return a, err
}

// telephone reports whether s is what a tel URI has after its scheme: digits
// with separators, or a local number, and parameters (RFC 3966 section 3).
func telephone(s string) bool {
	number, params, _ := strings.Cut(s, ";")
	return number != "" && strings.Trim(number, "+0123456789-.()*#ABCDEFabcdef") == "" && !strings.ContainsAny(params, "<> \"")
}

// parseTarget parses a Contact value, whose URI is where requests go and so
// is a SIP one.
func parseTarget(s string) (Addr, error) {
	a, err := ParseAddr(s)
	if err == nil && a.URI.Scheme == "tel" {
		err = errors.New("sip: a contact that is no SIP address")
	}
	return a, err
}

// balanced reports whether every quote and angle bracket of an address is
// closed.
func balanced(s string) bool {
	quoted, bracket := false, false
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '"':
			quoted = !quoted
		case quoted:
		case s[i] == '<' || s[i] == '>':
			if bracket != (s[i] == '>') {
				return false
			}
			bracket = !bracket
		}
	}
	return !quoted && !bracket
}

func indexUnquoted(s string, c byte) int {
	quoted := false
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '"':
			quoted = !quoted
		case s[i] == c && !quoted:
			return i
		}
	}
	return -1
}

// Param returns the value of a header parameter, or "".
func (a Addr) Param(name string) string {
	v, _ := param(a.Params, name)
	return v
}

func (a Addr) String() string {
	s := "<" + a.URI.String() + ">" + a.Params
	if a.Display != "" {
		s = quote(a.Display) + " " + s
	}
	return s
}

// unquote reads what quote writes (the quoted string of RFC 3261 section
// 25.1); a string without quotes is returned as it is.
func unquote(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	s = s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Via is one Via header value.
type Via struct {
	Transport string // upper case: UDP, TCP or TLS
	Host      string
	Port      int
	Params    string
}

// ParseVia parses one Via header value.
func ParseVia(s string) (Via, error) {
	var v Via
	// Whitespace is allowed around the slashes of the sent-protocol.
	parts := strings.SplitN(s, "/", 3)
	if len(parts) != 3 || strings.TrimSpace(parts[0])+"/"+strings.TrimSpace(parts[1]) != version {
		return v, fmt.Errorf("sip: bad Via %q", s)
	}
	transport, rest, ok := strings.Cut(strings.TrimSpace(parts[2]), " ")
	if !ok {
		return v, fmt.Errorf("sip: bad Via %q", s)
	}
	v.Transport = strings.ToUpper(transport)
	sentBy := strings.TrimSpace(rest)
	if i := strings.Index(sentBy, ";"); i >= 0 {
		sentBy, v.Params = strings.TrimSpace(sentBy[:i]), sentBy[i:]
	}
	// What is sent by is a host and a port, as in a URI without a user.
	u, err := ParseURI("sip:" + sentBy)
	if err != nil || strings.ContainsAny(sentBy, "@?") {
		return v, fmt.Errorf("sip: bad Via %q", s)
	}
	v.Host, v.Port = u.Host, u.Port
	return v, nil
}

// Param returns the value of a Via parameter, or "".
func (v Via) Param(name string) string {
	val, _ := param(v.Params, name)
	return val
}
