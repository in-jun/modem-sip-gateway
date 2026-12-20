package sip

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type side struct {
	ua       *UA
	invites  chan *Incoming
	messages chan string
}

func newSide(t *testing.T, cfg Config) *side {
	t.Helper()
	s := &side{invites: make(chan *Incoming, 4), messages: make(chan string, 4)}
	cfg.OnInvite = func(in *Incoming) { s.invites <- in }
	cfg.OnMessage = func(from Addr, to, ct string, body []byte) int {
		s.messages <- from.URI.User + ">" + to + ":" + ct + ":" + string(body)
		return 200
	}
	ua, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := ua.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ua.Close)
	s.ua = ua
	return s
}

// freePort returns a port that nothing listens on, for either protocol.
// freePort returns a port that is free for both TCP and UDP.
func freePort(t *testing.T) int {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		l.Close()
		if err == nil {
			u.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// pair returns two user agents that are each other's trunk peer.
func pair(t *testing.T, transport string, mod func(a, b *Config)) (a, b *side) {
	t.Helper()
	portA, portB := freePort(t), freePort(t)
	cfgA := Config{Transport: transport, Server: fmt.Sprintf("127.0.0.1:%d", portB), Listen: fmt.Sprintf("127.0.0.1:%d", portA), Domain: "test", Username: "line", Password: "secret"}
	cfgB := Config{Transport: transport, Server: fmt.Sprintf("127.0.0.1:%d", portA), Listen: fmt.Sprintf("127.0.0.1:%d", portB), Domain: "test", Username: "line", Password: "secret"}
	if transport == "tls" {
		server, client := certificate(t)
		cfgA.ServerTLS, cfgA.TLS = server, client
		cfgB.ServerTLS, cfgB.TLS = server, client
	}
	if mod != nil {
		mod(&cfgA, &cfgB)
	}
	return newSide(t, cfgA), newSide(t, cfgB)
}

// bg runs f in a goroutine that the test waits for before it ends.
func bg(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	t.Cleanup(func() { closed(t, done, "background goroutine") })
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func closed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func eachTransport(t *testing.T, f func(t *testing.T, transport string)) {
	for _, tr := range []string{"udp", "tcp", "tls"} {
		t.Run(tr, func(t *testing.T) { f(t, tr) })
	}
}

func TestCallAnswerAndBye(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		var progress []int
		var pmu sync.Mutex
		bg(t, func() {
			in := recv(t, b.invites, "INVITE")
			if in.From.URI.User != "+821011112222" || in.To != "+821033334444" || string(in.Offer) != "offer" {
				t.Errorf("incoming = %+v", in)
			}
			in.Ringing()
			time.Sleep(20 * time.Millisecond)
			call, err := in.Answer([]byte("answer"))
			if err != nil {
				t.Error(err)
				return
			}
			closed(t, call.acked, "ACK")
			b.invites <- nil
			closed(t, call.Done(), "BYE at callee")
			if call.Reason() != "remote hangup" {
				t.Errorf("reason = %q", call.Reason())
			}
			b.invites <- nil
		})
		call, err := a.ua.Invite(context.Background(), "+821011112222", "+821033334444", []byte("offer"), func(s int) {
			pmu.Lock()
			progress = append(progress, s)
			pmu.Unlock()
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(call.RemoteSDP) != "answer" {
			t.Fatalf("answer = %q", call.RemoteSDP)
		}
		pmu.Lock()
		if len(progress) != 1 || progress[0] != 180 {
			t.Errorf("progress = %v", progress)
		}
		pmu.Unlock()
		recv(t, b.invites, "ACK at callee")
		if err := call.Bye(context.Background()); err != nil {
			t.Fatal(err)
		}
		recv(t, b.invites, "callee to finish")
	})
}

func TestCalleeHangsUp(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		bg(t, func() {
			call, err := recv(t, b.invites, "INVITE").Answer([]byte("answer"))
			if err != nil {
				t.Error(err)
				return
			}
			closed(t, call.acked, "ACK")
			if err := call.Bye(context.Background()); err != nil {
				t.Error(err)
			}
		})
		call, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		if err != nil {
			t.Fatal(err)
		}
		closed(t, call.Done(), "BYE at caller")
	})
}

// A request that follows the answer on the same flow finds the call there:
// the caller knows the call from the moment it reads the answer.
func TestRequestRightAfterAnswer(t *testing.T) {
	a, b := pair(t, "udp", nil)
	for range 50 {
		bg(t, func() {
			call, err := recv(t, b.invites, "INVITE").Answer([]byte("answer"))
			if err != nil {
				t.Error(err)
				return
			}
			if err := call.Bye(context.Background()); err != nil {
				t.Error(err)
			}
		})
		call, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		if err != nil {
			t.Fatal(err)
		}
		closed(t, call.Done(), "BYE at caller")
	}
}

func TestReject(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		bg(t, func() { recv(t, b.invites, "INVITE").Reject(486, "Busy Here") })
		_, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != 486 {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCancel(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		ctx, cancel := context.WithCancel(context.Background())
		canceled := make(chan struct{})
		bg(t, func() {
			in := recv(t, b.invites, "INVITE")
			in.Ringing()
			closed(t, in.Canceled(), "CANCEL")
			if _, err := in.Answer([]byte("late")); err == nil {
				t.Error("answer after cancel succeeded")
			}
			close(canceled)
		})
		_, err := a.ua.Invite(ctx, "1", "2", []byte("offer"), func(int) { cancel() })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		closed(t, canceled, "callee to see the cancel")
	})
}

// A request that comes another way than over the connection this side
// opened is taken if it proves the trunk's credentials, wherever it is from.
func TestCredentials(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, func(ca, cb *Config) {
			ca.Username, ca.Password = "trunk", "secret"
			cb.Username, cb.Password = "trunk", "secret"
		})
		if err := a.ua.SendMessage(context.Background(), "+8210", "", "+8211", "text/plain;charset=UTF-8", []byte("안녕")); err != nil {
			t.Fatal(err)
		}
		if got := recv(t, b.messages, "MESSAGE"); got != "+8210>+8211:text/plain;charset=UTF-8:안녕" {
			t.Fatalf("message = %q", got)
		}
		// Another one, which does not know the password.
		wrong := a.ua.cfg
		wrong.Password = "wrong"
		wrong.Listen = fmt.Sprintf("127.0.0.1:%d", freePort(t))
		c := newSide(t, wrong)
		err := c.ua.SendMessage(context.Background(), "x", "", "y", "text/plain", []byte("no"))
		var se *StatusError
		if !errors.As(err, &se) || se.Status != 401 {
			t.Fatalf("err = %v", err)
		}
		// The call path answers the same challenge.
		a.ua.cfg.Password = "secret"
		bg(t, func() { recv(t, b.invites, "INVITE").Answer([]byte("answer")) })
		call, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		if err != nil {
			t.Fatal(err)
		}
		call.Bye(context.Background())
	})
}

