// Package mms decodes the multimedia messages a terminal receives and
// encodes those it sends (OMA-TS-MMS-ENC, on the binary encoding of WAP-230
// WSP).
package mms

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"mime"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Message types (OMA-TS-MMS-ENC section 7.3.30).
const (
	typeSendReq      = 128
	typeSendConf     = 129
	typeNotification = 130
	typeNotifyResp   = 131
	typeRetrieveConf = 132
	typeDeliveryInd  = 134
)

// Header fields (section 7.4).
const (
	fieldContentLocation = 0x03
	fieldContentType     = 0x04
	fieldDate            = 0x05
	fieldDeliveryReport  = 0x06
	fieldFrom            = 0x09
	fieldMessageID       = 0x0b
	fieldMessageType     = 0x0c
	fieldVersion         = 0x0d
	fieldMessageSize     = 0x0e
	fieldResponseStatus  = 0x12
	fieldResponseText    = 0x13
	fieldStatus          = 0x15
	fieldSubject         = 0x16
	fieldTo              = 0x17
	fieldTransactionID   = 0x18
	fieldRetrieveStatus  = 0x19
)

// version is the version of the encoding that is written: 1.2.
const version = 0x92

// PushPort is the port a notification is addressed to in a short message
// (WAP-259 WDP).
const PushPort = 2948

var errShort = errors.New("mms: truncated")

type reader struct {
	b   []byte
	err error
}

func (r *reader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
	r.b = nil
}

func (r *reader) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.fail(errShort)
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) byte() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) peek() byte {
	if len(r.b) == 0 {
		r.fail(errShort)
		return 0
	}
	return r.b[0]
}

// uintvar reads a variable length unsigned integer (WSP section 8.1.2).
func (r *reader) uintvar() int {
	v := 0
	for range 5 {
		b := r.byte()
		v = v<<7 | int(b&0x7f)
		if b&0x80 == 0 {
			return v
		}
	}
	r.fail(errors.New("mms: integer too long"))
	return 0
}

// text reads a text string for a receiver to read: what is not UTF-8 in
// it is replaced.
func (r *reader) text() string {
	return strings.ToValidUTF8(r.octets(), "\ufffd")
}

// octets reads a text string as it is: octets up to a zero, after an
// optional quote octet that guards a first character above 127 (WSP
// section 8.4.2.1).
func (r *reader) octets() string {
	for i, c := range r.b {
		if c == 0 {
			s := r.take(i)
			r.take(1)
			if len(s) > 0 && (s[0] == 0x7f || s[0] == '"') {
				s = s[1:]
			}
			return string(s)
		}
	}
	r.fail(errShort)
	return ""
}

// valueLength reads the length that starts a value of general form.
func (r *reader) valueLength() int {
	b := r.byte()
	if b == 31 {
		return r.uintvar()
	}
	if b > 31 {
		r.fail(errors.New("mms: not a value length"))
		return 0
	}
	return int(b)
}

// integer reads a short or long integer.
func (r *reader) integer() int {
	b := r.peek()
	if b&0x80 != 0 {
		r.take(1)
		return int(b & 0x7f)
	}
	n := int(r.byte())
	if n > 8 {
		r.fail(errors.New("mms: integer too long"))
		return 0
	}
	v := 0
	for _, c := range r.take(n) {
		v = v<<8 | int(c)
	}
	return v
}

// skip passes over one value of any form: the first octet tells how long it
// is (WSP section 8.4.1.2).
func (r *reader) skip() {
	switch b := r.peek(); {
	case b <= 30:
		r.take(1 + int(b))
	case b == 31:
		r.take(1)
		r.take(r.uintvar())
	case b < 128:
		r.text()
	default:
		r.take(1)
	}
}

// Character sets by their IANA MIBenum.
const (
	charsetASCII = 3
	charsetUTF8  = 106
	charsetUCS2  = 1000
	charsetUTF16 = 1015
)

// decodeText returns text in a character set as UTF-8, and whether the
// character set is one that can be converted.
func decodeText(b []byte, charset int) (string, bool) {
	switch charset {
	case charsetASCII, charsetUTF8, 0:
		if utf8.Valid(b) {
			return string(b), true
		}
	case charsetUCS2, charsetUTF16:
		var order binary.ByteOrder = binary.BigEndian
		if len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe {
			order = binary.LittleEndian
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = order.Uint16(b[2*i:])
		}
		if len(u) > 0 && u[0] == 0xfeff { // the byte order mark
			u = u[1:]
		}
		return string(utf16.Decode(u)), true
	}
	return "", false
}

