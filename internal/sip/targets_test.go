package sip

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// withPassword returns req again, as refused asks for it.
func withPassword(t *testing.T, req, refused *Message) *Message {
	t.Helper()
	if refused == nil || refused.Status != 401 {
		t.Fatalf("got %v, not a challenge", refused)
	}
	ch, err := PickChallenge(refused.Fields("WWW-Authenticate"))
	if err != nil {
		t.Fatal(err)
	}
	req.Set("Via", req.Get("Via")+"2")
	req.Set("CSeq", "2 "+req.Method)
	req.Add("Authorization", ch.Authorize("a", "secret", req.Method, req.URI, 1, "c"))
	return req
}

// An address that means something only in the network or on the host of who
// names it leads nowhere here, or to somebody else.
func TestTargetOfThePeersOwn(t *testing.T) {
	ua, err := New(Config{Transport: "udp", Server: "198.51.100.9", Username: "a"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		named, host string
		ok          bool
	}{
		{"198.51.100.9", "198.51.100.7", true},
		{"198.51.100.9", "10.0.0.7", false},
		{"198.51.100.9", "100.64.0.7", false},
		{"198.51.100.9", "0.0.0.0", false},
		{"198.51.100.9", "", false},
		{"10.0.0.9", "10.0.0.7", true},
		{"10.0.0.9", "198.51.100.7", true},
		{"10.0.0.9", "127.0.0.1", false},
		{"10.0.0.9", "169.254.0.7", false},
		{"127.0.0.1", "127.0.0.2", true},
	} {
		got, err := ua.reach(context.Background(), URI{Scheme: "sip", Host: c.host}, net.ParseIP(c.named), nil)
		if c.ok != (err == nil) || c.ok && (got.raddr.IP.String() != c.host || got.raddr.Port != 5060) {
			t.Errorf("%s as %s names it: %v, %v", c.host, c.named, got, err)
		}
	}
}

// Who is not known cannot have an answer sent to a host of their choice by
// naming it in the Via and closing the connection.
func TestAnswerToAHostTheViaNames(t *testing.T) {
	s := newSide(t, Config{Transport: "tcp", Server: "127.0.0.9:9", Listen: "127.0.0.1:0", Username: "a", Password: "secret"})
	for _, known := range []bool{false, true} {
		named, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Fatal(err)
		}
		defer named.Close()
		stream, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", s.ua.LocalPort()))
		if err != nil {
			t.Fatal(err)
		}
		stream.Close()
		m := request(CANCEL, "z9hG4bKnamed", "<sip:1@test>;tag=p", "<sip:2@test>", "named", 1)
		m.Set("Via", "SIP/2.0/TCP "+named.Addr().String()+";branch=z9hG4bKnamed")
		tx := &serverTx{ua: s.ua, req: m, known: known, acked: make(chan struct{}),
			c: &conn{ua: s.ua, stream: stream, done: make(chan struct{})}}
		s.ua.handle(tx)
		named.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
		c, err := named.Accept()
		if known != (err == nil) {
			t.Errorf("known %v: a connection to the host of the Via %v", known, err == nil)
		}
		if err == nil {
			c.Close()
		}
	}
}

// The connection an INVITE came over ends while it rings: the answer goes
// over a new one, to the port the Via names (RFC 3261 section 18.2.2).
func TestAnswerOverANewConnection(t *testing.T) {
	peer := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: "127.0.0.9:9", Listen: "127.0.0.1:0", Username: "a", Password: "secret"})
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", s.ua.LocalPort()))
	if err != nil {
		t.Fatal(err)
	}
	invite := request(INVITE, "z9hG4bKnew", "<sip:1@test>;tag=p", "<sip:2@test>", "new", 1)
	invite.Set("Via", "SIP/2.0/TCP "+peer.addr+";branch=z9hG4bKnew")
	invite.Set("Contact", "<sip:1@"+peer.addr+">")
	c.Write(invite.Marshal())
	refused, err := Read(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(withPassword(t, invite, refused).Marshal())
	in := recv(t, s.invites, "INVITE")
	c.Close()
	closed(t, in.tx.c.done, "the end of the connection")
	call, err := in.Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	ok := peer.status(200, 2*time.Second)
	if ok == nil || ok.Status != 200 {
		t.Fatalf("got %v, not the answer", ok)
	}
	peer.send(request(ACK, "z9hG4bKnewack", ok.Get("From"), ok.Get("To"), "new", 2))
	closed(t, call.acked, "ACK")
}
