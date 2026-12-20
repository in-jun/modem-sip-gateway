package sip

import (
	"bufio"
	"net"
	"reflect"
	"strings"
	"testing"
)

// A request in the style of the RFC 4475 section 3.1.1.1 torture message:
// folded headers, compact forms, mixed case, odd spacing, quoted commas and
// escaped quotes.
const tortuous = "INVITE sip:vivekg@chair-dnrc.example.com;unknownparam SIP/2.0\r\n" +
	"TO :\r\n" +
	" sip:vivekg@chair-dnrc.example.com ;   tag    = 1918181833n\r\n" +
	"from   : \"J Rosenberg \\\\\\\"\"       <sip:jdrosen@example.com>\r\n" +
	"  ;\r\n" +
	"  tag = 98asjd8\r\n" +
	"MaX-fOrWaRdS: 0068\r\n" +
	"i: wsinv.ndaksdj@192.0.2.1\r\n" +
	"Content-Length   : 4\r\n" +
	"cseq: 0009\r\n" +
	"  INVITE\r\n" +
	"Via  : SIP  /   2.0\r\n" +
	" /UDP\r\n" +
	"    192.0.2.2;branch=390skdjuw\r\n" +
	"s :\r\n" +
	"NewFangledHeader:   newfangled value\r\n" +
	" continued newfangled value\r\n" +
	"v:  SIP  / 2.0  / TCP     spindle.example.com   ;\r\n" +
	"  branch  =   z9hG4bK9ikj8  ,\r\n" +
	" SIP  /    2.0   / UDP  192.168.255.111   ; branch=\r\n" +
	" z9hG4bK30239\r\n" +
	"m:\"Quoted string \\\"\\\"\" <sip:jdrosen@example.com> ; newparam =\r\n" +
	"      newvalue ;\r\n" +
	"  secondparam ; q = 0.33\r\n" +
	"\r\n" +
	"body"

func TestParseTortuous(t *testing.T) {
	for name, parse := range map[string]func() (*Message, error){
		"datagram": func() (*Message, error) { return Parse([]byte(tortuous)) },
		"stream": func() (*Message, error) {
			return Read(bufio.NewReader(strings.NewReader("\r\n\r\n"+tortuous+"next")), nil)
		},
	} {
		m, err := parse()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if m.Method != INVITE || m.URI != "sip:vivekg@chair-dnrc.example.com;unknownparam" || string(m.Body) != "body" {
			t.Fatalf("%s: %+v", name, m)
		}
		if seq, method := m.CSeq(); seq != 9 || method != INVITE {
			t.Errorf("%s: CSeq = %d %q", name, seq, method)
		}
		if got := m.Get("call-id"); got != "wsinv.ndaksdj@192.0.2.1" {
			t.Errorf("%s: Call-ID = %q", name, got)
		}
		to, err := ParseAddr(m.Get("To"))
		if err != nil || to.URI.User != "vivekg" || to.Param("tag") != "1918181833n" {
			t.Errorf("%s: To = %+v, %v", name, to, err)
		}
		from, err := ParseAddr(m.Get("f"))
		if err != nil || from.URI.Host != "example.com" || from.Param("tag") != "98asjd8" {
			t.Errorf("%s: From = %+v, %v", name, from, err)
		}
		vias := m.Values("Via")
		if len(vias) != 3 {
			t.Fatalf("%s: %d Via values: %q", name, len(vias), vias)
		}
		want := []Via{
			{"UDP", "192.0.2.2", 0, ";branch=390skdjuw"},
			{"TCP", "spindle.example.com", 0, "; branch  =   z9hG4bK9ikj8"},
			{"UDP", "192.168.255.111", 0, "; branch= z9hG4bK30239"},
		}
		for i, s := range vias {
			v, err := ParseVia(s)
			if err != nil || v.Transport != want[i].Transport || v.Host != want[i].Host || v.Param("branch") != want[i].Param("branch") {
				t.Errorf("%s: Via[%d] = %+v, %v", name, i, v, err)
			}
		}
		contact, err := ParseAddr(m.Get("Contact"))
		if err != nil || contact.URI.User != "jdrosen" || contact.Param("q") != "0.33" || contact.Param("newparam") != "newvalue" {
			t.Errorf("%s: Contact = %+v, %v", name, contact, err)
		}
	}
}

func TestViaRejects(t *testing.T) {
	for _, s := range []string{"SIP/2.0/UDP", "SIP/2.0/UDP a@h", "SIP/2.0/UDP h?x=1", "SIP/2.0/UDP h>", "SIP/2.0/UDP h:0", "SIP/3.0/UDP h", "UDP h"} {
		if v, err := ParseVia(s); err == nil {
			t.Errorf("ParseVia(%q) = %+v", s, v)
		}
	}
}