func TestRefusedWithoutCredentials(t *testing.T) {
	// b has no credentials to ask a request for.
	b := newSide(t, Config{Transport: "udp", Server: "127.0.0.9:5060", Listen: "127.0.0.1:0", Username: "b"})
	a := newSide(t, Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", b.ua.LocalPort()), Username: "a"})
	err := a.ua.SendMessage(context.Background(), "x", "", "y", "text/plain", []byte("hi"))
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("err = %v", err)
	}
}

// registrar is a server that accepts one registration over TCP after a
// digest challenge and then calls the registered contact over the same
// connection.
func registrar(t *testing.T, auth *Authenticator, registered chan<- string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		stream, err := l.Accept()
		if err != nil {
			return
		}
		defer stream.Close()
		r := bufio.NewReader(stream)
		for {
			m, err := Read(r, nil)
			if err != nil {
				return
			}
			switch {
			case m.Method == REGISTER:
				if ok, _ := auth.Verify(m.Fields("Authorization"), REGISTER, m.URI); !ok {
					resp := m.Response(401, "Unauthorized", "r")
					resp.Add("WWW-Authenticate", auth.Challenges(false)[1])
					stream.Write(resp.Marshal())
					continue
				}
				resp := m.Response(200, "OK", "r")
				resp.Add("Contact", m.Get("Contact")+";expires=600")
				stream.Write(resp.Marshal())
				if m.Get("Expires") == "0" {
					continue
				}
				registered <- m.Get("Contact")
				contact, _ := ParseAddr(m.Get("Contact"))
				inv := &Message{Method: INVITE, URI: contact.URI.String(), Body: []byte("offer")}
				inv.Add("Via", "SIP/2.0/TCP 127.0.0.1:5060;branch=z9hG4bKregistrar1")
				inv.Add("From", "<sip:pbx@test>;tag=p1")
				inv.Add("To", "<sip:gw@test>")
				inv.Add("Call-ID", "registrar-call")
				inv.Add("CSeq", "1 INVITE")
				inv.Add("Contact", "<sip:pbx@127.0.0.1:5060;transport=tcp>")
				stream.Write(inv.Marshal())
			case m.Status == 200:
				ack := &Message{Method: ACK, URI: "sip:gw@test"}
				ack.Add("Via", "SIP/2.0/TCP 127.0.0.1:5060;branch=z9hG4bKregistrar2")
				ack.Add("From", m.Get("From"))
				ack.Add("To", m.Get("To"))
				ack.Add("Call-ID", m.Get("Call-ID"))
				ack.Add("CSeq", "1 ACK")
				stream.Write(ack.Marshal())
			case m.Method == BYE:
				stream.Write(m.Response(200, "OK", "").Marshal())
				registered <- "bye:" + m.URI
			}
		}
	}()
	return l
}

