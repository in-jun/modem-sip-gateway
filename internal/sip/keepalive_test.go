package sip

import (
	"bufio"
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// set gives a package timer a value for the test. It is put back after the
// user agents of the test have closed.
func set(t *testing.T, v *time.Duration, to time.Duration) {
	t.Helper()
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// streamPeer is a registrar over TCP that tells what it is sent: "connect",
// "register", "options" and "ping". It marks the Via of its answer to
// REGISTER with via, answers pings if pongs and OPTIONS if options.
func streamPeer(t *testing.T, via string, pongs, options bool) (string, <-chan string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	events := make(chan string, 256)
	serve := func(stream net.Conn) {
		defer stream.Close()
		events <- "connect"
		blanks := 0
		blank := func() {
			if blanks++; blanks%2 == 0 {
				events <- "ping"
				if pongs {
					stream.Write([]byte("\r\n"))
				}
			}
		}
		r := bufio.NewReader(stream)
		for {
			m, err := Read(r, blank)
			if err != nil {
				return
			}
			switch m.Method {
			case REGISTER:
				resp := m.Response(200, "OK", "r")
				resp.Set("Via", strings.Replace(m.Get("Via"), ";keep", via, 1))
				resp.Add("Contact", m.Get("Contact")+";expires=600")
				stream.Write(resp.Marshal())
				if m.Get("Expires") != "0" {
					events <- "register"
				}
			case OPTIONS:
				events <- "options"
				if options {
					stream.Write(m.Response(200, "OK", "o").Marshal())
				}
			}
		}
	}
	go func() {
		for {
			stream, err := l.Accept()
			if err != nil {
				return
			}
			go serve(stream)
		}
	}()
	return l.Addr().String(), events
}

// next returns the next event that is one of those asked for.
func next(t *testing.T, events <-chan string, of ...string) string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-events:
			for _, want := range of {
				if e == want {
					return e
				}
			}
		case <-deadline:
			t.Fatalf("none of %v came", of)
		}
	}
}

