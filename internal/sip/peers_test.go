package sip

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// streamServer plays the trunk's server over TCP by hand: it answers
// OPTIONS and REGISTER and hands every other message on.
type streamServer struct {
	t    *testing.T
	addr string
	got  chan *Message
	mu   sync.Mutex
	conn net.Conn
}

func newStreamServer(t *testing.T) *streamServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &streamServer{t: t, addr: l.Addr().String(), got: make(chan *Message, 64)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conn = c
			s.mu.Unlock()
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					m, err := Read(r, nil)
					if err != nil {
						return
					}
					if m.Method == OPTIONS || m.Method == REGISTER {
						c.Write(m.Response(200, "OK", "s").Marshal())
						continue
					}
					s.got <- m
				}
			}()
		}
	}()
	return s
}

func (s *streamServer) send(m *Message) {
	s.t.Helper()
	for range 200 {
		s.mu.Lock()
		c := s.conn
		s.mu.Unlock()
		if c != nil {
			c.Write(m.Marshal())
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatal("nothing connected")
}

// status returns the next response with a status of at least low.
func (s *streamServer) status(low int, d time.Duration) *Message {
	end := time.After(d)
	for {
		select {
		case m := <-s.got:
			if !m.IsRequest() && m.Status >= low {
				return m
			}
		case <-end:
			return nil
		}
	}
}

func request(method, branch, from, to, callID string, seq int) *Message {
	m := &Message{Method: method, URI: "sip:2@127.0.0.1"}
	m.Add("Via", "SIP/2.0/TCP 127.0.0.1:5060;branch="+branch)
	m.Add("Max-Forwards", "70")
	m.Add("From", from)
	m.Add("To", to)
	m.Add("Call-ID", callID)
	m.Add("CSeq", fmt.Sprintf("%d %s", seq, method))
	if method == INVITE {
		m.Add("Contact", "<sip:1@127.0.0.1:5060;transport=tcp>")
	}
	return m
}

// A call whose To header has a tel URI is a call like another (RFC 3261
// section 8.2.2.1): the answer has a tag and its ACK is taken.
func TestCallToTelURI(t *testing.T) {
	p := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: p.addr, Username: "a"})
	p.send(request(INVITE, "z9hG4bKtel1", "<sip:1@test>;tag=p", "<tel:+15550100>", "tel", 1))
	in := recv(t, s.invites, "INVITE")
	call, err := in.Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	ok := p.status(200, 2*time.Second)
	if !strings.Contains(ok.Get("To"), "tag=") {
		t.Errorf("the 200 has no To tag: %q", ok.Get("To"))
	}
	ack := request(ACK, "z9hG4bKtel2", ok.Get("From"), ok.Get("To"), "tel", 1)
	p.send(ack)
	select {
	case <-call.acked:
	case <-time.After(time.Second):
		t.Error("the ACK was not taken: the call is ended after 32 s")
	}
	call.end("test")
}

// A caller may be named by a tel URI (RFC 3261 section 8.1.1.3).
func TestCallFromTelURI(t *testing.T) {
	p := newStreamServer(t)
	newSide(t, Config{Transport: "tcp", Server: p.addr, Username: "a"})
	p.send(request(INVITE, "z9hG4bKtelf", "<tel:+15550100>;tag=p", "<sip:2@test>", "telf", 1))
	if m := p.status(200, 500*time.Millisecond); m != nil {
		t.Fatalf("refused: %d %s", m.Status, m.Reason)
	}
}

// Via values may share one header field (RFC 3261 section 7.3.1). The
// CANCEL has the topmost only (section 9.1) and still finds its INVITE.
func TestCancelWithViasInOneField(t *testing.T) {
	p := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: p.addr, Username: "a"})
	inv := request(INVITE, "z9hG4bKtop", "<sip:1@test>;tag=p", "<sip:2@test>", "vias", 1)
	top := inv.Get("Via")
	inv.Headers[0].Value = top + ", SIP/2.0/UDP 192.0.2.7:5060;branch=z9hG4bKbelow"
	p.send(inv)
	in := recv(t, s.invites, "INVITE")
	p.send(request(CANCEL, "z9hG4bKtop", "<sip:1@test>;tag=p", "<sip:2@test>", "vias", 1))
	if m := p.status(200, 2*time.Second); m == nil || m.Status != 200 {
		t.Errorf("the CANCEL got %d", m.Status)
	}
	select {
	case <-in.Canceled():
	case <-time.After(500 * time.Millisecond):
		t.Error("the call goes on after its CANCEL")
	}
}

// closer is a registrar that answers each REGISTER with status and then
// closes the connection.
func closer(t *testing.T, status int) (string, *atomic.Int32) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					m, err := Read(r, nil)
					if err != nil {
						return
					}
					c.Write(m.Response(status, "x", "s").Marshal())
					if m.Method == REGISTER {
						n.Add(1)
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String(), &n
}

// A failed registration is tried again after the wait of RFC 5626 section
// 4.5, also when the server closes the connection with its refusal.
func TestWaitAfterRefusalAndClose(t *testing.T) {
	addr, n := closer(t, 403)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	time.Sleep(2 * time.Second)
	if got := n.Load(); got > 2 {
		t.Fatalf("%d REGISTER requests in 2 s; the first retry is due after 30 s", got)
	}
}