func TestRegisterThenCallOverTheSameConnection(t *testing.T) {
	registered := make(chan string, 4)
	l := registrar(t, NewAuthenticator("test", "gw", "secret"), registered)
	states := make(chan bool, 4)
	s := newSide(t, Config{Transport: "tcp", Server: l.Addr().String(), Domain: "test", Username: "gw", Password: "secret",
		Register: true, OnRegistered: func(v bool) { states <- v }})
	contact := recv(t, registered, "REGISTER")
	if !strings.Contains(contact, ";ob>") || !strings.Contains(contact, "reg-id=1") || !strings.Contains(contact, `+sip.instance="<urn:uuid:`) {
		t.Errorf("contact = %s", contact)
	}
	if !recv(t, states, "registered state") {
		t.Fatal("not registered")
	}
	in := recv(t, s.invites, "INVITE over the registered connection")
	call, err := in.Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	closed(t, call.acked, "ACK")
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, registered, "BYE"); got != "bye:sip:pbx@127.0.0.1:5060;transport=tcp" {
		t.Fatalf("BYE went to %q", got)
	}
}

func TestOptionsAndUnknownMethod(t *testing.T) {
	a, b := pair(t, "udp", nil)
	for method, want := range map[string]int{OPTIONS: 200, "PUBLISH": 405} {
		req := &Message{Method: method, URI: "sip:b@test"}
		req.Add("Max-Forwards", "70")
		req.Add("From", "<sip:a@test>;tag=1")
		req.Add("To", "<sip:b@test>")
		req.Add("Call-ID", randomHex(8))
		req.Add("CSeq", "1 "+method)
		seq := uint32(1)
		resp, err := a.ua.roundTrip(context.Background(), req, func() uint32 { seq++; return seq }, nil, nil)
		if err != nil || resp.Status != want || !strings.Contains(resp.Get("Allow"), "MESSAGE") {
			t.Errorf("%s: %+v, %v", method, resp, err)
		}
	}
	_ = b
}

// A request that requires an extension is refused with its name, by
// whatever method.
func TestRequiredExtension(t *testing.T) {
	a, b := pair(t, "udp", nil)
	for _, method := range []string{OPTIONS, INVITE, MESSAGE, "PUBLISH"} {
		req := &Message{Method: method, URI: "sip:b@test"}
		req.Add("Max-Forwards", "70")
		req.Add("From", "<sip:a@test>;tag=1")
		req.Add("To", "<sip:b@test>")
		req.Add("Call-ID", randomHex(8))
		req.Add("CSeq", "1 "+method)
		req.Add("Require", "100rel")
		req.Add("Require", "timer, foo")
		seq := uint32(1)
		resp, err := a.ua.roundTrip(context.Background(), req, func() uint32 { seq++; return seq }, nil, nil)
		if err != nil || resp.Status != 420 || resp.Get("Unsupported") != "100rel, timer, foo" {
			t.Errorf("%s: %+v, %v", method, resp, err)
		}
	}
	select {
	case in := <-b.invites:
		t.Fatalf("the INVITE was offered: %+v", in)
	default:
	}
}