func TestKeepingOf(t *testing.T) {
	base := "SIP/2.0 200 OK\r\nFrom: <sip:a@h>;tag=1\r\nTo: <sip:a@h>;tag=2\r\nCall-ID: c\r\nCSeq: 1 REGISTER\r\n"
	for _, c := range []struct {
		name, headers string
		want          keeping
	}{
		{"no keep", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\n", keeping{}},
		{"keep without a value", "Via: SIP/2.0/TCP h;branch=z9hG4bKx;keep\r\n", keeping{}},
		{"keep with a value", "Via: SIP/2.0/TCP h;branch=z9hG4bKx;keep=30\r\n", keeping{true, 30 * time.Second}},
		{"keep of zero", "Via: SIP/2.0/TCP h;keep=0;branch=z9hG4bKx\r\n", keeping{true, 0}},
		{"outbound", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nRequire: outbound\r\n", keeping{true, 0}},
		{"outbound with a timer", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nRequire: path, Outbound\r\nFlow-Timer: 110\r\n", keeping{true, 110 * time.Second}},
		{"a timer alone", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nFlow-Timer: 110\r\n", keeping{}},
		{"outbound only supported", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nSupported: outbound\r\n", keeping{}},
		{"path with ob", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nPath: <sip:edge.example;lr;ob>\r\n", keeping{true, 0}},
		{"path without ob", "Via: SIP/2.0/TCP h;branch=z9hG4bKx\r\nPath: <sip:edge.example;lr>\r\n", keeping{}},
	} {
		m, err := Parse([]byte(base + c.headers + "\r\n"))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := keepingOf(m); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestKeepWait(t *testing.T) {
	for _, c := range []struct {
		k           keeping
		stream      bool
		least, most time.Duration
	}{
		{keeping{}, true, 96 * time.Second, 120 * time.Second},
		{keeping{}, false, 24 * time.Second, 29 * time.Second},
		{keeping{true, 100 * time.Second}, true, 80 * time.Second, 100 * time.Second},
		{keeping{true, 100 * time.Second}, false, 80 * time.Second, 100 * time.Second},
	} {
		low, high := c.most, c.least
		for range 2000 {
			w := c.k.wait(c.stream)
			if w < c.least || w > c.most {
				t.Fatalf("%+v: %v is outside %v to %v", c, w, c.least, c.most)
			}
			low, high = min(low, w), max(high, w)
		}
		if spread := c.most - c.least; high-low < spread/2 {
			t.Errorf("%+v: waits only from %v to %v", c, low, high)
		}
	}
}

// The server tells that it answers keep-alives: each ping gets its pong and
// the connection stays.
func TestKeepAgreed(t *testing.T) {
	set(t, &streamKeepInterval, 30*time.Millisecond)
	set(t, &pongTimeout, 2*time.Second)
	addr, events := streamPeer(t, ";keep=0", true, true)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	next(t, events, "register")
	for range 4 {
		if e := next(t, events, "ping", "connect"); e != "ping" {
			t.Fatal("the connection was opened again")
		}
	}
}

// The server tells that it answers but no pong comes: the flow has failed,
// and the registration is made again over a new connection.
func TestKeepNoPong(t *testing.T) {
	set(t, &streamKeepInterval, 30*time.Millisecond)
	set(t, &pongTimeout, 60*time.Millisecond)
	set(t, &recoveryBase, 10*time.Millisecond)
	addr, events := streamPeer(t, ";keep=0", false, true)
	newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: true})
	next(t, events, "register")
	next(t, events, "ping")
	next(t, events, "connect")
	next(t, events, "register")
}

// The server does not tell that it answers: pings are sent all the same,
// and a missing pong means nothing.
func TestKeepNotAgreed(t *testing.T) {
	set(t, &streamKeepInterval, 30*time.Millisecond)
	set(t, &pongTimeout, 30*time.Millisecond)
	for _, register := range []bool{true, false} {
		addr, events := streamPeer(t, ";keep", false, true)
		side := newSide(t, Config{Transport: "tcp", Server: addr, Username: "a", Register: register})
		for range 5 {
			if e := next(t, events, "ping", "connect"); e == "connect" {
				// The first event of a connection.
				if e = next(t, events, "ping", "connect"); e != "ping" {
					t.Fatalf("register=%v: the connection was opened again", register)
				}
			}
		}
		side.ua.Close()
	}
}

// The peer does not answer OPTIONS: it is not reachable, and the connection
// is opened again for the next one.
func TestPingNoAnswer(t *testing.T) {
	set(t, &pingInterval, 20*time.Millisecond)
	set(t, &timerTimeout, 100*time.Millisecond)
	addr, events := streamPeer(t, ";keep", false, false)
	side := newSide(t, Config{Transport: "tcp", Server: addr, Username: "a"})
	next(t, events, "connect")
	next(t, events, "options")
	next(t, events, "connect")
	next(t, events, "options")
	if side.ua.Reachable() {
		t.Fatal("a peer that does not answer is taken as reachable")
	}
}

// A registrar over UDP that stops answering and answers again may have lost
// the registration: it is made again each time.
func TestRegistersAgainAfterSilence(t *testing.T) {
	set(t, &recoveryBase, 10*time.Millisecond)
	set(t, &pingInterval, 20*time.Millisecond)
	set(t, &timerTimeout, 100*time.Millisecond)
	sock, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Close() })
	var silent atomic.Bool
	registers := make(chan struct{}, 256)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := sock.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m, err := Parse(buf[:n])
			if err != nil || !m.IsRequest() || silent.Load() {
				continue
			}
			resp := m.Response(200, "OK", "r")
			if m.Method == REGISTER {
				resp.Add("Contact", m.Get("Contact")+";expires=600")
				if m.Get("Expires") != "0" {
					registers <- struct{}{}
				}
			}
			sock.WriteToUDP(resp.Marshal(), from)
		}
	}()
	registered := func(what string) {
		t.Helper()
		select {
		case <-registers:
		case <-time.After(3 * time.Second):
			t.Fatalf("no registration %s", what)
		}
	}
	side := newSide(t, Config{Transport: "udp", Server: sock.LocalAddr().String(), Username: "a", Register: true})
	registered("at the start")
	for !side.ua.Reachable() {
		time.Sleep(5 * time.Millisecond)
	}
	silent.Store(true)
	for side.ua.Reachable() {
		time.Sleep(5 * time.Millisecond)
	}
	for len(registers) > 0 {
		<-registers
	}
	silent.Store(false)
	registered("after the silence")
}

// datagramPeer is a registrar over UDP that tells what it is sent:
// "register" and "bind". It adds headers to its answer to REGISTER and
// answers each Binding Request with what answer returns, if anything.
func datagramPeer(t *testing.T, headers [][2]string, answer func(req []byte, from *net.UDPAddr) []byte) (string, <-chan string) {
	t.Helper()
	sock, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Close() })
	events := make(chan string, 256)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := sock.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if buf[0] < 2 {
				events <- "bind"
				if resp := answer(buf[:n], from); resp != nil {
					sock.WriteToUDP(resp, from)
				}
				continue
			}
			m, err := Parse(buf[:n])
			if err != nil || !m.IsRequest() {
				continue
			}
			resp := m.Response(200, "OK", "r")
			if m.Method == REGISTER {
				for _, h := range headers {
					resp.Add(h[0], h[1])
				}
				resp.Add("Contact", m.Get("Contact")+";expires=600")
				if m.Get("Expires") != "0" {
					events <- "register"
				}
			}
			sock.WriteToUDP(resp.Marshal(), from)
		}
	}()
	return sock.LocalAddr().String(), events
}

