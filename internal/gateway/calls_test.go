package gateway

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// lineModem keeps its calls as a network would: dialing adds a call to those
// there are, and hanging up ends them only if the modem does as it is told.
type lineModem struct {
	*fakeModem
	mu      sync.Mutex
	port    chan struct{} // if not nil, a command to dial waits for it, as for a port in use
	refuse  int           // how many times hanging up is refused
	lingers bool          // the calls stay in the list after hanging up
	slow    bool          // a dialed call is not listed at once
}

func (l *lineModem) Dial(ctx context.Context, number string) error {
	l.mu.Lock()
	port, slow := l.port, l.slow
	l.mu.Unlock()
	if port != nil {
		select {
		case <-port:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !slow {
		l.fakeModem.mu.Lock()
		l.calls = append(l.calls, modem.Call{Index: len(l.calls) + 1, Outgoing: true, State: modem.Dialing, Number: number})
		l.fakeModem.mu.Unlock()
	}
	l.commands <- "dial " + number
	return nil
}

func (l *lineModem) Hangup(ctx context.Context) error {
	l.mu.Lock()
	refuse, lingers := l.refuse > 0, l.lingers
	if refuse {
		l.refuse--
	}
	l.mu.Unlock()
	switch {
	case refuse:
		l.commands <- "hangup"
		return &at.Error{Command: "AT+CHUP", Result: "ERROR"}
	case lingers:
		l.commands <- "hangup"
		return nil
	}
	return l.fakeModem.Hangup(ctx)
}

func (l *lineModem) list() []modem.Call {
	calls, _ := l.Calls(context.Background())
	return calls
}

// serveLine has the gateway serve a lineModem in place of the rig's own.
func (r *rig) serveLine(calls ...modem.Call) *lineModem {
	r.t.Helper()
	r.stop()
	within(r.t, r.served, "Serve to return")
	l := &lineModem{fakeModem: newFakeModem()}
	l.calls = calls
	ctx, cancel := context.WithCancel(context.Background())
	go func() { r.served <- r.gw.Serve(ctx, l) }()
	r.t.Cleanup(cancel)
	eventually(r.t, "the gateway to serve the modem", func() bool {
		r.gw.mu.Lock()
		defer r.gw.mu.Unlock()
		return r.gw.modem != nil
	})
	return l
}

func (r *rig) free() bool { return r.gw.current() == nil }

// A call the gateway knows nothing of, such as one that was up when the port
// or the service failed, is ended: it would cost money for ever.
func TestCallLeftAtTheModem(t *testing.T) {
	for name, left := range map[string]modem.Call{
		"active outgoing": {Index: 1, Outgoing: true, State: modem.Active, Number: "0101"},
		"dialing":         {Index: 1, Outgoing: true, State: modem.Dialing, Number: "0101"},
		"active incoming": {Index: 1, State: modem.Active, Number: "0101"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			l := r.serveLine(left)
			l.expect(t, "hangup")
		})
	}
}

// The same from its beginning: the port fails while a call is up.
func TestPortFailsDuringOutboundCall(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	med, calls, _, _, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	l.expect(t, "dial 0101")
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	within(t, calls, "200")
	within(t, r.audio, "audio to open")
	l.mu.Lock()
	l.lingers = true // the command does not get through a failed port
	l.mu.Unlock()
	l.fail(at.ErrTimeout)
	if err := within(t, r.served, "Serve to return"); !errors.Is(err, at.ErrTimeout) {
		t.Fatalf("Serve = %v", err)
	}
	l.expect(t, "hangup")
	r.served <- nil // for serveLine
	// The port is opened again. The network still has the call.
	again := r.serveLine(l.calls...)
	again.expect(t, "hangup")
}

// A call left at the modem is not taken for the one that is dialed: the
// trunk must not be told that the far end has answered.
func TestLeftCallIsNotTheDialedOne(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine(modem.Call{Index: 1, Outgoing: true, State: modem.Active, Number: "0101"})
	l.mu.Lock()
	l.lingers = true
	l.mu.Unlock()
	med, calls, _, _, cancel := r.offer("0102", false)
	defer cancel()
	defer med.close()
	eventually(t, "the number to be dialed or the call refused", func() bool { return len(l.list()) != 1 || len(l.commands) > 0 })
	l.events <- modem.Event{Kind: modem.CallsChanged} // as the modem tells of each change
	select {
	case <-calls:
		t.Fatalf("answered while the modem has %+v", l.list())
	case <-time.After(3 * time.Second):
	}
}

// The same for a call the gateway has not seen yet when the trunk calls.
func TestUnseenCallIsNotTheDialedOne(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	l.fakeModem.mu.Lock()
	l.calls = []modem.Call{{Index: 1, Outgoing: true, State: modem.Active, Number: "0101"}}
	l.fakeModem.mu.Unlock()
	med, calls, _, _, cancel := r.offer("0102", false)
	defer cancel()
	defer med.close()
	l.expect(t, "hangup")
	select {
	case <-calls:
		t.Fatal("answered for the call that was left")
	default:
	}
}

// A modem that refuses to hang up is told again.
func TestHangupIsRepeated(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	l.mu.Lock()
	l.refuse = 1
	l.mu.Unlock()
	med, _, _, _, cancel := r.offer("0101", false)
	defer med.close()
	l.expect(t, "dial 0101")
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Alerting})
	cancel()
	l.expect(t, "hangup")
	select {
	case <-l.commands:
	case <-time.After(25 * time.Second):
		t.Fatalf("no second hangup; line free: %v, the modem has %+v", r.free(), l.list())
	}
}