func TestPing(t *testing.T) {
	old := pingInterval
	pingInterval = 20 * time.Millisecond
	t.Cleanup(func() { pingInterval = old }) // after the user agent has closed
	// A peer that counts what it is sent.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pings := make(chan string, 16)
	go func() {
		stream, err := l.Accept()
		if err != nil {
			return
		}
		defer stream.Close()
		r := bufio.NewReader(stream)
		for {
			m, err := Read(r, nil)
			if err != nil {
				return
			}
			pings <- m.Method
			r := m.Response(200, "OK", "x")
			r.Add("Allow", "INVITE, ACK, BYE, CANCEL, OPTIONS")
			stream.Write(r.Marshal())
		}
	}()
	side := newSide(t, Config{Transport: "tcp", Server: l.Addr().String(), Username: "a"})
	if !side.ua.Allows(MESSAGE) {
		t.Fatal("a method is taken as refused before the peer has told")
	}
	// The pings go over one connection, which they keep in use.
	for range 3 {
		if m := recv(t, pings, "OPTIONS"); m != OPTIONS {
			t.Fatalf("got %s", m)
		}
	}
	// Their answers tell what the peer takes.
	if side.ua.Allows(MESSAGE) || !side.ua.Allows(INVITE) {
		t.Fatal("the Allow header was not learned")
	}
}

// A connection that drops during a call is opened again for the next
// request of the call.
func TestByeAfterTheConnectionDropped(t *testing.T) {
	a, b := pair(t, "tcp", nil)
	bg(t, func() { recv(t, b.invites, "INVITE").Answer([]byte("answer")) })
	call, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
	if err != nil {
		t.Fatal(err)
	}
	a.ua.flowMu.Lock()
	a.ua.out.stream.Close()
	a.ua.flowMu.Unlock()
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A peer that refuses a method tells what it takes, and that is learned.
func TestRefusedMethodIsLearned(t *testing.T) {
	portA, portB := freePort(t), freePort(t)
	// b takes calls only.
	b, err := New(Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", portA), Listen: fmt.Sprintf("127.0.0.1:%d", portB), Username: "line", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	a := newSide(t, Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", portB), Listen: fmt.Sprintf("127.0.0.1:%d", portA), Username: "line", Password: "secret"})
	err = a.ua.SendMessage(context.Background(), "x", "", "y", "text/plain", []byte("hi"))
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 405 {
		t.Fatalf("err = %v", err)
	}
	if a.ua.Allows(MESSAGE) || !a.ua.Allows(INVITE) {
		t.Fatal("the refusal was not learned")
	}
}

// certificate makes a certificate for 127.0.0.1, and returns the
// configuration that serves it and the one that trusts it.
func certificate(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, &tls.Config{RootCAs: pool}
}

// rawPeer is a UDP socket that plays the other side by hand.
type rawPeer struct {
	t    *testing.T
	conn *net.UDPConn
}

func newRawPeer(t *testing.T) *rawPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &rawPeer{t, conn}
}

func (p *rawPeer) port() int { return p.conn.LocalAddr().(*net.UDPAddr).Port }

// next returns the next message that arrives within d, and where it came
// from; nil if none does. The requests that ask whether the peer answers
// are passed over.
func (p *rawPeer) next(d time.Duration) (*Message, *net.UDPAddr) {
	buf := make([]byte, 4096)
	p.conn.SetReadDeadline(time.Now().Add(d))
	for {
		n, from, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			return nil, nil
		}
		m, err := Parse(buf[:n])
		if err != nil {
			p.t.Fatalf("%v: %q", err, buf[:n])
		}
		if m.Method != OPTIONS {
			return m, from
		}
	}
}

// The response that refuses an INVITE over UDP is sent again until its ACK
// arrives (RFC 3261 section 17.2.1).
func TestRefusalIsRepeatedUntilAcknowledged(t *testing.T) {
	b := newSide(t, Config{Transport: "udp", Server: "127.0.0.9:5060", Listen: "127.0.0.1:0", Username: "b"})
	p := newRawPeer(t)
	to := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: b.ua.LocalPort()}
	invite := &Message{Method: INVITE, URI: "sip:b@127.0.0.1"}
	invite.Add("Via", fmt.Sprintf("SIP/2.0/UDP 127.0.0.1:%d;branch=z9hG4bKrefused", p.port()))
	invite.Add("Max-Forwards", "70")
	invite.Add("From", "<sip:a@test>;tag=1")
	invite.Add("To", "<sip:b@test>")
	invite.Add("Call-ID", "refused")
	invite.Add("CSeq", "1 INVITE")
	invite.Add("Contact", fmt.Sprintf("<sip:a@127.0.0.1:%d>", p.port()))
	p.conn.WriteToUDP(invite.Marshal(), to)
	var refusal *Message
	for range 2 {
		m, _ := p.next(2 * timerT1)
		if m == nil || m.Status != 403 {
			t.Fatalf("got %+v", m)
		}
		refusal = m
	}
	ack := &Message{Method: ACK, URI: invite.URI}
	for _, h := range []string{"Via", "Max-Forwards", "From", "Call-ID"} {
		ack.Add(h, invite.Get(h))
	}
	ack.Add("To", refusal.Get("To"))
	ack.Add("CSeq", "1 ACK")
	p.conn.WriteToUDP(ack.Marshal(), to)
	if m, _ := p.next(3 * timerT1); m != nil {
		t.Fatalf("repeated after the ACK: %+v", m)
	}
}