// encodedString reads a string that may name its character set (section
// 7.3.19). Text in a character set that cannot be converted is returned
// empty.
func (r *reader) encodedString() string {
	if r.peek() > 31 {
		return words(r.text())
	}
	v := &reader{b: r.take(r.valueLength())}
	charset := v.integer()
	raw := v.b
	if len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	if len(raw) > 0 && raw[0] == 0x7f {
		raw = raw[1:]
	}
	if v.err != nil {
		r.fail(v.err)
	}
	s, _ := decodeText(raw, charset)
	return s
}

// words decodes the encoded words of RFC 2047 in a text, which is how a
// name outside ASCII is written where no character set can be given. A text
// that cannot be decoded is returned as it is.
func words(s string) string {
	if decoded, err := new(mime.WordDecoder).DecodeHeader(s); err == nil {
		return strings.ToValidUTF8(decoded, "\ufffd")
	}
	return s
}

// address strips the type suffix of an address, as in
// "+821012345678/TYPE=PLMN".
func address(s string) string {
	s, _, _ = strings.Cut(s, "/TYPE=")
	return s
}

// Notification tells that a message waits at the centre
// (M-Notification.ind).
type Notification struct {
	TransactionID string
	From          string
	Subject       string
	Size          int
	Location      string // where to fetch the message from
}

// Report tells what became of a sent message at the one it was sent to
// (M-Delivery.ind).
type Report struct {
	MessageID string // the ID the centre gave the message when it took it
	To        string
	Time      time.Time
	// Delivered means the message was retrieved. Failure is why it never
	// will be, and empty while that is not known: a report with neither is
	// not the last of its message.
	Delivered bool
	Failure   string
}

// What a report says became of the message (section 7.3.54), and whether
// that is the end of it.
var deliveries = map[int]struct {
	name   string
	failed bool
}{
	0x80: {"expired", true}, 0x81: {"retrieved", false}, 0x82: {"rejected", true}, 0x83: {"deferred", false},
	0x84: {"unrecognised", true}, 0x85: {"indeterminate", false}, 0x86: {"forwarded", false}, 0x87: {"unreachable", true},
}

const delivered = 0x81

// Message is a retrieved message (M-Retrieve.conf).
type Message struct {
	ID      string
	From    string
	Subject string
	Parts   []Part
}

// Part is one body part of a message.
type Part struct {
	ContentType string // media type, with the character set of a text
	Name        string
	Data        []byte
}

// Text returns the part's text as UTF-8, if it is text in a character set
// that can be converted.
func (p Part) Text() (string, bool) {
	media, params, _ := strings.Cut(p.ContentType, ";")
	if media != "text/plain" {
		return "", false
	}
	charset := charsetUTF8
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(params), "charset=")) {
	case "", "utf-8", "us-ascii":
	case "utf-16", "iso-10646-ucs-2":
		charset = charsetUTF16
	default:
		return "", false
	}
	return decodeText(p.Data, charset)
}

type headers struct {
	messageType   int
	transactionID string
	messageID     string
	from          string
	to            []string
	subject       string
	size          int
	location      string
	date          int    // seconds since 1970
	delivery      int    // X-Mms-Status
	status        int    // X-Mms-Response-Status
	statusText    string // X-Mms-Response-Text
	retrieve      int    // X-Mms-Retrieve-Status; 0 if there is none
	contentType   string
	body          []byte // what follows the content type, which is the last header
}

// parseHeaders reads the headers of a message.
func parseHeaders(data []byte) (*headers, error) {
	r := &reader{b: data}
	h := &headers{}
	for len(r.b) > 0 && r.err == nil {
		if r.peek()&0x80 == 0 {
			// An application header: a name and a value as text.
			r.text()
			r.text()
			continue
		}
		switch r.byte() & 0x7f {
		case fieldMessageType:
			h.messageType = int(r.byte())
		case fieldTransactionID:
			h.transactionID = r.octets() // sent back as it came
		case fieldMessageID:
			h.messageID = r.text()
		case fieldContentLocation:
			h.location = r.octets()
		case fieldMessageSize:
			h.size = r.integer()
		case fieldSubject:
			h.subject = r.encodedString()
		case fieldTo:
			h.to = append(h.to, address(r.encodedString()))
		case fieldDate:
			h.date = r.integer()
		case fieldStatus:
			h.delivery = int(r.byte())
		case fieldResponseStatus:
			h.status = int(r.byte())
		case fieldRetrieveStatus:
			h.retrieve = int(r.byte())
		case fieldResponseText:
			h.statusText = r.encodedString()
		case fieldFrom:
			v := &reader{b: r.take(r.valueLength())}
			if v.byte() == 0x80 { // address present
				h.from = address(v.encodedString())
			}
		case fieldContentType:
			h.contentType, _, _ = r.contentType()
			h.body = r.b
			return h, r.err
		default:
			r.skip()
		}
	}
	return h, r.err
}

