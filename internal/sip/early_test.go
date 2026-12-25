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