// The same for a server that takes the registration and closes.
func TestWaitAfterSuccessAndClose(t *testing.T) {
	addr, n := closer(t, 200)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	time.Sleep(2 * time.Second)
	if got := n.Load(); got > 20 {
		t.Fatalf("%d REGISTER requests in 2 s", got)
	}
}

// shortRegistrar takes registrations over TCP that last a second and tells of
// each. It says that it answers keep-alives if keeps is set, and then does.
func shortRegistrar(t *testing.T, keeps bool) (string, chan net.Conn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	registered := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					blanks := 0
					m, err := Read(r, func() {
						if blanks++; keeps && blanks%2 == 0 {
							c.Write(pong)
						}
					})
					if err != nil {
						return
					}
					resp := m.Response(200, "OK", "s")
					resp.Add("Expires", "1")
					if keeps {
						resp.Add("Require", "outbound")
						resp.Add("Flow-Timer", "1")
					}
					c.Write(resp.Marshal())
					if m.Method == REGISTER {
						registered <- c
					}
				}
			}()
		}
	}()
	return l.Addr().String(), registered
}

// With keep-alives in use, a flow is a success once one was answered: only
// then is it formed again at once (RFC 5626 section 4.5).
func TestFlowWithKeepAlives(t *testing.T) {
	addr, registered := shortRegistrar(t, true)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	c := recv(t, registered, "registration")
	time.Sleep(1500 * time.Millisecond) // a ping is sent within a second
	c.Close()
	recv(t, registered, "registration after a flow that was a success").Close()
	select {
	case <-registered:
		t.Fatal("a flow without an answered keep-alive was formed again at once")
	case <-time.After(2 * time.Second):
	}
}

// Without them it is one that stood for the base time, also when the
// registration was refreshed meanwhile.
func TestFlowWithoutKeepAlives(t *testing.T) {
	set(t, &recoveryBase, 5500*time.Millisecond)
	addr, registered := shortRegistrar(t, false)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	recv(t, registered, "registration")
	c := func() net.Conn {
		select {
		case c := <-registered:
			return c
		case <-time.After(8 * time.Second):
			t.Fatal("the registration was not refreshed")
			return nil
		}
	}()
	time.Sleep(time.Second)
	c.Close()
	recv(t, registered, "registration after a flow that stood").Close()
	select {
	case <-registered:
		t.Fatal("a flow that was lost at once was formed again at once")
	case <-time.After(2 * time.Second):
	}
}

// After a failure the wait holds, also when the server answers OPTIONS
// again meanwhile (RFC 5626 section 4.5).
func TestWaitHoldsWhenTheServerIsBack(t *testing.T) {
	set(t, &pingInterval, 20*time.Millisecond)
	set(t, &timerTimeout, 200*time.Millisecond)
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	var registers atomic.Int32
	var back atomic.Bool
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := server.ReadFrom(buf)
			if err != nil {
				return
			}
			m, err := Parse(buf[:n])
			switch {
			case err != nil:
			case m.Method == REGISTER:
				registers.Add(1)
				server.WriteTo(m.Response(503, "Service Unavailable", "s").Marshal(), from)
			case back.Load():
				server.WriteTo(m.Response(200, "OK", "s").Marshal(), from)
			}
		}
	}()
	s := newSide(t, Config{Transport: "udp", Server: server.LocalAddr().String(), Username: "a", Register: true})
	time.Sleep(3 * timerTimeout)
	back.Store(true)
	time.Sleep(3 * timerTimeout)
	if !s.ua.Reachable() {
		t.Fatal("the server is not seen again")
	}
	if n := registers.Load(); n != 1 {
		t.Fatalf("%d REGISTER requests, and the second is due after 30 s", n)
	}
}

// The lifetime is that of the binding with this side's instance, also when
// the server shows another address in it (RFC 5626 section 6).
func TestLifetimeOfRewrittenContact(t *testing.T) {
	p := newRawPeer(t)
	ua, err := New(Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", p.port()), Username: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ua.listen(); err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	go func() {
		m, from := p.next(2 * time.Second)
		if m == nil {
			return
		}
		a, _ := ParseAddr(m.Get("Contact"))
		a.URI.Host, a.URI.Port = "198.51.100.9", 40123
		ok := m.Response(200, "OK", "s")
		ok.Add("Contact", a.String()+";expires=60")
		p.conn.WriteToUDP(ok.Marshal(), from)
	}()
	granted, err := ua.register(context.Background(), time.Hour)
	if err != nil || granted != time.Minute {
		t.Fatalf("granted %v, %v; the server said 60 s", granted, err)
	}
}

// The head of a message over a stream has a size limit too.
func TestEndlessFoldedHeader(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		io.WriteString(pw, "OPTIONS sip:a SIP/2.0\r\nSubject: x\r\n")
		line := " " + strings.Repeat("a", 8000) + "\r\n"
		for range 1000 { // 8 MB
			if _, err := io.WriteString(pw, line); err != nil {
				return
			}
		}
		pw.CloseWithError(errors.New("8 MB of one header were taken"))
	}()
	_, err := Read(bufio.NewReaderSize(pr, maxLineLen), nil)
	if err == nil || strings.Contains(err.Error(), "8 MB") {
		t.Fatal(err)
	}
}
