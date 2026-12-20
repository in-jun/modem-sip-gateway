package sip

import (
	"strings"
	"testing"
	"time"
)

// The example of RFC 7616 section 3.9.1.
func TestDigestRFC7616(t *testing.T) {
	const (
		nonce  = "7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v"
		cnonce = "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ"
		opaque = "FQhe/qaU925kfnzjCev0ciny7QMkPqMAFRtzCUYo5tdS"
	)
	values := []string{
		`Digest realm="http-auth@example.org", qop="auth, auth-int", algorithm=SHA-256, nonce="` + nonce + `", opaque="` + opaque + `"`,
		`Digest realm="http-auth@example.org", qop="auth, auth-int", algorithm=MD5, nonce="` + nonce + `", opaque="` + opaque + `"`,
	}
	want := map[string]string{
		"MD5":     "8ca523f5e9506fed4657c9700eebdbec",
		"SHA-256": "753927fa0e85d155564e2e272a28d1802ca10daf4496794697cf8db5856cb6c1",
	}
	for _, v := range values {
		c, err := ParseChallenge(v)
		if err != nil {
			t.Fatal(err)
		}
		got := c.Authorize("Mufasa", "Circle of Life", "GET", "/dir/index.html", 1, cnonce)
		if !strings.Contains(got, `response="`+want[c.Algorithm]+`"`) {
			t.Errorf("%s: %s", c.Algorithm, got)
		}
		if !strings.Contains(got, "nc=00000001") || !strings.Contains(got, `opaque="`+opaque+`"`) || !strings.Contains(got, "qop=auth,") {
			t.Errorf("%s: %s", c.Algorithm, got)
		}
	}
	best, err := PickChallenge([]string{values[1], values[0]})
	if err != nil || best.Algorithm != "SHA-256" {
		t.Fatalf("PickChallenge = %+v, %v", best, err)
	}
}

// The example of RFC 2617 section 3.5, without the qop it offers, exercises
// the form without qop.
func TestDigestWithoutQOP(t *testing.T) {
	c, err := ParseChallenge(`Digest realm="testrealm@host.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093"`)
	if err != nil || c.Algorithm != "MD5" || c.QOP {
		t.Fatalf("%+v, %v", c, err)
	}
	got := c.Authorize("Mufasa", "Circle Of Life", "GET", "/dir/index.html", 1, "")
	if !strings.Contains(got, `response="670fd8c2df070c60b045671b8b24ff02"`) || strings.Contains(got, "qop") {
		t.Fatal(got)
	}
}

func TestChallengeRejects(t *testing.T) {
	for _, v := range []string{
		`Basic realm="x"`,
		`Digest realm="x", nonce="n", algorithm=SHA-512-256`,
		`Digest realm="x", nonce="n", algorithm=MD5-sess`,
		`Digest realm="x", nonce="n", qop="auth-int"`,
		`Digest realm="x"`,
	} {
		if _, err := ParseChallenge(v); err == nil {
			t.Errorf("accepted %s", v)
		}
	}
	if _, err := PickChallenge([]string{`Basic realm="x"`}); err == nil {
		t.Error("PickChallenge accepted Basic")
	}
}

func TestAuthenticator(t *testing.T) {
	a := NewAuthenticator("gw", `us"er`, "secret")
	now := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { return now }
	for i := range 2 {
		c, err := ParseChallenge(a.Challenges(false)[i]) // a new nonce each time
		if err != nil {
			t.Fatal(err)
		}
		const uri = "sip:1@gw"
		good := c.Authorize(`us"er`, "secret", INVITE, uri, 1, "abc")
		if ok, stale := a.Verify([]string{good}, INVITE, uri); !ok || stale {
			t.Errorf("%s: good credentials refused", c.Algorithm)
		}
		if ok, _ := a.Verify([]string{good}, INVITE, uri); ok {
			t.Errorf("%s: the same response accepted twice", c.Algorithm)
		}
		if ok, _ := a.Verify([]string{c.Authorize(`us"er`, "secret", INVITE, uri, 2, "abc")}, INVITE, uri); !ok {
			t.Errorf("%s: the next use of the nonce refused", c.Algorithm)
		}
		if ok, _ := a.Verify([]string{c.Authorize(`us"er`, "secret", BYE, uri, 3, "abc")}, INVITE, uri); ok {
			t.Errorf("%s: other method accepted", c.Algorithm)
		}
		if ok, _ := a.Verify([]string{c.Authorize(`us"er`, "secret", INVITE, uri, 3, "abc")}, INVITE, "sip:2@gw"); ok {
			t.Errorf("%s: other request URI accepted", c.Algorithm)
		}
		if ok, _ := a.Verify([]string{c.Authorize(`us"er`, "wrong", INVITE, uri, 3, "abc")}, INVITE, uri); ok {
			t.Errorf("%s: wrong password accepted", c.Algorithm)
		}
		forged := c
		forged.Nonce = "1.00.00000000000000000000000000000000"
		if ok, stale := a.Verify([]string{forged.Authorize(`us"er`, "secret", INVITE, uri, 1, "abc")}, INVITE, uri); ok || stale {
			t.Errorf("%s: forged nonce: ok=%v stale=%v", c.Algorithm, ok, stale)
		}
		now = now.Add(nonceLifetime + time.Second)
		if ok, stale := a.Verify([]string{c.Authorize(`us"er`, "secret", INVITE, uri, 3, "abc")}, INVITE, uri); ok || !stale {
			t.Errorf("%s: expired nonce: ok=%v stale=%v", c.Algorithm, ok, stale)
		}
		now = now.Add(-nonceLifetime - time.Second)
	}
}