// The registrar tells that it follows the outbound rules: Binding Requests
// keep the flow, and a change of the address it sees is a failure of the
// flow, after which the registration is made again.
func TestBindingKeepsTheFlow(t *testing.T) {
	set(t, &datagramKeepInterval, 30*time.Millisecond)
	set(t, &datagramKeepSpread, 5*time.Millisecond)
	moved := make(chan struct{})
	addr, events := datagramPeer(t, [][2]string{{"Require", "outbound"}}, func(req []byte, from *net.UDPAddr) []byte {
		select {
		case <-moved:
			return bound(req, &net.UDPAddr{IP: from.IP, Port: from.Port + 1})
		default:
			return bound(req, from)
		}
	})
	newSide(t, Config{Transport: "udp", Server: addr, Username: "a", Register: true})
	next(t, events, "register")
	for range 4 {
		if e := next(t, events, "bind", "register"); e != "bind" {
			t.Fatal("the registration was made again")
		}
	}
	close(moved)
	next(t, events, "register")
}

// Without the registrar's word no Binding Request is sent.
func TestNoBindingUnasked(t *testing.T) {
	set(t, &datagramKeepInterval, 30*time.Millisecond)
	set(t, &datagramKeepSpread, 5*time.Millisecond)
	for _, headers := range [][][2]string{nil, {{"Supported", "outbound"}}, {{"Flow-Timer", "1"}}} {
		addr, events := datagramPeer(t, headers, func([]byte, *net.UDPAddr) []byte { return nil })
		side := newSide(t, Config{Transport: "udp", Server: addr, Username: "a", Register: true})
		next(t, events, "register")
		quiet := time.After(300 * time.Millisecond)
	wait:
		for {
			select {
			case e := <-events:
				if e == "bind" {
					t.Fatalf("%v: a Binding Request was sent", headers)
				}
			case <-quiet:
				break wait
			}
		}
		side.ua.Close()
	}
}

// A Binding Request that gets no answer, or an error, is a failure of the
// flow.
func TestBindingFails(t *testing.T) {
	set(t, &datagramKeepInterval, 30*time.Millisecond)
	set(t, &datagramKeepSpread, 5*time.Millisecond)
	set(t, &stunRTO, 2*time.Millisecond)
	set(t, &recoveryBase, 10*time.Millisecond)
	refuse := func(req []byte, _ *net.UDPAddr) []byte {
		resp := make([]byte, stunHeaderLen)
		binary.BigEndian.PutUint16(resp, stunBindingError)
		copy(resp[4:], req[4:20])
		return resp
	}
	for name, answer := range map[string]func([]byte, *net.UDPAddr) []byte{
		"no answer": func([]byte, *net.UDPAddr) []byte { return nil },
		"error":     refuse,
	} {
		addr, events := datagramPeer(t, [][2]string{{"Path", "<sip:edge.example;lr;ob>"}}, answer)
		side := newSide(t, Config{Transport: "udp", Server: addr, Username: "a", Register: true})
		next(t, events, "register")
		binds := 0
		for next(t, events, "bind", "register") == "bind" {
			binds++
		}
		if want := map[string]int{"no answer": stunRequests, "error": 1}[name]; binds != want {
			t.Errorf("%s: %d Binding Requests before the flow failed, want %d", name, binds, want)
		}
		side.ua.Close()
	}
}

