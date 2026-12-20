package mms

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// push is a WAP push carrying a notification: a WSP push header and the
// message, as a centre sends it.
var push = join(
	[]byte{0x01, 0x06, 0x03, 0xbe, 0xaf, 0x84}, // transaction, push, headers: content type and application ID
	[]byte{0x8c, 0x82},                         // X-Mms-Message-Type: m-notification-ind
	[]byte{0x98}, "T123abc\x00",                // X-Mms-Transaction-ID
	[]byte{0x8d, 0x92},                                      // X-Mms-MMS-Version: 1.2
	[]byte{0x89, 0x19, 0x80}, "+821012345678/TYPE=PLMN\x00", // From: address present
	[]byte{0x96, 0x08, 0xea}, "\xec\x95\x88\xeb\x85\x95\x00", // Subject: UTF-8 "안녕"
	[]byte{0x8a, 0x80},                               // X-Mms-Message-Class: personal
	[]byte{0x8e, 0x03, 0x0d, 0xc8, 0x10},             // X-Mms-Message-Size: 903184
	[]byte{0x88, 0x05, 0x81, 0x03, 0x02, 0xa3, 0x00}, // X-Mms-Expiry: relative
	[]byte{0x83}, "http://mmsc.example:9083/m/abc\x00", // X-Mms-Content-Location
)

func join(parts ...any) []byte {
	var b []byte
	for _, p := range parts {
		switch v := p.(type) {
		case []byte:
			b = append(b, v...)
		case string:
			b = append(b, v...)
		}
	}
	return b
}

func TestParsePush(t *testing.T) {
	n, _, err := ParsePush(push)
	if err != nil {
		t.Fatal(err)
	}
	want := &Notification{TransactionID: "T123abc", From: "+821012345678", Subject: "안녕", Size: 903184, Location: "http://mmsc.example:9083/m/abc"}
	if !reflect.DeepEqual(n, want) {
		t.Fatalf("%+v", n)
	}
	for i := range push {
		if n, _, err := ParsePush(push[:i]); err == nil {
			t.Fatalf("truncated at %d accepted: %+v", i, n)
		}
	}
	notPush := append([]byte{0x01, 0x04}, push[2:]...)
	if _, _, err := ParsePush(notPush); err == nil {
		t.Fatal("a PDU that is not a push was accepted")
	}
}

// A report tells what became of a sent message: retrieved, never to be, or
// not known yet.
func TestParseReport(t *testing.T) {
	report := func(status byte) []byte {
		return join([]byte{0x01, 0x06, 0x03, 0xbe, 0xaf, 0x84}, // the push: its content type and headers
			[]byte{0x8c, 0x86, 0x8d, 0x92, 0x8b}, "M-7@mmsc.example\x00", []byte{0x97}, "01012345678/TYPE=PLMN\x00",
			[]byte{0x85, 0x04, 0x69, 0x46, 0x2b, 0x80, 0x95, status})
	}
	for status, want := range map[byte]Report{
		0x81: {Delivered: true}, 0x80: {Failure: "expired"}, 0x82: {Failure: "rejected"}, 0x87: {Failure: "unreachable"},
		0x84: {Failure: "unrecognised"}, 0x83: {}, 0x85: {}, 0x86: {},
	} {
		n, got, err := ParsePush(report(status))
		if err != nil || n != nil {
			t.Fatalf("%#x: %+v, %v", status, n, err)
		}
		want.MessageID, want.To, want.Time = "M-7@mmsc.example", "01012345678", time.Unix(0x69462b80, 0)
		if *got != want {
			t.Errorf("%#x: %+v", status, *got)
		}
	}
	noID := join([]byte{0x01, 0x06, 0x03, 0xbe, 0xaf, 0x84, 0x8c, 0x86, 0x8d, 0x92, 0x95, 0x81})
	if _, _, err := ParsePush(noID); err == nil {
		t.Fatal("a report on no message was accepted")
	}
}

