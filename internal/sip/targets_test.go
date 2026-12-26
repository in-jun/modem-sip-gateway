package sip

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// answerBy answers the INVITE that comes to p with headers, and returns once
// the caller has the call.
func answerBy(t *testing.T, s *side, p *streamServer, headers ...Header) *Call {
	t.Helper()
	got := make(chan *Call, 1)
	go func() {
		call, err := s.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		if err != nil {
			t.Error(err)
		}
		got <- call
	}()
	ok := recv(t, p.got, "INVITE").Response(200, "OK", "x")
	ok.Headers = append(ok.Headers, headers...)
	p.send(ok)
	return recv(t, got, "the call")
}

// expect fails the test unless the next request to p is of method.
func expect(t *testing.T, p *streamServer, method string) *Message {
	t.Helper()
	m := recv(t, p.got, method)
	if m.Method != method {
		t.Fatalf("got %s %d, not %s", m.Method, m.Status, method)
	}
	return m
}

func hangUp(t *testing.T, call *Call, p *streamServer) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call.Bye(context.Background()) }()
	p.send(expect(t, p, BYE).Response(200, "OK", ""))
	if err := recv(t, done, "the end of BYE"); err != nil {
		t.Fatal(err)
	}
}

// The requests of a call go to where the peer says it is, or if there is a
// route to it, to its first hop, and not to the server that the INVITE went
// to (RFC 3261 section 8.1.2).
func TestRequestsGoToTheTarget(t *testing.T) {
	for name, headers := range map[string]func(peer string) []Header{
		"contact": func(peer string) []Header {
			return []Header{{"Contact", "<sip:2@" + peer + ">"}}
		},
		"route": func(peer string) []Header {
			return []Header{{"Contact", "<sip:2@127.0.0.1:9>"}, {"Record-Route", "<sip:127.0.0.1:9;lr>"}, {"Record-Route", "<sip:" + peer + ";lr>"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			server, peer := newStreamServer(t), newStreamServer(t)
			s := newSide(t, Config{Transport: "tcp", Server: server.addr, Username: "a"})
			call := answerBy(t, s, server, headers(peer.addr)...)
			expect(t, peer, ACK)
			// The answer that comes once more gets its ACK the same way.
			again := &Message{Status: 200, Reason: "OK"}
			again.Add("Via", "SIP/2.0/TCP 127.0.0.1;branch=z9hG4bKold")
			again.Add("From", call.local)
			again.Add("To", call.remote)
			again.Add("Call-ID", call.callID)
			again.Add("CSeq", "1 INVITE")
			server.send(again)
			expect(t, peer, ACK)
			hangUp(t, call, peer)
			select {
			case m := <-server.got:
				t.Fatalf("%s went to the server", m.Method)
			default:
			}
		})
	}
}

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

// Over UDP too, and of a call that came in.
func TestByeGoesToTheTargetOverUDP(t *testing.T) {
	server, peer := newRawPeer(t), newRawPeer(t)
	s := newSide(t, Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", server.port()), Listen: "127.0.0.1:0", Username: "a", Password: "secret"})
	to := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.ua.LocalPort()}
	invite := request(INVITE, "z9hG4bKin", "<sip:1@test>;tag=p", "<sip:2@test>", "in", 1)
	invite.Set("Via", fmt.Sprintf("SIP/2.0/UDP 127.0.0.1:%d;branch=z9hG4bKin", server.port()))
	invite.Set("Contact", fmt.Sprintf("<sip:1@127.0.0.1:%d>", peer.port()))
	server.conn.WriteToUDP(invite.Marshal(), to)
	refused, _ := server.next(2 * time.Second)
	server.conn.WriteToUDP(withPassword(t, invite, refused).Marshal(), to)
	call, err := recv(t, s.invites, "INVITE").Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	ok, _ := server.next(time.Second)
	for ok != nil && ok.Status < 200 {
		ok, _ = server.next(time.Second)
	}
	if ok == nil {
		t.Fatal("no answer")
	}
	ack := request(ACK, "z9hG4bKack", ok.Get("From"), ok.Get("To"), "in", 2)
	server.conn.WriteToUDP(ack.Marshal(), to)
	closed(t, call.acked, "ACK")
	go call.Bye(context.Background())
	bye, from := peer.next(2 * time.Second)
	if bye == nil || bye.Method != BYE {
		t.Fatalf("got %v, not BYE", bye)
	}
	peer.conn.WriteToUDP(bye.Response(200, "OK", "").Marshal(), from)
	closed(t, call.Done(), "the end of the call")
}

// The password is the server's, at whichever port of its address. Another peer
// that asks for it is given nothing that it could be guessed from.
func TestChallengeToBye(t *testing.T) {
	server := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: server.addr, Username: "a", Password: "secret"})
	for name, peer := range map[string]*streamServer{"server": server, "port": newStreamServer(t), "other": newStreamServerAt(t, "127.0.0.2")} {
		call := answerBy(t, s, server, Header{"Contact", "<sip:2@" + peer.addr + ">"})
		expect(t, peer, ACK)
		go call.Bye(context.Background())
		refused := expect(t, peer, BYE).Response(401, "Unauthorized", "")
		refused.Add("WWW-Authenticate", NewAuthenticator("r", "a", "secret").Challenges(false)[1])
		peer.send(refused)
		var given string
		select {
		case <-call.Done():
		case again := <-peer.got:
			given = again.Get("Authorization")
			peer.send(again.Response(200, "OK", ""))
			closed(t, call.Done(), "the end of the call")
		}
		if (given == "") != (name == "other") {
			t.Errorf("%s was given %q", name, given)
		}
	}
}

