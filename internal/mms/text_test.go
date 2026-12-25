package mms

import "testing"

// UTF-16 text says its byte order with its first octets (RFC 2781 section
// 3.2).
func TestLittleEndianText(t *testing.T) {
	p := Part{ContentType: "text/plain;charset=utf-16", Data: []byte{0xff, 0xfe, 0x48, 0xc5}}
	if text, ok := p.Text(); ok && text != "안" {
		t.Fatalf("text = %q", text)
	}
}

// The assigned numbers of WSP table 40.
func TestMediaTypes(t *testing.T) {
	for code, want := range map[byte]string{0x06: "text/x-vcalendar", 0x07: "text/x-vcard", 0x0c: "multipart/mixed", 0x0d: "multipart/form-data"} {
		m, err := ParseMessage([]byte{0x8c, 0x84, 0x84, 0xa3, 0x01, 0x01, 0x01, 0x80 | code, 'x'})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Parts[0].ContentType; got != want {
			t.Errorf("%#x is %q, want %q", code, got, want)
		}
	}
}
