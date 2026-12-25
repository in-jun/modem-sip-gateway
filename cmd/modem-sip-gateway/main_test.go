package main

import "testing"

// What follows a stray word is not passed over in silence.
func TestStrayArgument(t *testing.T) {
	o, err := parse([]string{"-sip-server", "s", "-number", "+821012345678", "-sip-register", "true", "-srtp", "-api-listen", "127.0.0.1:8080"})
	if err == nil && (!o.srtp || o.apiListen == "") {
		t.Fatalf("taken without -srtp and -api-listen: srtp=%v apiListen=%q", o.srtp, o.apiListen)
	}
}
