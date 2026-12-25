package sip

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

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