// While a call is ending the modem cannot tell its calls for a moment. The
// line is not free before it can.
func TestLineIsBusyWhileCallsAreUnknown(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	l.mu.Lock()
	l.lingers = true
	l.mu.Unlock()
	med, _, _, _, cancel := r.offer("0101", false)
	defer med.close()
	l.expect(t, "dial 0101")
	l.fail(modem.ErrCallsUnknown)
	cancel()
	l.expect(t, "hangup")
	for end := time.Now().Add(3 * callPoll); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if r.free() {
			t.Fatalf("the line is free while the modem has %+v", l.calls)
		}
	}
	l.fail(nil)
	l.set()
	eventually(t, "the line to be free", r.free)
}

// The far end ends the first call while a second caller waits: the second
// one rings on and is offered to the trunk.
func TestWaitingCallerIsNotHungUp(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	med, calls, _, _, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	l.expect(t, "dial 0101")
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	within(t, calls, "200")
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active}, modem.Call{Index: 2, State: modem.Waiting, Number: "0102"})
	time.Sleep(100 * time.Millisecond)
	l.set(modem.Call{Index: 2, State: modem.Incoming, Number: "0102"})
	select {
	case in := <-r.invites:
		in.Reject(486, "Busy Here")
	case c := <-l.commands:
		t.Fatalf("the modem got %q while 0102 was calling", c)
	case <-time.After(10 * time.Second):
		t.Fatal("no INVITE for the second caller")
	}
}

// A caller that gives up while the trunk's queue of texts keeps the port
// busy: the number is not called afterwards.
func TestCanceledBeforeDialing(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	port := make(chan struct{})
	l.mu.Lock()
	l.port = port
	l.mu.Unlock()
	med, _, errs, _, cancel := r.offer("0101", false)
	defer med.close()
	eventually(t, "the line to be taken", func() bool { return !r.free() })
	time.Sleep(200 * time.Millisecond) // for the 100 that lets the caller cancel
	cancel()
	within(t, errs, "the canceled call")
	time.Sleep(200 * time.Millisecond)
	close(port)
	select {
	case c := <-l.commands:
		if c != "hangup" {
			t.Fatalf("after the CANCEL the modem got %q", c)
		}
	case <-time.After(5 * time.Second):
	}
}

// A status report that waits for the one that handles messages does not
// keep the line from its calls.
func TestStatusReportDoesNotHoldCalls(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	r := newRigWith(t, false, func(_ *sip.Config, c *Config) {
		c.Deliver = func(ctx context.Context, _ Message) error {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		}
	})
	defer close(release)
	r.modem.store("07912374151616F6040B911010325476F80000622102510400000568656C6C6F")
	within(t, entered, "the delivery")
	r.modem.events <- modem.Event{Kind: modem.StatusReported, PDU: "00"}
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	within(t, r.invites, "INVITE while a message is being delivered").Reject(486, "Busy Here")
}

// The number of a call that ended is given to a caller that comes in before
// the list is read again: that one is not the call that was dialed.
func TestNumberOfAnEndedCallIsReused(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	med, calls, _, _, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	l.expect(t, "dial 0101")
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	call := within(t, calls, "200")
	l.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0102"})
	within(t, call.Done(), "BYE for the call that ended")
}

// The dialed number rings, the caller cancels at the moment of the answer:
// whichever comes first, the modem is hung up and the line is free.
func TestCancelCrossesAnswer(t *testing.T) {
	r := newRig(t, false)
	for i := range 6 {
		med, calls, errs, progress, cancel := r.offer("0101", false)
		r.modem.expect(t, "dial 0101")
		r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Alerting})
		within(t, progress, "180")
		if i%2 == 0 {
			go cancel()
			r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
		} else {
			go r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
			cancel()
		}
		select {
		case c := <-calls:
			c.Bye(context.Background())
		case <-errs:
		case <-time.After(5 * time.Second):
			t.Fatal("neither answered nor canceled")
		}
		r.modem.expect(t, "hangup")
		eventually(t, "the line to be free", r.free)
		cancel()
		med.close()
		for len(r.audio) > 0 {
			<-r.audio
		}
	}
}