// message returns a retrieved message with a presentation, a text and an
// image.
func message() []byte {
	head := join(
		[]byte{0x8c, 0x84},
		[]byte{0x98}, "T9\x00",
		[]byte{0x8d, 0x92},
		[]byte{0x8b}, "msg-1@mmsc\x00",
		[]byte{0x85, 0x04, 0x67, 0x62, 0x5a, 0x00},
		[]byte{0x89, 0x17, 0x80}, "01012345678/TYPE=PLMN\x00",
		[]byte{0x96}, "Hello\x00",
		"X-Custom\x00value\x00", // an application header
		// Content-Type: multipart.related; start=<smil>; type=application/smil
		[]byte{0x84, 0x1b, 0xb3, 0x8a}, "<smil>\x00", []byte{0x89}, "application/smil\x00",
	)
	smil := "<smil/>"
	text := "안녕하세요"
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x00, 0x0a, 0x0d}
	part := func(headers []byte, data []byte) []byte {
		return join([]byte{byte(len(headers)), byte(len(data))}, headers, data)
	}
	return join(head, []byte{0x03},
		part(join("application/smil\x00", []byte{0xc0}, "\"<smil>\x00"), []byte(smil)),
		part(join([]byte{0x03, 0x83, 0x81, 0xea}, []byte{0x8e}, "text_0.txt\x00"), []byte(text)), // text/plain; charset=utf-8, Content-Location
		part(join([]byte{0x1b, 0x9e, 0x85}, "=?UTF-8?B?7IKsLmpwZw==?=\x00"), jpeg),               // image/jpeg; name="사.jpg" as an encoded word
	)
}

func TestParseMessage(t *testing.T) {
	m, err := ParseMessage(message())
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "msg-1@mmsc" || m.From != "01012345678" || m.Subject != "Hello" || len(m.Parts) != 3 {
		t.Fatalf("%+v", m)
	}
	if p := m.Parts[0]; p.ContentType != "application/smil" || string(p.Data) != "<smil/>" {
		t.Fatalf("%+v", p)
	}
	p := m.Parts[1]
	if text, ok := p.Text(); !ok || text != "안녕하세요" || p.ContentType != "text/plain;charset=utf-8" || p.Name != "text_0.txt" {
		t.Fatalf("%+v", p)
	}
	p = m.Parts[2]
	if _, ok := p.Text(); ok || p.ContentType != "image/jpeg" || p.Name != "사.jpg" || !bytes.HasPrefix(p.Data, []byte{0xff, 0xd8}) || len(p.Data) != 8 {
		t.Fatalf("%+v", p)
	}
	data := message()
	for i := range data {
		if m, err := ParseMessage(data[:i]); err == nil && len(m.Parts) == 3 {
			t.Fatalf("truncated at %d gave a whole message", i)
		}
	}
	if _, err := ParseMessage(push[6:]); err == nil {
		t.Fatal("a notification was accepted as a message")
	}
}

func TestTextCharsets(t *testing.T) {
	if s, ok := (Part{ContentType: "text/plain;charset=utf-16", Data: []byte{0xfe, 0xff, 0xc5, 0x48}}).Text(); !ok || s != "안" {
		t.Fatalf("%q %v", s, ok)
	}
	// Text in a character set that cannot be converted stays a part.
	if _, ok := (Part{ContentType: "text/plain;charset=euc-kr", Data: []byte{0xbe, 0xc8}}).Text(); ok {
		t.Fatal("EUC-KR was taken as text")
	}
}

func TestNotifyResp(t *testing.T) {
	want := join([]byte{0x8c, 0x83, 0x98}, "T123abc\x00", []byte{0x8d, 0x92, 0x95, 0x81})
	if got := NotifyResp("T123abc"); !bytes.Equal(got, want) {
		t.Fatalf("% x", got)
	}
}