// Each 2xx to an INVITE gets its ACK, the one that comes again because the
// first ACK was lost too (RFC 3261 section 13.2.2.4).
func TestEachSuccessIsAcknowledged(t *testing.T) {
	p := newRawPeer(t)
	a := newSide(t, Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", p.port()), Username: "a"})
	done := make(chan error, 1)
	go func() {
		_, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		done <- err
	}()
	invite, from := p.next(2 * time.Second)
	if invite == nil || invite.Method != INVITE {
		t.Fatalf("got %+v", invite)
	}
	ok := invite.Response(200, "OK", "peer")
	ok.Add("Contact", fmt.Sprintf("<sip:2@127.0.0.1:%d>", p.port()))
	ok.Body = []byte("answer")
	// Each copy of the 2xx gets the same ACK: one request, sent again.
	var first string
	for i := range 2 {
		p.conn.WriteToUDP(ok.Marshal(), from)
		m, _ := p.next(2 * time.Second)
		if m == nil || m.Method != ACK {
			t.Fatalf("the 2xx number %d got %+v", i+1, m)
		}
		if i == 0 {
			first = string(m.Marshal())
		} else if got := string(m.Marshal()); got != first {
			t.Fatalf("the ACK changed:\n%s\n%s", first, got)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The connections others open are kept up to a number: one more closes the
// one that was silent the longest, and those that speak stay.
func TestAcceptedConnectionsAreBounded(t *testing.T) {
	b := newSide(t, Config{Transport: "tcp", Server: "127.0.0.9:5060", Listen: "127.0.0.1:0", Username: "b"})
	addr := fmt.Sprintf("127.0.0.1:%d", b.ua.LocalPort())
	open := func() net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	closed := func(c net.Conn) bool {
		c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err := c.Read(make([]byte, 1))
		return errors.Is(err, io.EOF)
	}
	first, second := open(), open()
	// The first speaks, so the second is the one that was silent longest.
	options := &Message{Method: OPTIONS, URI: "sip:b@test"}
	options.Add("Via", "SIP/2.0/TCP 127.0.0.1:9;branch=z9hG4bKbound")
	options.Add("Max-Forwards", "70")
	options.Add("From", "<sip:a@test>;tag=1")
	options.Add("To", "<sip:b@test>")
	options.Add("Call-ID", "bound")
	options.Add("CSeq", "1 OPTIONS")
	time.Sleep(10 * time.Millisecond)
	first.Write(options.Marshal())
	if _, err := Read(bufio.NewReader(first), func() {}); err != nil {
		t.Fatal(err)
	}
	for range maxAccepted - 1 {
		open()
	}
	if !closed(second) {
		t.Fatal("the connection that was silent the longest stays")
	}
	if closed(first) {
		t.Fatal("a connection that spoke was closed")
	}
}

// A re-INVITE that describes the session as it is, or leaves that to this
// side, gets this side's description. One that would change the session is
// refused, and the call goes on (RFC 3261 section 14.2).
func TestReInvite(t *testing.T) {
	eachTransport(t, func(t *testing.T, tr string) {
		a, b := pair(t, tr, nil)
		bg(t, func() {
			in := recv(t, b.invites, "INVITE")
			if _, err := in.Answer([]byte("answer")); err != nil {
				t.Error(err)
			}
		})
		call, err := a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
		if err != nil {
			t.Fatal(err)
		}
		again := func(body string) *Message {
			t.Helper()
			seq := call.nextSeq()
			req := call.request(INVITE, seq)
			req.Add("Contact", "<sip:1@127.0.0.1>")
			if body != "" {
				req.Add("Content-Type", "application/sdp")
				req.Body = []byte(body)
			}
			resp, err := a.ua.roundTrip(context.Background(), req, call.nextSeq, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ack := call.request(ACK, seq)
			a.ua.send(context.Background(), ack, "")
			return resp
		}
		for _, same := range []string{"offer", ""} {
			if resp := again(same); resp.Status != 200 || string(resp.Body) != "answer" {
				t.Fatalf("%q: %d %q", same, resp.Status, resp.Body)
			}
		}
		if resp := again("another offer"); resp.Status != 488 {
			t.Fatalf("a change: %d", resp.Status)
		}
		select {
		case <-call.Done():
			t.Fatal("the call ended")
		default:
		}
		if err := call.Bye(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// An INVITE that does not say where its sender is reached is refused.
func TestInviteWithoutContact(t *testing.T) {
	b := newSide(t, Config{Transport: "udp", Server: "127.0.0.9:5060", Listen: "127.0.0.1:0", Username: "line", Password: "secret"})
	a := newSide(t, Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", b.ua.LocalPort()), Username: "line", Password: "secret"})
	req := &Message{Method: INVITE, URI: "sip:2@test"}
	req.Add("Max-Forwards", "70")
	req.Add("From", "<sip:1@test>;tag=1")
	req.Add("To", "<sip:2@test>")
	req.Add("Call-ID", randomHex(8))
	req.Add("CSeq", "1 INVITE")
	seq := uint32(1)
	resp, err := a.ua.roundTrip(context.Background(), req, func() uint32 { seq++; return seq }, nil, nil)
	if err != nil || resp.Status != 400 {
		t.Fatalf("%+v, %v", resp, err)
	}
}

// A sender without an address is the anonymous one, under its name if it
// has one; a URI names the transport.
func TestFromAndTransport(t *testing.T) {
	ua, err := New(Config{Transport: "tls", Server: "127.0.0.1:5061", Domain: "example.com", Username: "line"})
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[[2]string]string{
		{"+821012345678", ""}:     "<sip:+821012345678@example.com>",
		{"", ""}:                  `"Anonymous" <sip:anonymous@anonymous.invalid>`,
		{"", "A \"B\"\r\nVia: x"}: `"A \"B\"Via: x" <sip:anonymous@anonymous.invalid>`,
	} {
		if got := ua.from(in[0], in[1]); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
	if got := ua.requestURI("1"); got != "sip:1@example.com;transport=tls" {
		t.Fatal(got)
	}
}

// The refusal of a request tells of its own method only.
func TestRefusalIsOfItsMethod(t *testing.T) {
	ua, err := New(Config{Transport: "udp", Server: "127.0.0.1:5060", Username: "line"})
	if err != nil {
		t.Fatal(err)
	}
	refused := &Message{Status: 405}
	if ua.learn(MESSAGE, refused, false); !ua.Allows(MESSAGE) {
		t.Fatal("the refusal of another method was taken for this one's")
	}
	if ua.learn(MESSAGE, refused, true); ua.Allows(MESSAGE) {
		t.Fatal("the refusal was not learned")
	}
	allowing := &Message{Status: 405}
	allowing.Add("Allow", "INVITE, MESSAGE")
	if ua.learn(MESSAGE, allowing, false); !ua.Allows(MESSAGE) {
		t.Fatal("what the peer allows was not learned")
	}
}

// Of the addresses a SRV lookup gives, the next is tried when one does not
// take the connection or does not answer (RFC 3263 section 4.3).
func TestNextServerAddress(t *testing.T) {
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := uint16(dead.Addr().(*net.TCPAddr).Port)
	dead.Close()
	real := lookupSRV
	defer func() { lookupSRV = real }()
	var live uint16
	lookupSRV = func(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
		if service != "sip" || name != "trunk.test" {
			return "", nil, errors.New("no such service")
		}
		return "", []*net.SRV{{Target: "localhost.", Port: gone}, {Target: "localhost.", Port: live}}, nil
	}
	for _, tr := range []string{"tcp", "udp"} {
		t.Run(tr, func(t *testing.T) {
			b := newSide(t, Config{Transport: tr, Server: "127.0.0.9:5060", Listen: "127.0.0.1:0", Username: "line", Password: "secret"})
			live = uint16(b.ua.LocalPort())
			ua, err := New(Config{Transport: tr, Server: "trunk.test", Username: "line", Password: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			defer ua.Close()
			if got := ua.resolve(context.Background()); len(got) != 2 || got[1] != fmt.Sprintf("localhost:%d", live) {
				t.Fatalf("%q", got)
			}
			c, err := ua.flow(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tr == "udp" {
				// The first address did not answer.
				ua.unanswered.Add(1)
				if c, err = ua.flow(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if _, port := c.remote(); port != int(live) {
				t.Fatalf("connected to port %d, want %d", port, live)
			}
		})
	}
}