func TestWilling(t *testing.T) {
	for via, want := range map[string]string{
		"SIP/2.0/TCP h:5060;branch=z9hG4bKx;rport;keep": "SIP/2.0/TCP h:5060;branch=z9hG4bKx;rport;keep=0",
		"SIP/2.0/TCP h:5060;keep;branch=z9hG4bKx":       "SIP/2.0/TCP h:5060;keep=0;branch=z9hG4bKx",
		"SIP/2.0/TCP h:5060;branch=z9hG4bKx":            "SIP/2.0/TCP h:5060;branch=z9hG4bKx",
		"SIP/2.0/TCP h:5060;branch=z9hG4bKx;keep=30":    "SIP/2.0/TCP h:5060;branch=z9hG4bKx;keep=30",
		"SIP/2.0/TCP h:5060;branch=z9hG4bKx;keepers":    "SIP/2.0/TCP h:5060;branch=z9hG4bKx;keepers",
	} {
		req := &Message{Method: INVITE, URI: "sip:b@h"}
		req.Add("Via", via)
		req.Add("Via", "SIP/2.0/TCP far:5060;branch=z9hG4bKy;keep")
		req.Add("From", "<sip:a@h>;tag=1")
		req.Add("To", "<sip:b@h>")
		req.Add("Call-ID", "c")
		req.Add("CSeq", "1 INVITE")
		resp := req.Response(200, "OK", "2")
		willing(req, resp)
		if got := resp.Values("Via"); len(got) != 2 || got[0] != want || got[1] != "SIP/2.0/TCP far:5060;branch=z9hG4bKy;keep" {
			t.Errorf("%s: %q", via, got)
		}
	}
}

// Keep-alives are agreed for a call with its INVITE and last as long as the
// call: pings get their pongs over a stream, Binding Requests their answers
// over UDP.
func TestKeepForACall(t *testing.T) {
	set(t, &streamKeepInterval, 30*time.Millisecond)
	set(t, &datagramKeepInterval, 30*time.Millisecond)
	set(t, &datagramKeepSpread, 5*time.Millisecond)
	set(t, &pongTimeout, 100*time.Millisecond)
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		if a.ua.keeping().answered {
			t.Fatal("keep-alives are taken as answered before the peer has told")
		}
		bg(t, func() {
			call, err := recv(t, b.invites, "INVITE").Answer([]byte("answer"))
			if err != nil {
				t.Error(err)
				return
			}
			closed(t, call.Done(), "BYE at callee")
		})
		call, err := a.ua.Invite(context.Background(), "+821011112222", "+821033334444", []byte("offer"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if k := a.ua.keeping(); !k.answered || k.every != 0 {
			t.Fatalf("during the call: %+v", k)
		}
		if b.ua.keeping().answered {
			t.Fatal("the callee takes its own keep-alives as answered")
		}
		// Several keep-alives go by, each answered: the flow and the call
		// stay.
		flow := func() *conn {
			a.ua.flowMu.Lock()
			defer a.ua.flowMu.Unlock()
			return a.ua.out
		}
		seen := func() string {
			a.ua.stunMu.Lock()
			defer a.ua.stunMu.Unlock()
			return a.ua.mapped
		}
		before := flow()
		deadline := time.Now().Add(5 * time.Second)
		for tr == "udp" && seen() == "" {
			if time.Now().After(deadline) {
				t.Fatal("no Binding Request was answered")
			}
			time.Sleep(5 * time.Millisecond)
		}
		select {
		case <-call.Done():
			t.Fatalf("the call ended: %s", call.Reason())
		case <-time.After(400 * time.Millisecond):
		}
		if flow() != before {
			t.Fatal("the connection was opened again")
		}
		if err := call.Bye(context.Background()); err != nil {
			t.Fatal(err)
		}
		if a.ua.keeping().answered {
			t.Fatal("keep-alives are still taken as answered after the call")
		}
	})
}

// The wait before registering again is between half and all of 30 s doubled
// for each failure, and never more than 1800 s (RFC 5626 section 4.5).
func TestRecoveryWait(t *testing.T) {
	for failures, most := range map[int]time.Duration{1: 60 * time.Second, 3: 240 * time.Second, 6: 1800 * time.Second, 40: 1800 * time.Second} {
		least, greatest := most, time.Duration(0)
		for range 2000 {
			w := recoveryWait(failures)
			least, greatest = min(least, w), max(greatest, w)
		}
		if least < most/2 || greatest > most || greatest-least < most/4 {
			t.Errorf("after %d failures: %v to %v, want within %v to %v", failures, least, greatest, most/2, most)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{"": 0, "120": 2 * time.Minute, "5 (busy);duration=3": 5 * time.Second, "7;duration=3": 7 * time.Second, "soon": 0} {
		resp := &Message{Status: 503, Reason: "Service Unavailable"}
		if header != "" {
			resp.Add("Retry-After", header)
		}
		if got := refusal(resp).RetryAfter; got != want {
			t.Errorf("%q: %v, want %v", header, got, want)
		}
	}
}
