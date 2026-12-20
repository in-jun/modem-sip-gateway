package sip

import (
	"os"
	"strings"
	"testing"
)

// The messages of RFC 4475 (SIP torture test messages), as its appendix A
// archives them, are in testdata/rfc4475.
func torture(t *testing.T, name string) ([]byte, *Message, error) {
	t.Helper()
	data, err := os.ReadFile("testdata/rfc4475/" + name + ".dat")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	return data, m, err
}

// Section 3.1.1: messages that are unusual and valid.
func TestTortureValid(t *testing.T) {
	read := func(name string) *Message {
		t.Helper()
		_, m, err := torture(t, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return m
	}
	want := func(name, what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %s = %q, want %q", name, what, got, want)
		}
	}

	var to Addr
	m := read("wsinv")
	want("wsinv", "request URI", m.URI, "sip:vivekg@chair-dnrc.example.com;unknownparam")
	want("wsinv", "Call-ID", m.Get("Call-ID"), "wsinv.ndaksdj@192.0.2.1")
	if seq, method := m.CSeq(); seq != 9 || method != INVITE {
		t.Errorf("wsinv: CSeq = %d %s", seq, method)
	}
	if vias := m.Values("Via"); len(vias) != 3 {
		t.Errorf("wsinv: %d Via values", len(vias))
	} else if v, err := ParseVia(vias[1]); err != nil || v.Transport != "TCP" || v.Host != "spindle.example.com" || v.Param("branch") != "z9hG4bK9ikj8" {
		t.Errorf("wsinv: second Via = %+v, %v", v, err)
	}
	to, _ = ParseAddr(m.Get("To"))
	want("wsinv", "To tag", to.Param("tag"), "1918181833n")
	from, _ := ParseAddr(m.Get("From"))
	want("wsinv", "From URI", from.URI.String(), "sip:jdrosen@example.com")
	want("wsinv", "From tag", from.Param("tag"), "98asjd8")
	want("wsinv", "From display name", from.Display, `J Rosenberg \"`)
	want("wsinv", "Content-Type", m.Get("Content-Type"), "application/sdp")
	contact, _ := ParseAddr(m.Get("Contact"))
	want("wsinv", "Contact display name", contact.Display, `Quoted string ""`)
	want("wsinv", "Contact q", contact.Param("q"), "0.33")
	if routes := m.Values("Route"); len(routes) != 1 {
		t.Errorf("wsinv: %d Route values", len(routes))
	}
	if len(m.Body) != 150 {
		t.Errorf("wsinv: body of %d bytes", len(m.Body))
	}

	m = read("intmeth")
	want("intmeth", "method", m.Method, "!interesting-Method0123456789_*+`.%indeed'~")
	var err error
	to, err = ParseAddr(m.Get("To"))
	if err != nil {
		t.Fatalf("intmeth: %v", err)
	}
	want("intmeth", "To user", to.URI.User, "1_unusual.URI~(to-be!sure)&isn't+it$/crazy?,/;;*")
	want("intmeth", "To host", to.URI.Host, "example.com")

	m = read("esc01")
	var u URI
	u, err = ParseURI(m.URI)
	if err != nil {
		t.Fatalf("esc01: %v", err)
	}
	want("esc01", "user", u.User, "sips:user@example.com")
	want("esc01", "host", u.Host, "example.net")

	// An escaped method is another method, not REGISTER.
	m = read("esc02")
	want("esc02", "method", m.Method, "RE%47IST%45R")

	m = read("escnull")
	to, _ = ParseAddr(m.Get("To"))
	want("escnull", "To user", to.URI.User, "null-\x00-null")
	if contacts := m.Values("Contact"); len(contacts) != 2 {
		t.Errorf("escnull: %d Contact values", len(contacts))
	}

	m = read("lwsdisp")
	from, _ = ParseAddr(m.Get("From"))
	want("lwsdisp", "From display name", from.Display, "caller")
	want("lwsdisp", "From tag", from.Param("tag"), "323")

	m = read("longreq")
	if vias := m.Values("Via"); len(vias) != 34 {
		t.Errorf("longreq: %d Via values", len(vias))
	}
	from, _ = ParseAddr(m.Get("From"))
	if len(from.Param("tag")) < 100 {
		t.Errorf("longreq: From tag %q", from.Param("tag"))
	}

	// The datagram holds a second request after the body of the first:
	// Content-Length ends the message.
	data, m, _ := torture(t, "dblreq")
	if m == nil || m.Method != REGISTER || len(m.Body) != 0 || !strings.Contains(string(data), "INVITE sip:joe@example.com") {
		t.Errorf("dblreq: %+v", m)
	}

	m = read("semiuri")
	u, err = ParseURI(m.URI)
	if err != nil {
		t.Fatalf("semiuri: %v", err)
	}
	want("semiuri", "user", u.User, "user;par=u@example.net")
	want("semiuri", "host", u.Host, "example.com")

	m = read("transports")
	var transports []string
	for _, v := range m.Values("Via") {
		via, err := ParseVia(v)
		if err != nil {
			t.Fatalf("transports: %v", err)
		}
		transports = append(transports, via.Transport)
	}
	want("transports", "Via transports", strings.Join(transports, " "), "UDP SCTP TLS UNKNOWN TCP")

	m = read("mpart01")
	if len(m.Body) != 553 || !strings.HasPrefix(m.Get("Content-Type"), "multipart/mixed") {
		t.Errorf("mpart01: body of %d bytes, %q", len(m.Body), m.Get("Content-Type"))
	}

	m = read("unreason")
	if m.Status != 200 || !strings.HasPrefix(m.Reason, "= 2**3 * 5**2 ") {
		t.Errorf("unreason: %d %q", m.Status, m.Reason)
	}
	m = read("noreason")
	if m.Status != 100 || m.Reason != "" {
		t.Errorf("noreason: %d %q", m.Status, m.Reason)
	}
}