// The well-known media types that appear in messages (WSP table 40).
var mediaTypes = map[int]string{
	0x02: "text/html", 0x03: "text/plain", 0x06: "text/x-vcalendar", 0x07: "text/x-vcard",
	0x0b: "multipart/*", 0x0c: "multipart/mixed", 0x0d: "multipart/form-data", 0x0e: "multipart/byteranges", 0x0f: "multipart/alternative",
	0x1d: "image/gif", 0x1e: "image/jpeg", 0x1f: "image/tiff", 0x20: "image/png", 0x21: "image/vnd.wap.wbmp",
	0x23: "application/vnd.wap.multipart.mixed", 0x26: "application/vnd.wap.multipart.alternative",
	0x27: "application/xml", 0x28: "text/xml", 0x33: "application/vnd.wap.multipart.related", 0x3e: "application/vnd.wap.mms-message",
}

// The character sets that get a name in a content type.
var charsetNames = map[int]string{charsetASCII: "us-ascii", charsetUTF8: "utf-8", charsetUCS2: "iso-10646-ucs-2", charsetUTF16: "utf-16",
	4: "iso-8859-1", 36: "ks_c_5601-1987", 38: "euc-kr", 17: "shift_jis", 2025: "gb2312", 2026: "big5"}

// contentType reads a content type value (WSP section 8.4.2.24) and returns
// the media type, its character set as a MIBenum (0 if none) and its name
// parameter.
func (r *reader) contentType() (media string, charset int, name string) {
	b := r.peek()
	if b > 31 {
		// Constrained media: a well-known type or text.
		return r.mediaName(), 0, ""
	}
	v := &reader{b: r.take(r.valueLength())}
	media = v.mediaName()
	for len(v.b) > 0 && v.err == nil {
		p := v.peek()
		if p&0x80 == 0 {
			v.text() // an untyped parameter: its name, then its value
			v.skip()
			continue
		}
		v.take(1)
		switch p & 0x7f {
		case 0x01: // charset
			charset = v.integer()
		case 0x05, 0x17: // name
			name = v.text()
		default:
			v.skip()
		}
	}
	if v.err != nil {
		r.fail(v.err)
	}
	return media, charset, name
}

func (r *reader) mediaName() string {
	if r.peek() > 31 && r.peek() < 128 {
		return strings.ToLower(r.text())
	}
	code := r.integer()
	if name, ok := mediaTypes[code]; ok {
		return name
	}
	return fmt.Sprintf("application/x-wap-%d", code)
}

// ParsePush decodes what the data of a WAP push (WSP section 8.2.4.1)
// carries: the notification of a message, or the report on a sent one.
func ParsePush(data []byte) (*Notification, *Report, error) {
	h, err := pushed(data)
	switch {
	case err != nil:
		return nil, nil, err
	case h.messageType == typeNotification:
		if h.location == "" || h.transactionID == "" {
			return nil, nil, errors.New("mms: the notification lacks a location or a transaction ID")
		}
		return &Notification{TransactionID: h.transactionID, From: h.from, Subject: h.subject, Size: h.size, Location: h.location}, nil, nil
	case h.messageType == typeDeliveryInd:
		if h.messageID == "" {
			return nil, nil, errors.New("mms: the report lacks a message ID")
		}
		rep := &Report{MessageID: h.messageID, Time: time.Unix(int64(h.date), 0), Delivered: h.delivery == delivered}
		if len(h.to) > 0 {
			rep.To = h.to[0]
		}
		if d := deliveries[h.delivery]; d.failed {
			rep.Failure = d.name
		}
		return nil, rep, nil
	}
	return nil, nil, fmt.Errorf("mms: message type %d is neither a notification nor a report", h.messageType)
}

// pushed reads the headers of the message in a WAP push.
func pushed(data []byte) (*headers, error) {
	r := &reader{b: data}
	r.byte() // transaction ID
	if pduType := r.byte(); r.err == nil && pduType != 0x06 {
		return nil, fmt.Errorf("mms: WSP PDU type %#x is not a push", pduType)
	}
	r.take(r.uintvar()) // content type and headers
	if r.err != nil {
		return nil, r.err
	}
	return parseHeaders(r.b)
}

// retrieveOK is the X-Mms-Retrieve-Status of a message that is there.
const retrieveOK = 0x80

