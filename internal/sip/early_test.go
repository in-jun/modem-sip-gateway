package sip

import (
	"context"
	"testing"
	"time"
)

// inviteByHand sends an INVITE from a, without the ACK that its answer
// would get. It returns what gives the transaction once a 2xx has come.
func inviteByHand(t *testing.T, a *side) func() *clientTx {
	req := &Message{Method: INVITE, URI: a.ua.requestURI("2"), Body: []byte("offer")}
	req.Add("Max-Forwards", "70")
	req.Add("From", "<sip:1@test>;tag=1")
	req.Add("To", "<sip:2@test>")
	req.Add("Call-ID", randomHex(8))
	req.Add("CSeq", "1 INVITE")
	req.Add("Contact", "")
	req.Add("Content-Type", "application/sdp")
	answered := make(chan *clientTx, 1)
	bg(t, func() {
		var last *clientTx
		seq := uint32(1)
		resp, err := a.ua.roundTrip(context.Background(), req, func() uint32 { seq++; return seq }, func(tx *clientTx) { last = tx }, nil)
		if err != nil || resp.Status != 200 {
			t.Errorf("%+v, %v", resp, err)
		}
		answered <- last
	})
	return func() *clientTx { t.Helper(); return recv(t, answered, "the answer") }
}

// A caller may end a call that rings with BYE as well as with CANCEL (RFC
// 3261 section 15): the called side must stop ringing.
func TestByeWhileRinging(t *testing.T) {
	a, b := pair(t, "tcp", nil)
	bg(t, func() { a.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil) })
	in := recv(t, b.invites, "INVITE")
	in.Ringing()
	time.Sleep(50 * time.Millisecond)
	bye := &Message{Method: BYE, URI: a.ua.requestURI("2")}
	bye.Add("Max-Forwards", "70")
	bye.Add("From", in.Request.Get("From"))
	bye.Add("To", in.Request.Get("To")+";tag="+in.toTag)
	bye.Add("Call-ID", in.Request.Get("Call-ID"))
	bye.Add("CSeq", "9 BYE")
	seq := uint32(9)
	resp, err := a.ua.roundTrip(context.Background(), bye, func() uint32 { seq++; return seq }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Reject(480, "")
	select {
	case <-in.Canceled():
	case <-time.After(time.Second):
		t.Fatalf("BYE got %d and the call rings on", resp.Status)
	}
}

// An answer that nobody acknowledges is no call: it ends, so that what was
// dialed for it is hung up (RFC 3261 section 13.3.1.4).
func TestAnswerWithoutACK(t *testing.T) {
	set(t, &timerTimeout, 700*time.Millisecond)
	a, b := pair(t, "udp", nil)
	answered := inviteByHand(t, a)
	in := recv(t, b.invites, "INVITE")
	call, err := in.Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	answered()
	closed(t, call.Done(), "the end of the call")
}

// The CANCEL of a call that is answered already changes nothing.
func TestCancelAfterAnswer(t *testing.T) {
	a, b := pair(t, "udp", nil)
	answered := inviteByHand(t, a)
	in := recv(t, b.invites, "INVITE")
	call, err := in.Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	answered().sendCancel()
	select {
	case <-in.Canceled():
		t.Fatal("canceled")
	case <-call.Done():
		t.Fatal("ended")
	case <-time.After(300 * time.Millisecond):
	}
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The called side says BYE once it has the ACK, not before (RFC 3261 section
// 15). An ACK to the side that called means nothing.
func TestByeWaitsForACK(t *testing.T) {
	p := newStreamServer(t)
	s := newSide(t, Config{Transport: "tcp", Server: p.addr, Username: "a"})
	p.send(request(INVITE, "z9hG4bKwait", "<sip:1@test>;tag=p", "<sip:2@test>", "wait", 1))
	call, err := recv(t, s.invites, "INVITE").Answer([]byte("answer"))
	if err != nil {
		t.Fatal(err)
	}
	ok := p.status(200, 2*time.Second)
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
	for wait := time.After(300 * time.Millisecond); ; {
		select {
		case m := <-p.got:
			if m.Method == BYE {
				t.Fatal("BYE before the ACK")
			}
			continue
		case <-wait:
		}
		break
	}
	p.send(request(ACK, "z9hG4bKwait2", ok.Get("From"), ok.Get("To"), "wait", 1))
	for {
		if m := recv(t, p.got, "BYE"); m.Method == BYE {
			p.send(m.Response(200, "OK", ""))
			break
		}
	}
	closed(t, call.Done(), "the end of the call")

	go s.ua.Invite(context.Background(), "1", "2", []byte("offer"), nil)
	var inv *Message
	for inv == nil || inv.Method != INVITE {
		inv = recv(t, p.got, "INVITE")
	}
	answer := inv.Response(200, "OK", "x")
	answer.Add("Contact", "<sip:2@127.0.0.1:9>")
	p.send(answer)
	for recv(t, p.got, "ACK").Method != ACK {
	}
	p.send(request(ACK, "z9hG4bKstray", answer.Get("To"), answer.Get("From"), inv.Get("Call-ID"), 1))
	p.send(request(BYE, "z9hG4bKend", answer.Get("To"), answer.Get("From"), inv.Get("Call-ID"), 2))
	for recv(t, p.got, "the answer to BYE").Status != 200 {
	}
}