// The modem fails while the far end rings: the trunk is refused with 503 and
// the statuses tell of a call that failed.
func TestModemFailsWhileRinging(t *testing.T) {
	var mu sync.Mutex
	var statuses []string
	r := newRigWith(t, false, func(_ *sip.Config, c *Config) {
		c.OnCall = func(i CallInfo) { mu.Lock(); statuses = append(statuses, i.Direction+" "+i.Status); mu.Unlock() }
	})
	med, _, errs, progress, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	r.modem.expect(t, "dial 0101")
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Alerting})
	within(t, progress, "180")
	r.modem.fail(at.ErrTimeout)
	if s := statusOf(t, errs); s != 503 {
		t.Fatalf("status = %d", s)
	}
	within(t, r.served, "Serve to return")
	r.served <- nil
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"outbound initiated", "outbound ringing", "outbound failed"}; !slices.Equal(statuses, want) {
		t.Fatalf("statuses = %q", statuses)
	}
}

// Another caller rings while a number is being dialed: the dialed call goes
// on, by its own state.
func TestGlare(t *testing.T) {
	r := newRig(t, false)
	med, calls, _, progress, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	r.modem.expect(t, "dial 0101")
	other := modem.Call{Index: 1, State: modem.Waiting, Number: "0102"}
	r.modem.set(other, modem.Call{Index: 2, Outgoing: true, State: modem.Alerting})
	within(t, progress, "180")
	r.modem.set(other, modem.Call{Index: 2, Outgoing: true, State: modem.Active})
	call := within(t, calls, "200")
	r.modem.set(other)
	within(t, call.Done(), "BYE")
}

// A digit the trunk sends goes to the far end of a dialed call, and one from
// the far end to the trunk.
func TestKeysOnOutboundCall(t *testing.T) {
	r := newRig(t, false)
	med, calls, _, _, cancel := r.offer("0101", false)
	defer cancel()
	r.modem.expect(t, "dial 0101")
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	call := within(t, calls, "200")
	if err := med.apply(call.RemoteSDP, false); err != nil {
		t.Fatal(err)
	}
	peer := &peerMedia{med: med}
	peer.start()
	defer peer.close()
	line := within(t, r.audio, "audio to open")
	eventually(t, "audio both ways", func() bool { return line.hears(-4700) && peer.audio.hears(8700) })
	peer.audio.press('7')
	r.modem.expect(t, "tone 7")
	line.press('5')
	if d := within(t, peer.heard, "digit at the peer"); d != '5' {
		t.Fatalf("digit = %q", d)
	}
}

// The far end of a dialed call hangs up: the trunk gets a BYE and the next
// call works. A second INVITE meanwhile is refused as busy.
func TestFarEndHangsUpThenNextCall(t *testing.T) {
	r := newRig(t, false)
	for range 2 {
		med, calls, _, _, cancel := r.offer("0101", false)
		r.modem.expect(t, "dial 0101")
		busy, _, errs, _, stop := r.offer("0102", false)
		if s := statusOf(t, errs); s != 486 {
			t.Fatalf("status = %d", s)
		}
		stop()
		busy.close()
		r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
		call := within(t, calls, "200")
		within(t, r.audio, "audio to open")
		r.modem.set()
		within(t, call.Done(), "BYE")
		eventually(t, "the line to be free", r.free)
		r.modem.untouched(t)
		cancel()
		med.close()
	}
}

// The modem takes the number before it lists the call: a list without it is
// no end of the call yet.
func TestDialedCallIsNotListedYet(t *testing.T) {
	r := newRig(t, false)
	l := r.serveLine()
	l.mu.Lock()
	l.slow = true
	l.mu.Unlock()
	med, calls, _, _, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	l.expect(t, "dial 0101")
	l.set() // the list changed, and is empty
	time.Sleep(200 * time.Millisecond)
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Dialing})
	l.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	within(t, calls, "200")
}

// A modem that no longer knows its calls is one that fails: it is opened
// again, and the line is not dead in silence.
func TestCallsStayUnknown(t *testing.T) {
	wait := unknownWait
	unknownWait = 1500 * time.Millisecond
	r := newRig(t, false)
	t.Cleanup(func() { unknownWait = wait })
	start := time.Now()
	r.modem.fail(modem.ErrCallsUnknown)
	if err := within(t, r.served, "Serve to return"); !errors.Is(err, modem.ErrCallsUnknown) {
		t.Errorf("Serve returned %v", err)
	}
	if d := time.Since(start); d < unknownWait {
		t.Errorf("given up after %v", d)
	}
	r.served <- nil // for the cleanup
}