// ErrNotRetrieved means the centre answered without the message.
var ErrNotRetrieved = errors.New("mms: the centre did not give the message")

// ParseMessage decodes a retrieved message.
func ParseMessage(data []byte) (*Message, error) {
	h, err := parseHeaders(data)
	if err != nil {
		return nil, err
	}
	if h.messageType != typeRetrieveConf {
		return nil, fmt.Errorf("mms: message type %d is not a retrieved message", h.messageType)
	}
	if h.retrieve != 0 && h.retrieve != retrieveOK {
		return nil, fmt.Errorf("%w: status %#x", ErrNotRetrieved, h.retrieve)
	}
	m := &Message{ID: h.messageID, From: h.from, Subject: h.subject}
	if !strings.Contains(h.contentType, "multipart") {
		m.Parts = []Part{{ContentType: h.contentType, Data: h.body}}
		return m, nil
	}
	// A multipart body: a count, then for each part the length of its
	// headers, the length of its data, the headers and the data (WSP
	// section 8.5).
	r := &reader{b: h.body}
	for n := r.uintvar(); n > 0 && r.err == nil; n-- {
		headersLen, dataLen := r.uintvar(), r.uintvar()
		ph := &reader{b: r.take(headersLen)}
		media, charset, name := ph.contentType()
		if ph.err != nil {
			return nil, ph.err
		}
		// Content-Location names the part if its type did not.
		for len(ph.b) > 0 && ph.err == nil && name == "" {
			switch f := ph.peek(); {
			case f == 0x8e:
				ph.take(1)
				name = ph.text()
			case f&0x80 != 0:
				ph.take(1)
				ph.skip()
			default:
				ph.text()
				ph.text()
			}
		}
		if charset != 0 && strings.HasPrefix(media, "text/") {
			cs, ok := charsetNames[charset]
			if !ok {
				cs = fmt.Sprintf("x-mibenum-%d", charset)
			}
			media += ";charset=" + cs
		}
		m.Parts = append(m.Parts, Part{ContentType: media, Name: words(name), Data: r.take(dataLen)})
	}
	if r.err != nil {
		return nil, r.err
	}
	return m, nil
}

// NotifyResp encodes the answer to a notification whose message was
// retrieved (M-NotifyResp.ind).
func NotifyResp(transactionID string) []byte {
	const statusRetrieved = 0x81
	b := []byte{0x80 | fieldMessageType, typeNotifyResp, 0x80 | fieldTransactionID}
	b = append(b, transactionID...)
	return append(b, 0, 0x80|fieldVersion, version, 0x80|fieldStatus, statusRetrieved)
}