// Sections 3.1.2 and 3.3: messages that are not valid. The ones a receiver
// cannot make sense of are not parsed.
func TestTortureInvalid(t *testing.T) {
	for _, name := range []string{
		"badvers",    // SIP/7.0
		"bigcode",    // a status code that overflows
		"clerr",      // Content-Length larger than the body
		"ncl",        // a negative Content-Length
		"lwsruri",    // a space within the request URI
		"lwsstart",   // more than one space in the request line
		"trws",       // spaces after the request line
		"mismatch01", // the CSeq method is not the request's
		"mismatch02",
		"scalar02", // a CSeq number that overflows
		"scalarlg",
		"insuf",   // no From, Call-ID or CSeq
		"multi01", // two From, Call-ID and CSeq headers
		"mcl01",   // two Content-Length headers that differ
		"quotbal", // a quote in To that is never closed
		"baddn",   // archived without the empty line that ends the headers
	} {
		if _, m, err := torture(t, name); err == nil {
			t.Errorf("%s: parsed as %s %d", name, m.Method, m.Status)
		}
	}
}

// Messages that are not valid in a part this side does not act on, or that
// only what handles the request can refuse, are parsed.
func TestTortureTolerated(t *testing.T) {
	for _, name := range []string{
		"badinv01",  // empty parameters in Via and Contact
		"baddate",   // a Date that is not GMT
		"badaspec",  // an Authorization of an unknown scheme
		"regbadct",  // a Contact whose URI should be in brackets
		"badbranch", // an empty branch
		"bext01",    // requires extensions nobody knows: 420, in the UA
		"invut",     // a body of an unknown type
		"regaut01", "cparam01", "cparam02", "regescrt", "sdp01", "inv2543",
		"novelsc", "unksm2", "bcast", "zeromf",
	} {
		if _, _, err := torture(t, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The request URIs of these are refused when the request is handled.
	for _, name := range []string{"ltgtruri", "unkscm"} {
		_, m, err := torture(t, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if _, err := ParseURI(m.URI); err == nil {
			t.Errorf("%s: the request URI %q is taken", name, m.URI)
		}
	}
	// The headers a URI carries are not acted on.
	_, m, err := torture(t, "escruri")
	if err != nil {
		t.Fatal(err)
	}
	if u, err := ParseURI(m.URI); err != nil || strings.Contains(u.String(), "Route") {
		t.Errorf("escruri: %v, %v", u, err)
	}
}