// The server is known by the address it is configured with too, when its calls
// come from another.
func TestChallengeByAServerOfTwoAddresses(t *testing.T) {
	server := newRawPeer(t)
	at := fmt.Sprintf("127.0.0.1:%d", server.port())
	s := newSide(t, Config{Transport: "udp", Server: at, Username: "a", Password: "secret"})
	call := &Call{ua: s.ua, callID: "two", local: "<sip:a@test>;tag=l", remote: "<sip:1@test>;tag=r", target: "sip:1@" + at,
		Source: net.IPv4(127, 0, 0, 2), done: make(chan struct{})}
	go call.bye(context.Background())
	bye, from := server.next(2 * time.Second)
	if bye == nil {
		t.Fatal("no BYE")
	}
	refused := bye.Response(401, "Unauthorized", "")
	refused.Add("WWW-Authenticate", NewAuthenticator("r", "a", "secret").Challenges(false)[1])
	server.conn.WriteToUDP(refused.Marshal(), from)
	again, _ := server.next(2 * time.Second)
	if again == nil || again.Get("Authorization") == "" {
		t.Fatalf("got %v, without credentials", again)
	}
	server.conn.WriteToUDP(again.Response(200, "OK", "").Marshal(), from)
	closed(t, call.Done(), "the end of the call")
}

// A peer that is not where it says is reached through the server.
func TestTargetThatDoesNotAnswer(t *testing.T) {
	server := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: server.addr, Username: "a"})
	call := answerBy(t, s, server, Header{"Contact", fmt.Sprintf("<sip:2@127.0.0.1:%d>", freePort(t))})
	expect(t, server, ACK)
	hangUp(t, call, server)
}

// A side that is registered sends everything over the connection it is
// registered over.
func TestRegisteredSideStaysAtTheServer(t *testing.T) {
	server, peer := newStreamServer(t), newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: server.addr, Username: "a", Register: true})
	call := answerBy(t, s, server, Header{"Contact", "<sip:2@" + peer.addr + ">"})
	expect(t, server, ACK)
	hangUp(t, call, server)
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
	go call.Bye(context.Background())
	for {
		if m := recv(t, peer.got, "BYE"); m.Method == BYE {
			peer.send(m.Response(200, "OK", ""))
			break
		}
	}
	closed(t, call.Done(), "the end of the call")
}
