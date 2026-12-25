package gateway

import (
	"bufio"
	"net"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/sdp"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// trunkByHand is the trunk's server over TCP. It answers OPTIONS and hands
// every other message on.
type trunkByHand struct {
	t    *testing.T
	conn net.Conn
	got  chan *sip.Message
}

// newTrunkByHand returns it with a gateway that has connected to it.
func newTrunkByHand(t *testing.T, secure bool) (*rig, *trunkByHand) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	conns := make(chan net.Conn, 1)
	p := &trunkByHand{t: t, got: make(chan *sip.Message, 64)}
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conns <- conn
		for r := bufio.NewReader(conn); ; {
			m, err := sip.Read(r, nil)
			if err != nil {
				return
			}
			if m.Method == sip.OPTIONS || m.Method == sip.BYE {
				conn.Write(m.Response(200, "OK", "").Marshal())
			}
			if m.Method != sip.OPTIONS {
				p.got <- m
			}
		}
	}()
	r := newRigTo(t, secure, l.Addr().String())
	p.conn = within(t, conns, "the gateway to connect")
	return r, p
}

func (p *trunkByHand) request(method, branch, to string, seq string, body []byte) {
	m := &sip.Message{Method: method, URI: "sip:0101@test", Body: body}
	m.Add("Via", "SIP/2.0/TCP 127.0.0.1;branch=z9hG4bK"+branch)
	m.Add("Max-Forwards", "70")
	m.Add("From", "<sip:peer@test>;tag=p")
	m.Add("To", to)
	m.Add("Call-ID", "no-offer")
	m.Add("CSeq", seq+" "+method)
	m.Add("Contact", "<sip:peer@127.0.0.1:9>")
	if body != nil {
		m.Add("Content-Type", "application/sdp")
	}
	p.conn.Write(m.Marshal())
}

// status returns the next response with the status.
func (p *trunkByHand) status(want int) *sip.Message {
	p.t.Helper()
	for {
		if m := within(p.t, p.got, "a response"); m.Status == want {
			return m
		} else if m.Status >= 300 {
			p.t.Fatalf("got %d, want %d", m.Status, want)
		}
	}
}

// offered calls the modem without an offer and returns the 200 with the one
// the gateway makes.
func (p *trunkByHand) offered(r *rig) *sip.Message {
	p.t.Helper()
	p.request(sip.INVITE, "invite", "<sip:0101@test>", "1", nil)
	r.modem.expect(p.t, "dial 0101")
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	return p.status(200)
}

// bye waits for the gateway's BYE.
func (p *trunkByHand) bye() {
	p.t.Helper()
	for within(p.t, p.got, "BYE").Method != sip.BYE {
	}
}

// A caller that sends no offer gets one in the 200 and answers it in the ACK
// (RFC 3261 section 13.2.1).
func testCallWithoutOffer(t *testing.T, secure bool) {
	r, p := newTrunkByHand(t, secure)
	ok := p.offered(r)
	if ok.Get("Content-Type") != "application/sdp" {
		t.Fatalf("Content-Type = %q", ok.Get("Content-Type"))
	}
	s, err := sdp.Parse(ok.Body)
	if err != nil {
		t.Fatal(err)
	}
	if a := s.Audio(); a == nil || len(a.Formats) != 3 || (len(a.Crypto) == 1) != secure {
		t.Fatalf("offer:\n%s", ok.Body)
	}
	select {
	case <-r.audio:
		t.Fatal("the audio runs before the answer")
	case <-time.After(100 * time.Millisecond):
	}
	med, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	answer, err := med.accept(ok.Body, "127.0.0.1", secure)
	if err != nil {
		t.Fatal(err)
	}
	p.request(sip.ACK, "ack", ok.Get("To"), "1", answer)
	peer := &peerMedia{med: med}
	peer.start()
	defer peer.close()
	line := within(t, r.audio, "audio to open")
	eventually(t, "audio both ways", func() bool { return line.hears(-4700) && peer.audio.hears(8700) })
	// The answer again, as a session refresh has it, changes nothing.
	p.request(sip.INVITE, "refresh", ok.Get("To"), "2", answer)
	p.status(200)
	p.request(sip.ACK, "refreshed", ok.Get("To"), "2", nil)
	p.request(sip.BYE, "bye", ok.Get("To"), "3", nil)
	p.status(200)
	r.modem.expect(t, "hangup")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
}

func TestCallWithoutOffer(t *testing.T)          { testCallWithoutOffer(t, false) }
func TestCallWithoutOfferEncrypted(t *testing.T) { testCallWithoutOffer(t, true) }

// An ACK without an answer, or with one that is of no use, ends the call at
// both sides.
func TestNoAnswerToTheOffer(t *testing.T) {
	const head = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n"
	for _, c := range []struct {
		name   string
		secure bool
		answer []byte
	}{
		{"none", false, nil},
		{"not a description", false, []byte("hello")},
		{"stream refused", false, []byte(head + "m=audio 0 RTP/AVP 0\r\n")},
		{"other codec", false, []byte(head + "m=audio 4000 RTP/AVP 18\r\n")},
		{"not encrypted", true, []byte(head + "m=audio 4000 RTP/AVP 0\r\n")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, p := newTrunkByHand(t, c.secure)
			ok := p.offered(r)
			p.request(sip.ACK, "ack", ok.Get("To"), "1", c.answer)
			p.bye()
			r.modem.expect(t, "hangup")
			eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
		})
	}
}

// The far end hangs up before the trunk has answered the offer. The BYE waits
// for the ACK (RFC 3261 section 15).
func TestHangupBeforeTheAnswer(t *testing.T) {
	r, p := newTrunkByHand(t, false)
	ok := p.offered(r)
	r.modem.set()
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	select {
	case m := <-p.got:
		if m.Method == sip.BYE {
			t.Fatal("BYE before the ACK")
		}
	default:
	}
	p.request(sip.ACK, "ack", ok.Get("To"), "1", nil)
	p.bye()
}