func FuzzParse(f *testing.F) {
	f.Add(push)
	f.Add(message())
	f.Add(push[6:])
	f.Add(NotifyResp("T123abc"))
	f.Fuzz(func(t *testing.T, b []byte) {
		ParsePush(b)
		m, err := ParseMessage(b)
		if err != nil {
			return
		}
		// What is accepted is text a receiver can be given.
		for _, s := range []string{m.ID, m.From, m.Subject} {
			if !utf8.ValidString(s) {
				t.Fatalf("%q is not UTF-8", s)
			}
		}
		for _, p := range m.Parts {
			if s, ok := p.Text(); ok && !utf8.ValidString(s) {
				t.Fatalf("text %q is not UTF-8", s)
			}
			if !utf8.ValidString(p.Name) || !utf8.ValidString(p.ContentType) {
				t.Fatalf("part %q of type %q is not UTF-8", p.Name, p.ContentType)
			}
		}
	})
}

// received turns a message to send into the one its receiver retrieves,
// which differs in its type only as far as reading goes.
func received(t *testing.T, sent []byte) (*headers, *Message) {
	t.Helper()
	b := append([]byte(nil), sent...)
	if b[0] != 0x8c || b[1] != typeSendReq {
		t.Fatalf("not a message to send: % x", b[:2])
	}
	b[1] = typeRetrieveConf
	h, err := parseHeaders(b)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseMessage(b)
	if err != nil {
		t.Fatalf("%v\n% x", err, sent)
	}
	return h, m
}

func TestSendReq(t *testing.T) {
	parts := []Part{
		{ContentType: "text/plain;charset=utf-8", Data: []byte("안녕하세요")},
		{ContentType: "image/jpeg", Name: "사진 1.jpg", Data: bytes.Repeat([]byte{0xff, 0xd8, 0x00}, 5000)},
		{ContentType: "application/pdf", Name: "a.pdf", Data: []byte("%PDF")},
		{ContentType: "audio/amr", Data: []byte{1, 2, 3}},
	}
	b, err := SendReq("T1", "+821012345678", "제목", parts, true)
	if err != nil {
		t.Fatal(err)
	}
	// The headers come in the order of section 6.1.1, the content type last.
	want := join([]byte{0x8c, 0x80, 0x98}, "T1\x00", []byte{0x8d, 0x92, 0x89, 0x01, 0x81, 0x97}, "+821012345678/TYPE=PLMN\x00",
		[]byte{0x96, 0x09, 0xea, 0x7f}, "\xec\xa0\x9c\xeb\xaa\xa9\x00", []byte{0x86, 0x80, 0x84, 0xa3, 0x04})
	if !bytes.HasPrefix(b, want) {
		t.Fatalf("% x\nwant % x", b[:len(want)], want)
	}
	// The report is asked for only when it is wanted.
	if quiet, _ := SendReq("T1", "+821012345678", "제목", parts, false); !bytes.Equal(quiet, append(append([]byte(nil), b[:len(want)-5]...), b[len(want)-3:]...)) {
		t.Fatalf("% x", quiet[:len(want)])
	}
	h, m := received(t, b)
	if !reflect.DeepEqual(h.to, []string{"+821012345678"}) || h.transactionID != "T1" || m.Subject != "제목" || !reflect.DeepEqual(m.Parts, parts) {
		t.Fatalf("to %q, subject %q, parts %+v", h.to, m.Subject, m.Parts)
	}
	if text, ok := m.Parts[0].Text(); !ok || text != "안녕하세요" {
		t.Fatalf("text %q", text)
	}
	for _, bad := range []Part{{ContentType: "image"}, {ContentType: "Image/JPEG"}, {ContentType: "image/jpeg;q=1"}, {ContentType: "text/plain;charset=x"}, {ContentType: "a/b c"}, {ContentType: "/"}, {ContentType: "a/"}, {ContentType: "image/png;"}} {
		if _, err := SendReq("T1", "010", "", []Part{bad}, false); err == nil {
			t.Errorf("%q was accepted", bad.ContentType)
		}
	}
	if _, err := SendReq("T1", "0\x0010", "", nil, false); err == nil {
		t.Error("an address with a zero was accepted")
	}
}

