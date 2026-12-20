package sip

import (
	"bufio"
	"bytes"
	"testing"
)

const fuzzInvite = "INVITE sip:bob@example.com SIP/2.0\r\nVia: SIP/2.0/UDP pc33.example.com;branch=z9hG4bK776asdhds\r\nMax-Forwards: 70\r\n" +
	"To: Bob <sip:bob@example.com>\r\nFrom: Alice <sip:alice@example.com>;tag=1928301774\r\nCall-ID: a84b4c76e66710\r\nCSeq: 314159 INVITE\r\n" +
	"Contact: <sip:alice@pc33.example.com>\r\nContent-Type: application/sdp\r\nContent-Length: 4\r\n\r\nv=0\n"

// FuzzMessage checks that no input makes the parsers panic, and that what
// they accept survives being written and read again.
func FuzzMessage(f *testing.F) {
	f.Add([]byte(fuzzInvite))
	f.Add([]byte("SIP/2.0 401 Unauthorized\r\nVia: SIP/2.0/TLS a;branch=z\r\nTo: <sip:a@b>;tag=1\r\nFrom: <sip:c@d>;tag=2\r\nCall-ID: x\r\nCSeq: 1 REGISTER\r\n" +
		"WWW-Authenticate: Digest realm=\"r\", nonce=\"n\", qop=\"auth\", algorithm=SHA-256\r\nl: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if m, err := Parse(data); err == nil {
			// Writing adds the Content-Length a datagram may lack; from
			// then on the message must not change.
			second, err := Parse(m.Marshal())
			if err != nil {
				t.Fatalf("accepted message does not parse again: %v\n%q", err, m.Marshal())
			}
			third, err := Parse(second.Marshal())
			if err != nil || !bytes.Equal(second.Marshal(), third.Marshal()) || !bytes.Equal(second.Body, m.Body) {
				t.Fatalf("message changed: %v\n%q\n%q", err, m.Marshal(), second.Marshal())
			}
			m.CSeq()
			ParseVia(m.Get("Via"))
			ParseAddr(m.Get("From"))
			ParseAddr(m.Get("Contact"))
			ParseURI(m.URI)
			if ch, err := PickChallenge(m.Fields("WWW-Authenticate")); err == nil {
				ch.Authorize("u", "p", "INVITE", "sip:a@b", 1, "c")
			}
			NewAuthenticator("r", "u", "p").Verify(m.Fields("Authorization"), m.Method, m.URI)
		}
		Read(bufio.NewReader(bytes.NewReader(data)), func() {})
	})
}

// FuzzValues checks the parsers of single values with what no message
// brought them: none panics, and an address that is accepted is written as
// one that reads the same.
func FuzzValues(f *testing.F) {
	for _, s := range []string{
		"sip:alice@example.com", "sips:+821012345678@example.com:5061;transport=tls", "sip:*21*0101%23@[2001:db8::1]:5060;lr",
		"\"Alice A\" <sip:alice@example.com;user=phone>;tag=1928301774", "sip:example.com",
		"SIP/2.0/TLS pc33.example.com:5061;branch=z9hG4bK776asdhds;rport", "SIP/2.0/UDP [2001:db8::1];branch=z",
		"Digest realm=\"r\", nonce=\"n\", qop=\"auth,auth-int\", algorithm=SHA-256, stale=true",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if u, err := ParseURI(s); err == nil {
			again, err := ParseURI(u.String())
			if err != nil || again != u {
				t.Fatalf("%q read as %+v, written as %q, read again as %+v, %v", s, u, u.String(), again, err)
			}
		}
		if a, err := ParseAddr(s); err == nil {
			again, err := ParseAddr(a.String())
			if err != nil || again != a {
				t.Fatalf("%q read as %+v, written as %q, read again as %+v, %v", s, a, a.String(), again, err)
			}
		}
		ParseVia(s)
		if ch, err := ParseChallenge(s); err == nil {
			ch.Authorize("u", "p", "INVITE", "sip:a@b", 1, "c")
		}
	})
}