// plain reports whether s can be written as a text string that is read
// back as it is: printable ASCII that starts with no quote and holds
// nothing that reads as an encoded word.
func plain(s string) bool {
	for _, c := range []byte(s) {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return s != "" && s[0] != '"' && words(s) == s
}

// appendUintvar writes a variable length unsigned integer.
func appendUintvar(b []byte, v int) []byte {
	var tmp [5]byte
	i := len(tmp) - 1
	tmp[i] = byte(v & 0x7f)
	for v >>= 7; v > 0; v >>= 7 {
		i--
		tmp[i] = byte(v&0x7f) | 0x80
	}
	return append(b, tmp[i:]...)
}

// appendLength writes the length that starts a value of general form.
func appendLength(b []byte, n int) []byte {
	if n <= 30 {
		return append(b, byte(n))
	}
	return appendUintvar(append(b, 31), n)
}

// appendText writes a text string.
func appendText(b []byte, s string) []byte {
	if s != "" && s[0] >= 0x7f {
		b = append(b, 0x7f)
	}
	return append(append(b, s...), 0)
}

// appendEncoded writes a string that names its character set, UTF-8, if it
// is not plain.
func appendEncoded(b []byte, s string) []byte {
	if plain(s) {
		return appendText(b, s)
	}
	v := appendText([]byte{0x80 | charsetUTF8}, s)
	return append(appendLength(b, len(v)), v...)
}

// token reports whether s is a media type that can be written as text.
func token(s string) bool {
	for _, c := range []byte(s) {
		if c <= 0x20 || c > 0x7e || c == ';' || c == '"' {
			return false
		}
	}
	kind, sub, ok := strings.Cut(s, "/")
	return ok && kind != "" && sub != ""
}

// appendContentType writes the content type of a part, with its name if it
// has one.
func appendContentType(b []byte, p Part) ([]byte, error) {
	media, params, more := strings.Cut(p.ContentType, ";")
	if !token(media) || media != strings.ToLower(media) || more && params == "" {
		return nil, fmt.Errorf("mms: bad media type %q", p.ContentType)
	}
	var v []byte
	wellKnown := false
	for code, name := range mediaTypes {
		if name == media {
			v, wellKnown = append(v, 0x80|byte(code)), true
		}
	}
	if !wellKnown {
		v = appendText(v, media)
	}
	if params != "" {
		charset := 0
		for code, name := range charsetNames {
			if params == "charset="+name {
				charset = code
			}
		}
		if charset == 0 || !strings.HasPrefix(media, "text/") {
			return nil, fmt.Errorf("mms: bad media type %q", p.ContentType)
		}
		if v = append(v, 0x81); charset < 0x80 {
			v = append(v, 0x80|byte(charset))
		} else {
			v = append(v, 2, byte(charset>>8), byte(charset))
		}
	}
	if p.Name != "" {
		v = appendText(append(v, 0x85), word(p.Name))
	}
	if len(v) == 1 || !wellKnown && params == "" && p.Name == "" {
		return append(b, v...), nil // constrained media
	}
	return append(appendLength(b, len(v)), v...), nil
}

// word writes a name as an encoded word of RFC 2047 if it is not plain.
func word(s string) string {
	if plain(s) {
		return s
	}
	return "=?utf-8?b?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

// SendReq encodes a message to send to a number (M-Send.req): its parts as
// they are, with no presentation. Text is UTF-8. report asks the centre
// for a report on its delivery.
func SendReq(transactionID, to, subject string, parts []Part, report bool) ([]byte, error) {
	if !plain(transactionID) || !plain(to) {
		return nil, fmt.Errorf("mms: bad transaction ID or address")
	}
	b := []byte{0x80 | fieldMessageType, typeSendReq, 0x80 | fieldTransactionID}
	b = appendText(b, transactionID)
	b = append(b, 0x80|fieldVersion, version)
	b = append(b, 0x80|fieldFrom, 1, 0x81) // the centre inserts the address
	b = appendText(append(b, 0x80|fieldTo), to+"/TYPE=PLMN")
	if subject != "" {
		b = appendEncoded(append(b, 0x80|fieldSubject), strings.ToValidUTF8(subject, "\ufffd"))
	}
	if report {
		const yes = 0x80
		b = append(b, 0x80|fieldDeliveryReport, yes)
	}
	const multipartMixed = 0x23
	b = append(b, 0x80|fieldContentType, 0x80|multipartMixed)
	b = appendUintvar(b, len(parts))
	for _, p := range parts {
		p.Name = strings.ToValidUTF8(p.Name, "\ufffd")
		h, err := appendContentType(nil, p)
		if err != nil {
			return nil, err
		}
		if p.Name != "" {
			h = appendText(append(h, 0x8e), word(p.Name)) // Content-Location
		}
		b = appendUintvar(appendUintvar(b, len(h)), len(p.Data))
		b = append(append(b, h...), p.Data...)
	}
	return b, nil
}

// The statuses with which a centre refuses a message (section 7.3.48).
var refusals = map[int]string{
	0x81: "unspecified error", 0x82: "service denied", 0x83: "message format corrupt", 0x84: "sending address unresolved",
	0x85: "message not found", 0x86: "network problem", 0x87: "content not accepted", 0x88: "unsupported message",
	0xc0: "transient failure", 0xc1: "sending address unresolved for now", 0xc2: "message not found for now", 0xc3: "network problem for now",
	0xe0: "permanent failure", 0xe1: "service denied", 0xe2: "message format corrupt", 0xe3: "sending address unresolved",
	0xe4: "message not found", 0xe5: "content not accepted",
}

// ParseSendConf decodes the centre's answer to a sent message
// (M-Send.conf) and returns the ID the centre gave the message, or the
// reason it refused it as an error.
func ParseSendConf(data []byte) (messageID string, err error) {
	h, err := parseHeaders(data)
	if err != nil {
		return "", err
	}
	if h.messageType != typeSendConf {
		return "", fmt.Errorf("mms: message type %d is not the answer to a sent message", h.messageType)
	}
	const ok = 0x80
	if h.status != ok {
		reason, known := refusals[h.status]
		if !known {
			reason = fmt.Sprintf("status %#x", h.status)
		}
		if h.statusText != "" {
			reason += ": " + h.statusText
		}
		return "", fmt.Errorf("mms: the centre refused the message: %s", reason)
	}
	return h.messageID, nil
}

// ContentType is the media type of every message on the wire.
const ContentType = "application/vnd.wap.mms-message"
