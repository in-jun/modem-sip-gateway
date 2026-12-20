package sdp

import (
	"reflect"
	"strings"
	"testing"
)

const offer = "v=0\r\n" +
	"o=- 1 2 IN IP4 192.0.2.1\r\n" +
	"s=-\r\n" +
	"c=IN IP4 192.0.2.1\r\n" +
	"t=0 0\r\n" +
	"m=audio 40000 RTP/SAVP 0 8 101\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:8 PCMA/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\n" +
	"a=fmtp:101 0-15\r\n" +
	"a=ptime:20\r\n" +
	"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm\r\n" +
	"a=sendrecv\r\n"

func TestMarshalParse(t *testing.T) {
	s := &Session{ID: 1, Version: 2, Origin: "192.0.2.1", Addr: "192.0.2.1", Media: []Media{{
		Type: "audio", Port: 40000, Proto: ProtoSAVP,
		Formats: []Format{
			{0, "PCMU", 8000, ""}, {8, "PCMA", 8000, ""}, {101, "telephone-event", 8000, "0-15"},
		},
		Crypto:    []Crypto{{1, "AES_CM_128_HMAC_SHA1_80", "inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm"}},
		Direction: "sendrecv", Ptime: 20,
	}}}
	if got := string(s.Marshal()); got != offer {
		t.Fatalf("Marshal:\n%s", got)
	}
	back, err := Parse([]byte(offer))
	if err != nil {
		t.Fatal(err)
	}
	back.User = ""
	if !reflect.DeepEqual(back.Media[0].Fmt, []string{"0", "8", "101"}) {
		t.Fatalf("formats as written: %q", back.Media[0].Fmt)
	}
	back.Media[0].Fmt = nil
	if !reflect.DeepEqual(back, s) {
		t.Fatalf("Parse:\n%+v\nwant\n%+v", back, s)
	}
}

// An answer in the style of other stacks: media-level connection, static
// payload type without rtpmap, bare LF, unknown lines and attributes.
func TestParseForeign(t *testing.T) {
	in := "v=0\n" +
		"o=svc 3847 1 IN IP4 198.51.100.7\n" +
		"s=call\n" +
		"b=AS:84\n" +
		"t=0 0\n" +
		"m=audio 16500/2 RTP/AVP 8 96\n" +
		"c=IN IP4 198.51.100.9/127\n" +
		"a=rtpmap:96 telephone-event/8000\n" +
		"a=rtcp:16501\n" +
		"a=crypto:2 AES_CM_128_HMAC_SHA1_80 inline:AAAA|2^31;inline:BBBB\n" +
		"a=recvonly\n" +
		"m=video 0 RTP/AVP 97\n"
	s, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	m := s.Audio()
	if m == nil || m.Port != 16500 || s.ConnAddr(m) != "198.51.100.9" || m.Direction != "recvonly" {
		t.Fatalf("audio = %+v", m)
	}
	if f := m.Find("pcma", 8000); f == nil || f.PayloadType != 8 {
		t.Fatalf("PCMA = %+v", f)
	}
	if f := m.Find("telephone-event", 8000); f == nil || f.PayloadType != 96 {
		t.Fatalf("telephone-event = %+v", f)
	}
	if len(m.Crypto) != 1 || m.Crypto[0].Tag != 2 || m.Crypto[0].KeyInfo != "inline:AAAA|2^31" {
		t.Fatalf("crypto = %+v", m.Crypto)
	}
	if len(s.Media) != 2 || s.Media[1].Port != 0 {
		t.Fatalf("media = %+v", s.Media)
	}
}

func TestParseErrors(t *testing.T) {
	for _, in := range []string{"", "o=- 1 1 IN IP4 1.2.3.4\r\n", "v=1\r\n", "v=0\r\nm=audio x RTP/AVP 0\r\n", "v=0\r\ngarbage\r\n"} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("Parse(%q) succeeded", in)
		}
	}
}

// A stream keeps its format list as written, which is what an answer that
// refuses it repeats, and takes the session's direction if it names none.
func TestStreamsAndDirections(t *testing.T) {
	s, err := Parse([]byte("v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=-\r\nc=IN IP4 192.0.2.1\r\nt=0 0\r\na=sendonly\r\n" +
		"m=image 4002 udptl t38\r\nm=audio 4000 RTP/AVP 0\r\nm=audio 4004 RTP/AVP 8\r\na=inactive\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Media) != 3 || s.Audio() != &s.Media[1] || s.Dir(&s.Media[1]) != "sendonly" || s.Dir(&s.Media[2]) != "inactive" {
		t.Fatalf("%+v", s)
	}
	refused := Session{Origin: "192.0.2.2", Media: []Media{{Type: s.Media[0].Type, Proto: s.Media[0].Proto, Fmt: s.Media[0].Fmt}}}
	if got := string(refused.Marshal()); !strings.Contains(got, "m=image 0 udptl t38\r\n") {
		t.Fatalf("%s", got)
	}
	if plain, _ := Parse([]byte("v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=-\r\nt=0 0\r\nm=audio 4000 RTP/AVP 0\r\n")); plain.Dir(&plain.Media[0]) != "sendrecv" {
		t.Fatal("no direction is not both ways")
	}
}
