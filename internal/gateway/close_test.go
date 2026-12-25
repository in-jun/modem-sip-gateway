package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// sender is a modem that lets the test hold each message it is to send.
type sender struct {
	*fakeModem
	asked  chan struct{}
	result chan error
}

func (s *sender) SendMessage(ctx context.Context, _ string, _ int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.asked <- struct{}{}
	return 1, <-s.result
}

// serveSender has the gateway serve a sender in place of the rig's modem,
// until the function that is returned is called.
func (r *rig) serveSender() (*sender, func()) {
	s := &sender{newFakeModem(), make(chan struct{}, 8), make(chan error, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	go func() { r.served <- r.gw.Serve(ctx, s) }()
	return s, cancel
}

// A long text of which a part is out is sent whole, though the gateway is to
// end: the recipient could do nothing with a piece.
func TestLongTextIsSentWholeAtAStop(t *testing.T) {
	r := newRig(t, false)
	r.stop()
	within(t, r.served, "Serve to return")
	s, stop := r.serveSender()
	outcome := make(chan error, 1)
	if err := r.gw.SendText("0101", strings.Repeat("a", 400), false, func(_ string, err error) { outcome <- err }); err != nil {
		t.Fatal(err)
	}
	within(t, s.asked, "the first part")
	stop()
	for range 3 {
		s.result <- nil
	}
	if err := within(t, outcome, "the outcome"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.asked); n != 2 {
		t.Errorf("%d parts followed the first, want 2", n)
	}
}

// When the port goes, the text under way fails; the ones behind it are for
// the modem that is served next.
func TestQueuedTextsOutliveThePort(t *testing.T) {
	r := newRig(t, false)
	r.stop()
	within(t, r.served, "Serve to return")
	outcome := make(chan error, 3)
	for range 3 {
		if err := r.gw.SendText("0101", "x", false, func(_ string, err error) { outcome <- err }); err != nil {
			t.Fatal(err)
		}
	}
	s, stop := r.serveSender()
	s.result <- at.ErrClosed
	if err := within(t, outcome, "the first outcome"); err == nil {
		t.Fatal("a text was sent over a port that was gone")
	}
	time.Sleep(100 * time.Millisecond)
	if len(outcome) > 0 {
		t.Fatal("a text behind it failed too")
	}
	stop()
	within(t, r.served, "Serve to return")
	s, _ = r.serveSender()
	s.result <- nil
	s.result <- nil
	for range 2 {
		if err := within(t, outcome, "the outcome with the next modem"); err != nil {
			t.Fatal(err)
		}
	}
}

// A text that is still queued when the gateway ends has an outcome.
func TestQueuedTextAtClose(t *testing.T) {
	gw, err := New(Config{Number: "+821000000000", TrunkPrefix: "0"}, sip.Config{Transport: "udp", Server: "127.0.0.1:9", Listen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	outcome := make(chan error, 1)
	// No modem is there, and the text is taken.
	if err := gw.SendText("0101", "x", false, func(_ string, err error) { outcome <- err }); err != nil {
		t.Skip(err)
	}
	gw.Close()
	select {
	case <-outcome:
	case <-time.After(time.Second):
		t.Fatal("the text is gone and nobody was told")
	}
}