func TestParseRejects(t *testing.T) {
	base := "Via: SIP/2.0/UDP h;branch=z9hG4bKx\r\nFrom: <sip:a@h>;tag=1\r\nTo: <sip:b@h>\r\nCall-ID: c\r\n"
	for name, in := range map[string]string{
		"no version":        "OPTIONS sip:h\r\n" + base + "CSeq: 1 OPTIONS\r\n\r\n",
		"wrong version":     "OPTIONS sip:h SIP/7.0\r\n" + base + "CSeq: 1 OPTIONS\r\n\r\n",
		"extra space":       "OPTIONS  sip:h SIP/2.0\r\n" + base + "CSeq: 1 OPTIONS\r\n\r\n",
		"cseq mismatch":     "OPTIONS sip:h SIP/2.0\r\n" + base + "CSeq: 1 INVITE\r\n\r\n",
		"missing call-id":   "OPTIONS sip:h SIP/2.0\r\nVia: SIP/2.0/UDP h\r\nFrom: <sip:a@h>\r\nTo: <sip:b@h>\r\nCSeq: 1 OPTIONS\r\n\r\n",
		"bad status":        "SIP/2.0 99 Low\r\n" + base + "CSeq: 1 OPTIONS\r\n\r\n",
		"length too large":  "OPTIONS sip:h SIP/2.0\r\n" + base + "CSeq: 1 OPTIONS\r\nContent-Length: 10\r\n\r\nabc",
		"negative length":   "OPTIONS sip:h SIP/2.0\r\n" + base + "CSeq: 1 OPTIONS\r\nContent-Length: -1\r\n\r\n",
		"header no colon":   "OPTIONS sip:h SIP/2.0\r\n" + base + "CSeq: 1 OPTIONS\r\nBroken\r\n\r\n",
		"no end of headers": "OPTIONS sip:h SIP/2.0\r\n" + base + "CSeq: 1 OPTIONS\r\n",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Read(bufio.NewReader(strings.NewReader("OPTIONS sip:h SIP/2.0\r\n"+base+"CSeq: 1 OPTIONS\r\n\r\n")), nil); err == nil {
		t.Error("stream message without Content-Length accepted")
	}
}

func TestReadKeepalive(t *testing.T) {
	msg := "SIP/2.0 200 OK\r\nVia: SIP/2.0/TLS h;branch=z9hG4bKx\r\nFrom: <sip:a@h>;tag=1\r\nTo: <sip:b@h>;tag=2\r\nCall-ID: c\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n"
	r := bufio.NewReader(strings.NewReader("\r\n\r\n\r\n" + msg + msg))
	blanks := 0
	for i := 0; i < 2; i++ {
		m, err := Read(r, func() { blanks++ })
		if err != nil || m.Status != 200 || m.Reason != "OK" {
			t.Fatalf("message %d: %+v, %v", i, m, err)
		}
	}
	if blanks != 3 {
		t.Fatalf("blanks = %d", blanks)
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	m := &Message{Method: MESSAGE, URI: "sip:b@h", Body: []byte("hi")}
	m.Add("Via", "SIP/2.0/TCP h;branch=z9hG4bKx")
	m.Add("From", "<sip:a@h>;tag=1")
	m.Add("To", "<sip:b@h>")
	m.Add("Call-ID", "c")
	m.Add("CSeq", "7 MESSAGE")
	m.Add("Content-Length", "999") // must be replaced by the real length
	back, err := Parse(m.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if back.Get("Content-Length") != "2" || string(back.Body) != "hi" || back.Method != MESSAGE {
		t.Fatalf("%+v", back)
	}
	resp := back.Response(200, "OK", "tt")
	if resp.Get("To") != "<sip:b@h>;tag=tt" || resp.Get("Via") != m.Get("Via") || resp.Get("CSeq") != "7 MESSAGE" {
		t.Fatalf("response = %+v", resp)
	}
	if again := resp.Response(200, "OK", "zz"); again.Get("To") != "<sip:b@h>;tag=tt" {
		t.Fatalf("tag replaced: %q", again.Get("To"))
	}
}

func TestDisplayName(t *testing.T) {
	for in, want := range map[string]string{
		`"Alice A" <sip:a@h>`: "Alice A", `Alice <sip:a@h>`: "Alice", `"a \"b\" \\ c" <sip:a@h>`: `a "b" \ c`, `"<x>" <sip:a@h>;tag=1`: "<x>", `<sip:a@h>`: "",
	} {
		a, err := ParseAddr(in)
		if err != nil || a.Display != want {
			t.Errorf("ParseAddr(%q) = %q, %v", in, a.Display, err)
		}
		if again, err := ParseAddr(a.String()); err != nil || again != a {
			t.Errorf("%q written as %q, read as %+v, %v", in, a.String(), again, err)
		}
	}
}

func TestParseURI(t *testing.T) {
	cases := map[string]URI{
		"sip:alice@example.com":                   {"sip", "alice", "example.com", 0, ""},
		"SIPS:+821012345678@gw.example.com:5061":  {"sips", "+821012345678", "gw.example.com", 5061, ""},
		"sip:alice:secret@h;transport=tls;lr?a=b": {"sip", "alice", "h", 0, ";transport=tls;lr"},
		"sip:[2001:db8::1]:5070;transport=tcp":    {"sip", "", "[2001:db8::1]", 5070, ";transport=tcp"},
		"sip:[2001:db8::1]":                       {"sip", "", "[2001:db8::1]", 0, ""},
		"sip:user@host@example.com":               {"sip", "user@host", "example.com", 0, ""},
		"sip:192.0.2.4:5060":                      {"sip", "", "192.0.2.4", 5060, ""},
	}
	for in, want := range cases {
		got, err := ParseURI(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParseURI(%q) = %+v, %v", in, got, err)
		}
	}
	u, _ := ParseURI("sip:a@h;transport=TLS;lr")
	if v, ok := u.Param("transport"); !ok || v != "TLS" {
		t.Errorf("transport = %q, %v", v, ok)
	}
	if _, ok := u.Param("lr"); !ok {
		t.Error("lr not found")
	}
	if u.String() != "sip:a@h;transport=TLS;lr" {
		t.Errorf("String = %q", u.String())
	}
	// A user is escaped where it has to be (RFC 3261 section 25.1).
	for in, want := range map[string]string{"sip:*21*0101%23@h": "*21*0101#", "sip:%2a31%23010@h": "*31#010", "sip:a%20b@h": "a b", "sip:+8210@h": "+8210"} {
		u, err := ParseURI(in)
		if err != nil || u.User != want {
			t.Errorf("ParseURI(%q) = %q, %v", in, u.User, err)
		}
		again, err := ParseURI(u.String())
		if err != nil || again.User != want || strings.ContainsAny(strings.TrimPrefix(u.String(), "sip:"), "# ") {
			t.Errorf("%q written as %q", want, u.String())
		}
	}
	for _, bad := range []string{"tel:+1234", "sip:", "sip:a@h:0", "sip:a@h:x", "sip:[::1", "alice@example.com", "sip:a%2@h", "sip:a%zz@h", "sip:>", "sip:a@h>", "sip:a@h b", "sip:a@[x]", "sip:a@[::1%eth0]", "sip:a@[1.2.3.4]"} {
		if _, err := ParseURI(bad); err == nil {
			t.Errorf("ParseURI(%q) accepted", bad)
		}
	}
}

func TestParseAddr(t *testing.T) {
	a, err := ParseAddr(`"Bob, the <builder>" <sip:bob@h;lr>;tag=abc;x`)
	if err != nil || a.Display != "Bob, the <builder>" || a.URI.User != "bob" || a.URI.Params != ";lr" || a.Param("tag") != "abc" {
		t.Fatalf("%+v, %v", a, err)
	}
	// Without angle brackets the parameters belong to the header.
	a, err = ParseAddr("sip:bob@h;tag=abc")
	if err != nil || a.URI.Params != "" || a.Param("tag") != "abc" {
		t.Fatalf("%+v, %v", a, err)
	}
	if got := splitList(`"a,b" <sip:x@h?y=1,2>, <sip:z@h>;q="1,2" ,sip:w@h`); len(got) != 3 {
		t.Fatalf("splitList = %q", got)
	}
}

// The topmost Via of a request is marked with where the request came from.
func TestReceived(t *testing.T) {
	from := net.ParseIP("192.0.2.7")
	for via, want := range map[string]struct {
		via   string
		rport bool
	}{
		"SIP/2.0/UDP 192.0.2.7:5060;branch=z9hG4bK1":                    {"SIP/2.0/UDP 192.0.2.7:5060;branch=z9hG4bK1", false},
		"SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK1":                     {"SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK1;received=192.0.2.7", false},
		"SIP/2.0/UDP host.example;branch=z9hG4bK1;received=1.2.3.4":     {"SIP/2.0/UDP host.example;branch=z9hG4bK1;received=192.0.2.7", false},
		"SIP/2.0/UDP 192.0.2.7:5060;rport;branch=z9hG4bK1":              {"SIP/2.0/UDP 192.0.2.7:5060;rport=4321;branch=z9hG4bK1;received=192.0.2.7", true},
		"SIP/2.0/TCP 10.0.0.1 ; branch=z9hG4bK1 ; rport, SIP/2.0/UDP b": {"SIP/2.0/TCP 10.0.0.1;branch=z9hG4bK1;rport=4321;received=192.0.2.7, SIP/2.0/UDP b", true},
	} {
		m := &Message{Method: OPTIONS, URI: "sip:a@b"}
		m.Add("Via", via)
		m.Add("Via", "SIP/2.0/UDP below;rport")
		if rport := m.Received(from, 4321); rport != want.rport || m.Headers[0].Value != want.via || m.Headers[1].Value != "SIP/2.0/UDP below;rport" {
			t.Errorf("%s:\n got %s, %v", via, m.Headers[0].Value, rport)
		}
	}
}