func TestParseSendConf(t *testing.T) {
	ok := join([]byte{0x8c, 0x81, 0x98}, "T1\x00", []byte{0x8d, 0x92, 0x92, 0x80, 0x8b}, "id-1@mmsc\x00")
	if id, err := ParseSendConf(ok); err != nil || id != "id-1@mmsc" {
		t.Fatalf("%q, %v", id, err)
	}
	refused := join([]byte{0x8c, 0x81, 0x98}, "T1\x00", []byte{0x8d, 0x92, 0x92, 0x87, 0x93}, "too large\x00")
	if _, err := ParseSendConf(refused); err == nil || err.Error() != "mms: the centre refused the message: content not accepted: too large" {
		t.Fatalf("%v", err)
	}
	unknown := join([]byte{0x8c, 0x81, 0x92, 0xfe})
	if _, err := ParseSendConf(unknown); err == nil || err.Error() != "mms: the centre refused the message: status 0xfe" {
		t.Fatalf("%v", err)
	}
	// No status is no acceptance, and another message is no answer.
	for _, b := range [][]byte{{0x8c, 0x81}, push[6:], message(), nil, {0x8c}} {
		if _, err := ParseSendConf(b); err == nil {
			t.Errorf("% x was accepted", b)
		}
	}
}

// FuzzSendReq checks that a message to send reads back as what was given.
func FuzzSendReq(f *testing.F) {
	f.Add("+821012345678", "제목", "사진 1.jpg", "image/jpeg", []byte{0xff, 0xd8})
	f.Add("01012345678", "", "", "text/plain;charset=utf-8", []byte("hello"))
	f.Add("010", "=?utf-8?q?a?=", "\"a\".png", "application/x-thing", []byte(nil))
	f.Add("010", "\x7fa", "\x00", "text/x-vcard;charset=utf-16", []byte{0xfe, 0xff})
	f.Fuzz(func(t *testing.T, to, subject, name, contentType string, data []byte) {
		parts := []Part{{ContentType: "text/plain;charset=utf-8", Data: data}, {ContentType: contentType, Name: name, Data: data}}
		b, err := SendReq("T1", to, subject, parts, false)
		if err != nil {
			return
		}
		h, m := received(t, b)
		if !reflect.DeepEqual(h.to, []string{to}) && !strings.Contains(to, "/TYPE=") {
			t.Fatalf("to %q read as %q", to, h.to)
		}
		if want := strings.ToValidUTF8(subject, "\ufffd"); m.Subject != want {
			t.Fatalf("subject %q read as %q", want, m.Subject)
		}
		parts[1].Name = strings.ToValidUTF8(name, "\ufffd")
		if len(m.Parts) != 2 || m.Parts[0].ContentType != parts[0].ContentType || !bytes.Equal(m.Parts[0].Data, data) ||
			m.Parts[1].ContentType != contentType || m.Parts[1].Name != parts[1].Name || !bytes.Equal(m.Parts[1].Data, data) {
			t.Fatalf("parts %+v read as %+v", parts, m.Parts)
		}
	})
}

// FuzzParseSendConf checks that no answer of a centre makes its reader
// panic.
func FuzzParseSendConf(f *testing.F) {
	f.Add(join([]byte{0x8c, 0x81, 0x98}, "T1\x00", []byte{0x8d, 0x92, 0x92, 0x80, 0x8b}, "id-1@mmsc\x00"))
	f.Add(join([]byte{0x8c, 0x81, 0x92, 0x87, 0x93, 0x05, 0xea}, "abc\x00"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if id, err := ParseSendConf(b); err == nil && !utf8.ValidString(id) {
			t.Fatalf("ID %q", id)
		}
	})
}
