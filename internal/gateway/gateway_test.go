package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
	"github.com/in-jun/modem-sip-gateway/internal/g711"
	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/rtp"
	"github.com/in-jun/modem-sip-gateway/internal/sdp"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
	"github.com/in-jun/modem-sip-gateway/internal/srtp"
)

// fakeModem is a modem whose calls the test sets.
type fakeModem struct {
	mu       sync.Mutex
	calls    []modem.Call
	err      error
	events   chan modem.Event
	commands chan string
	stored   []string
	keeps    int // how many deletions are refused
	sent     []string
	sendErr  error
	pages    map[string][]byte
	fetched  []string
	cause    int // of the last release
	causeErr error
	posted   []string
	postErr  error
	answers  chan struct{} // unless nil, what an answer waits for
}

func newFakeModem() *fakeModem {
	return &fakeModem{events: make(chan modem.Event, 16), commands: make(chan string, 64)}
}

func (f *fakeModem) set(calls ...modem.Call) {
	f.mu.Lock()
	f.calls = calls
	f.mu.Unlock()
	f.events <- modem.Event{Kind: modem.CallsChanged}
}

func (f *fakeModem) fail(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
	f.events <- modem.Event{Kind: modem.CallsChanged}
}

func (f *fakeModem) Events() <-chan modem.Event { return f.events }
func (f *fakeModem) Calls(context.Context) ([]modem.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]modem.Call(nil), f.calls...), f.err
}
func (f *fakeModem) Answer(context.Context) error {
	f.commands <- "answer"
	if f.answers != nil {
		<-f.answers
	}
	f.mu.Lock()
	for i := range f.calls {
		f.calls[i].State = modem.Active
	}
	f.mu.Unlock()
	return nil
}
func (f *fakeModem) Dial(_ context.Context, number string) error {
	// The call is there before the test hears of the command, so that what
	// the test sets next is not undone.
	f.mu.Lock()
	f.calls = []modem.Call{{Index: 1, Outgoing: true, State: modem.Dialing, Number: number}}
	f.mu.Unlock()
	f.commands <- "dial " + number
	return nil
}
func (f *fakeModem) Hangup(context.Context) error {
	f.commands <- "hangup"
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	return nil
}
func (f *fakeModem) SendTone(_ context.Context, d byte) error {
	f.commands <- "tone " + string(d)
	return nil
}

func (f *fakeModem) Messages(context.Context) ([]modem.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []modem.Message
	for i, p := range f.stored {
		if p != "" {
			out = append(out, modem.Message{Index: i, PDU: p})
		}
	}
	return out, nil
}
func (f *fakeModem) DeleteMessage(_ context.Context, index int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keeps > 0 {
		f.keeps--
		return &at.Error{Command: "AT+CMGD", Result: "ERROR"}
	}
	f.stored[index] = ""
	return nil
}
func (f *fakeModem) SendMessage(_ context.Context, p string, _ int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, p)
	return len(f.sent), f.sendErr
}

// store puts a message into storage as the network would.
func (f *fakeModem) store(pdus ...string) {
	f.mu.Lock()
	f.stored = append(f.stored, pdus...)
	f.mu.Unlock()
	f.events <- modem.Event{Kind: modem.MessageStored}
}

func (f *fakeModem) left() int {
	msgs, _ := f.Messages(context.Background())
	return len(msgs)
}

func (f *fakeModem) Cause(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cause, f.causeErr
}
func (f *fakeModem) Status(context.Context) (modem.Status, error) {
	return modem.Status{Registered: true, Operator: "Example", Technology: "E-UTRAN", Signal: -63}, nil
}
func (f *fakeModem) Get(_ context.Context, url string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, url)
	if body, ok := f.pages[url]; ok {
		return body, nil
	}
	return nil, errors.New("HTTP status 404")
}
func (f *fakeModem) Post(_ context.Context, url, contentType string, body []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, url+" "+contentType+" "+string(body))
	return f.pages["POST "+url], f.postErr
}

func (f *fakeModem) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-f.commands:
		if got != want {
			t.Fatalf("modem command = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no modem command %q", want)
	}
}

// untouched fails the test if the modem was given a command: hanging up a
// call that is over would end the next one.
func (f *fakeModem) untouched(t *testing.T) {
	t.Helper()
	select {
	case got := <-f.commands:
		t.Fatalf("modem command %q", got)
	default:
	}
}

// fakeAudio produces a constant level every 20 ms and records the level it
// is given.
type fakeAudio struct {
	level   int16
	stopped chan struct{}
	once    sync.Once
	mu      sync.Mutex
	heard   map[int16]int
	due     time.Time // when the device has played what was written

	tone     [2]float64 // the frequencies of a pressed key
	toneLeft int        // how many frames the key stays down
	clock    int
}

// press makes the audio carry the tone of a key for 100 ms.
func (a *fakeAudio) press(key byte) {
	freqs := map[byte][2]float64{'5': {770, 1336}, '7': {852, 1209}, '#': {941, 1477}}[key]
	a.mu.Lock()
	a.tone, a.toneLeft = freqs, 5
	a.mu.Unlock()
}

// fill writes the next frame: the tone of a pressed key, or the level.
func (a *fakeAudio) fill(frames []int16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range frames {
		frames[i] = a.level
		if a.toneLeft > 0 {
			t := float64(a.clock+i) / 8000
			frames[i] = int16(6000*math.Sin(2*math.Pi*a.tone[0]*t) + 6000*math.Sin(2*math.Pi*a.tone[1]*t))
		}
	}
	a.clock += len(frames)
	if a.toneLeft > 0 {
		a.toneLeft--
	}
}

func (a *fakeAudio) Read(frames []int16) error {
	select {
	case <-a.stopped:
		return errors.New("stopped")
	case <-time.After(20 * time.Millisecond):
	}
	a.fill(frames)
	return nil
}
func (a *fakeAudio) Write(frames []int16) error {
	// A device takes audio at the pace it plays it.
	a.mu.Lock()
	if a.due.IsZero() {
		a.due = time.Now()
	}
	a.due = a.due.Add(time.Duration(len(frames)) * time.Second / 8000)
	wait := time.Until(a.due)
	a.mu.Unlock()
	select {
	case <-a.stopped:
		return errors.New("stopped")
	case <-time.After(wait):
	}
	a.mu.Lock()
	for _, s := range frames {
		a.heard[s/1024]++ // companding keeps the level only roughly
	}
	a.mu.Unlock()
	return nil
}
func (a *fakeAudio) Xruns() int   { return 0 }
func (a *fakeAudio) Stop()        { a.once.Do(func() { close(a.stopped) }) }
func (a *fakeAudio) Close() error { return nil }
func (a *fakeAudio) hears(level int16) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.heard[level/1024] > 0
}

func newAudio(level int16) *fakeAudio {
	return &fakeAudio{level: level, stopped: make(chan struct{}), heard: map[int16]int{}}
}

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

// rig is a gateway with a fake modem, and the trunk's peer.
type rig struct {
	t       *testing.T
	gw      *Gateway
	modem   *fakeModem
	audio   chan *fakeAudio // the playback side of each call's audio
	peer    *sip.UA
	invites chan *sip.Incoming
	served  chan error
	stop    context.CancelFunc
	log     logged
}

// logged is what the gateway has written to its log.
type logged struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logged) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.b.String(), s)
}

func newRig(t *testing.T, secure bool) *rig {
	t.Helper()
	return newRigWith(t, secure, nil)
}

func newRigWith(t *testing.T, secure bool, mod func(peer *sip.Config, gw *Config)) *rig {
	t.Helper()
	before := runtime.NumGoroutine()
	portGW, portPeer := freePort(t), freePort(t)
	r := &rig{t: t, modem: newFakeModem(), audio: make(chan *fakeAudio, 4), invites: make(chan *sip.Incoming, 4), served: make(chan error, 1)}
	gwCfg := Config{Number: "+821000000000", TrunkPrefix: "0", SRTP: secure, Logger: slog.New(slog.NewTextHandler(&r.log, nil)),
		OpenAudio: func() (Audio, Audio, error) {
			a := newAudio(8700)
			r.audio <- a
			return a, a, nil
		}}
	peerCfg := sip.Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", portGW), Listen: fmt.Sprintf("127.0.0.1:%d", portPeer), Domain: "test", Username: "line", Password: "secret",
		OnInvite: func(in *sip.Incoming) { r.invites <- in }}
	if mod != nil {
		mod(&peerCfg, &gwCfg)
	}
	gw, err := New(gwCfg, sip.Config{Transport: "udp", Server: fmt.Sprintf("127.0.0.1:%d", portPeer), Listen: fmt.Sprintf("127.0.0.1:%d", portGW), Domain: "test", Username: "line", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := sip.New(peerCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.gw, r.peer, r.stop = gw, peer, cancel
	go func() { r.served <- gw.Serve(ctx, r.modem) }()
	eventually(t, "the gateway to serve the modem", func() bool {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		return gw.modem != nil
	})
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.served:
		case <-time.After(15 * time.Second):
			t.Error("Serve did not return")
		}
		gw.Close()
		peer.Close()
		// Nothing of a call may outlive it.
		deadline := time.Now().Add(3 * time.Second)
		for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if n := runtime.NumGoroutine(); n > before {
			buf := make([]byte, 1<<16)
			t.Errorf("%d goroutines left, %d before:\n%s", n, before, buf[:runtime.Stack(buf, true)])
		}
	})
	return r
}

// newRigTo returns a rig without a peer, whose gateway has its trunk at
// server over TCP.
func newRigTo(t *testing.T, secure bool, server string) *rig {
	t.Helper()
	r := &rig{t: t, modem: newFakeModem(), audio: make(chan *fakeAudio, 4), served: make(chan error, 1)}
	gw, err := New(Config{Number: "+821000000000", TrunkPrefix: "0", SRTP: secure, Logger: slog.New(slog.NewTextHandler(&r.log, nil)),
		OpenAudio: func() (Audio, Audio, error) {
			a := newAudio(8700)
			r.audio <- a
			return a, a, nil
		}}, sip.Config{Transport: "tcp", Server: server, Domain: "test", Username: "line"})
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.gw, r.stop = gw, cancel
	go func() { r.served <- gw.Serve(ctx, r.modem) }()
	eventually(t, "the gateway to serve the modem", func() bool {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		return gw.modem != nil
	})
	t.Cleanup(func() {
		cancel()
		within(t, r.served, "Serve to return")
		gw.Close()
	})
	return r
}

// peerMedia is the trunk peer's end of a call's audio.
type peerMedia struct {
	med   *media
	audio *fakeAudio
	heard chan byte
	stop  context.CancelFunc
	done  chan struct{}
}

func (p *peerMedia) start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.audio, p.heard, p.stop, p.done = newAudio(-4700), p.med.tones, cancel, make(chan struct{})
	p.med.listen()
	go func() {
		defer close(p.done)
		p.med.run(ctx, p.audio, p.audio)
	}()
}

func (p *peerMedia) close() {
	p.stop()
	<-p.done
}

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// answer accepts a call at the peer and starts its media.
func (r *rig) answer(in *sip.Incoming, secure bool) (*sip.Call, *peerMedia) {
	r.t.Helper()
	med, err := newMedia()
	if err != nil {
		r.t.Fatal(err)
	}
	sdp, err := med.accept(in.Offer, "127.0.0.1", secure)
	if err != nil {
		r.t.Fatal(err)
	}
	call, err := in.Answer(sdp)
	if err != nil {
		r.t.Fatal(err)
	}
	p := &peerMedia{med: med}
	p.start()
	return call, p
}

func testCallFromModem(t *testing.T, secure bool) {
	r := newRig(t, secure)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "01012345678"})
	in := within(t, r.invites, "INVITE")
	if in.From.URI.User != "+821012345678" || in.To != "+821000000000" {
		t.Fatalf("INVITE from %q to %q", in.From.URI.User, in.To)
	}
	select {
	case c := <-r.modem.commands:
		t.Fatalf("modem got %q before the trunk answered", c)
	case <-time.After(50 * time.Millisecond):
	}
	call, peer := r.answer(in, secure)
	defer peer.close()
	r.modem.expect(t, "answer")
	line := within(t, r.audio, "audio to open")
	if (peer.med.in != nil) != secure {
		t.Fatalf("encryption = %v", peer.med.in != nil)
	}
	eventually(t, "audio both ways", func() bool { return line.hears(-4700) && peer.audio.hears(8700) })

	// A digit from each side reaches the other, once.
	peer.audio.press('5')
	r.modem.expect(t, "tone 5")
	line.press('#')
	if d := within(t, peer.heard, "digit at the peer"); d != '#' {
		t.Fatalf("digit = %q", d)
	}
	// The far end of the modem's call hangs up: the trunk gets a BYE.
	r.modem.set()
	within(t, call.Done(), "BYE")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	r.modem.untouched(t)
	// The log tells how many keys went each way, not which.
	eventually(t, "the keys to be counted", func() bool { return r.log.has("keys_sent=1 keys_received=1") })
}

// What the trunk plays before it answers is not for the caller, and what
// it says while the modem answers is.
func TestAudioBeforeTheModemAnswers(t *testing.T) {
	r := newRig(t, false)
	r.modem.answers = make(chan struct{})
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "1"})
	in := within(t, r.invites, "INVITE")
	med, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	defer med.close()
	answer, err := med.accept(in.Offer, "127.0.0.1", false)
	if err != nil {
		t.Fatal(err)
	}
	seq := uint16(0)
	say := func(level int16) {
		for range 10 {
			p := rtp.Packet{Sequence: seq, Timestamp: uint32(seq) * frame, SSRC: 1, Payload: make([]byte, frame)}
			for i := range p.Payload {
				p.Payload[i] = g711.EncodeUlaw(level)
			}
			med.rtp.WriteToUDP(p.Append(nil), med.remote.Load())
			seq++
			time.Sleep(20 * time.Millisecond)
		}
	}
	say(8700) // a ringing tone
	call, err := in.Answer(answer)
	if err != nil {
		t.Fatal(err)
	}
	r.modem.expect(t, "answer")
	say(-4700)
	close(r.modem.answers)
	line := within(t, r.audio, "audio to open")
	eventually(t, "what was said while the modem answered", func() bool { return line.hears(-4700) })
	for range 3 {
		say(-4700)
	}
	if line.hears(8700) {
		t.Error("the caller hears what was played before the call was answered")
	}
	call.Bye(context.Background())
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	// The delay is made up from the start, not after it was taken for that
	// of the network.
	if r.log.has("shortened=0") {
		t.Error("what waited for the modem stays late")
	}
}

func TestCallFromModem(t *testing.T)          { testCallFromModem(t, false) }
func TestCallFromModemEncrypted(t *testing.T) { testCallFromModem(t, true) }

func TestStatus(t *testing.T) {
	r := newRig(t, false)
	eventually(t, "the trunk to answer", func() bool { return r.gw.ua.Reachable() })
	s, err := r.gw.Status(context.Background())
	if err != nil || s.Modem == nil || !s.Modem.Registered || s.Modem.Signal != -63 || !s.Trunk || s.Call != "" {
		t.Fatalf("%+v, %v", s, err)
	}
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming})
	in := within(t, r.invites, "INVITE")
	if s, _ := r.gw.Status(context.Background()); len(s.Call) != 32 {
		t.Fatalf("call = %q", s.Call)
	}
	in.Reject(486, "Busy Here")
	r.modem.expect(t, "hangup")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
}

func TestTrunkHangsUp(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming})
	in := within(t, r.invites, "INVITE")
	if in.From.URI.User != "anonymous" {
		t.Fatalf("caller = %q", in.From.URI.User)
	}
	call, peer := r.answer(in, false)
	defer peer.close()
	r.modem.expect(t, "answer")
	within(t, r.audio, "audio to open")
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.modem.expect(t, "hangup")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
}

func TestTrunkRefuses(t *testing.T) {
	for _, status := range []int{486, 408, 503} {
		r := newRig(t, false)
		r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
		within(t, r.invites, "INVITE").Reject(status, "No")
		r.modem.expect(t, "hangup") // the caller is not left ringing
		eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	}
}

func TestCallerGivesUpWhileTrunkRings(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	in := within(t, r.invites, "INVITE")
	in.Ringing()
	time.Sleep(50 * time.Millisecond)
	r.modem.set()
	within(t, in.Canceled(), "CANCEL")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	r.modem.untouched(t)
}

func TestTrunkRequiresWhatItDoesNotGet(t *testing.T) {
	r := newRig(t, true)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	in := within(t, r.invites, "INVITE")
	med, _ := newMedia()
	defer med.close()
	// The peer answers without encryption although it was required.
	call, err := in.Answer(med.session("127.0.0.1", []sdp.Media{med.describe(nil, nil, false)}))
	if err != nil {
		t.Fatal(err)
	}
	within(t, call.Done(), "BYE")
	r.modem.expect(t, "hangup")
}

// offer starts a call from the peer to number.
func (r *rig) offer(number string, secure bool) (*media, chan *sip.Call, chan error, chan int, context.CancelFunc) {
	med, err := newMedia()
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls, errs, progress := make(chan *sip.Call, 1), make(chan error, 1), make(chan int, 8)
	go func() {
		c, err := r.peer.Invite(ctx, "peer", number, med.offer("127.0.0.1", secure), func(s int) { progress <- s })
		if err != nil {
			errs <- err
			return
		}
		calls <- c
	}()
	return med, calls, errs, progress, cancel
}

func testCallToModem(t *testing.T, secure bool) {
	r := newRig(t, secure)
	med, calls, _, progress, cancel := r.offer("+821012345678", secure)
	defer cancel()
	r.modem.expect(t, "dial +821012345678")
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Alerting})
	if s := within(t, progress, "180"); s != 180 {
		t.Fatalf("progress = %d", s)
	}
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Active})
	call := within(t, calls, "200")
	if err := med.apply(call.RemoteSDP, secure); err != nil {
		t.Fatal(err)
	}
	peer := &peerMedia{med: med}
	peer.start()
	defer peer.close()
	line := within(t, r.audio, "audio to open")
	eventually(t, "audio both ways", func() bool { return line.hears(-4700) && peer.audio.hears(8700) })
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.modem.expect(t, "hangup")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
}

func TestCallToModem(t *testing.T)          { testCallToModem(t, false) }
func TestCallToModemEncrypted(t *testing.T) { testCallToModem(t, true) }

func statusOf(t *testing.T, errs chan error) int {
	t.Helper()
	var se *sip.StatusError
	if err := within(t, errs, "a refusal"); !errors.As(err, &se) {
		t.Fatalf("err = %v", err)
	}
	return se.Status
}

func TestCallToModemFailures(t *testing.T) {
	r := newRig(t, false)

	// The far end does not answer.
	med, _, errs, _, cancel := r.offer("0101", false)
	r.modem.expect(t, "dial 0101")
	r.modem.set()
	if s := statusOf(t, errs); s != 480 {
		t.Fatalf("status = %d", s)
	}
	cancel()
	med.close()
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })

	// The network says why it released the call: the trunk is told in the
	// status that RFC 3398 has for the cause, and the cause itself.
	for cause, want := range map[int]int{17: 486, 1: 404, 21: 403, 18: 408, 34: 503, 16: 480, 99: 500, 0: 480} {
		r.modem.mu.Lock()
		r.modem.cause = cause
		r.modem.mu.Unlock()
		med, _, errs, _, cancel := r.offer("0101", false)
		r.modem.expect(t, "dial 0101")
		r.modem.set()
		var se *sip.StatusError
		if err := within(t, errs, "a refusal"); !errors.As(err, &se) || se.Status != want {
			t.Fatalf("cause %d: %v", cause, err)
		}
		if reason := fmt.Sprintf("Q.850;cause=%d", cause); cause != 0 && se.Cause != reason || cause == 0 && se.Cause != "" {
			t.Fatalf("cause %d: Reason %q", cause, se.Cause)
		}
		cancel()
		med.close()
		eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	}
	// A modem that fails to tell the cause leaves the call without one.
	r.modem.mu.Lock()
	r.modem.cause, r.modem.causeErr = 17, errors.New("timeout")
	r.modem.mu.Unlock()
	med, _, errs, _, cancel = r.offer("0101", false)
	r.modem.expect(t, "dial 0101")
	r.modem.set()
	if s := statusOf(t, errs); s != 480 {
		t.Fatalf("status = %d", s)
	}
	cancel()
	med.close()
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	r.modem.mu.Lock()
	r.modem.cause, r.modem.causeErr = 0, nil
	r.modem.mu.Unlock()

	// A code for the network is no number, and is not dialed.
	med, _, errs, _, cancel = r.offer("**21*01012345678#", false)
	if s := statusOf(t, errs); s != 404 {
		t.Fatalf("status = %d", s)
	}
	cancel()
	med.close()
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })

	// Not a number, and a number with nothing to dial: the modem is not
	// asked.
	for to, want := range map[string]int{"alice": 404, "0101d": 404, "+82*10": 404, "+": 484, "-": 484} {
		med, _, errs, _, cancel = r.offer(to, false)
		if s := statusOf(t, errs); s != want {
			t.Fatalf("%q: status = %d, want %d", to, s, want)
		}
		cancel()
		med.close()
	}
	select {
	case c := <-r.modem.commands:
		t.Fatalf("the modem got %q", c)
	default:
	}

	// The trunk gives up while the far end rings.
	med, _, errs, progress, cancel := r.offer("0102", false)
	r.modem.expect(t, "dial 0102")
	r.modem.set(modem.Call{Index: 1, Outgoing: true, State: modem.Alerting})
	within(t, progress, "180")
	cancel()
	if err := within(t, errs, "the cancelled call"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	r.modem.expect(t, "hangup")
	med.close()
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })

	// A second call while one is up is refused as busy.
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0103"})
	within(t, r.invites, "INVITE")
	med, _, errs, _, cancel = r.offer("0104", false)
	if s := statusOf(t, errs); s != 486 {
		t.Fatalf("status = %d", s)
	}
	cancel()
	med.close()
}

// A modem that cannot tell its calls for a moment keeps the call it is in.
func TestModemCannotTellItsCalls(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	call, peer := r.answer(within(t, r.invites, "INVITE"), false)
	defer peer.close()
	r.modem.expect(t, "answer")
	within(t, r.audio, "audio to open")
	r.modem.fail(modem.ErrCallsUnknown)
	select {
	case <-call.Done():
		t.Fatal("the call ended")
	case err := <-r.served:
		t.Fatalf("Serve = %v", err)
	case <-time.After(3 * callPoll / 2):
	}
	r.modem.fail(nil)
	r.modem.set()
	within(t, call.Done(), "BYE")
}

func TestModemFailsDuringCall(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	call, peer := r.answer(within(t, r.invites, "INVITE"), false)
	defer peer.close()
	r.modem.expect(t, "answer")
	within(t, r.audio, "audio to open")
	r.modem.fail(at.ErrTimeout)
	if err := within(t, r.served, "Serve to return"); !errors.Is(err, at.ErrTimeout) {
		t.Fatalf("Serve = %v", err)
	}
	within(t, call.Done(), "BYE")
	r.served <- nil // for the cleanup
}

func TestAudioFailsDuringCall(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "0101"})
	call, peer := r.answer(within(t, r.invites, "INVITE"), false)
	defer peer.close()
	line := within(t, r.audio, "audio to open")
	line.Stop() // as when the device is unplugged
	within(t, call.Done(), "BYE")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
}

func TestTrunkCallWithoutModem(t *testing.T) {
	r := newRig(t, false)
	r.stop()
	within(t, r.served, "Serve to return")
	r.served <- nil
	med, _, errs, _, cancel := r.offer("0101", false)
	defer cancel()
	defer med.close()
	if s := statusOf(t, errs); s != 503 {
		t.Fatalf("status = %d", s)
	}
}

// Media is taken from where the peer said its media is. From elsewhere it
// is taken, and sent back there, if it comes from the host the peer's SIP
// messages come from or proved the key.
func TestMediaSource(t *testing.T) {
	addr := func(s string) *net.UDPAddr {
		a, err := net.ResolveUDPAddr("udp", s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	named, translated, stranger := addr("10.0.0.5:4000"), addr("198.51.100.7:31000"), addr("203.0.113.9:4000")
	m := media{signalling: net.ParseIP("198.51.100.7")}
	var remote atomic.Pointer[net.UDPAddr]
	remote.Store(named)
	if m.from(stranger, &remote) || remote.Load() != named {
		t.Fatal("a stranger was taken")
	}
	if !m.from(named, &remote) || !m.from(translated, &remote) || remote.Load() != translated {
		t.Fatal("the host of the SIP messages was not taken")
	}
	if m.from(stranger, &remote) || !m.from(translated, &remote) {
		t.Fatal("not the one that was heard from")
	}
	master, err := srtp.NewMaster()
	if err != nil {
		t.Fatal(err)
	}
	if m.in, err = srtp.New(master); err != nil {
		t.Fatal(err)
	}
	if !m.from(stranger, &remote) || remote.Load() != stranger {
		t.Fatal("a sender that proved the key was not taken")
	}
}

// The call is the one the modem numbers so: when it is gone it is over,
// though another one waits at the modem.
func TestCallEndsWhileAnotherWaits(t *testing.T) {
	r := newRig(t, false)
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming, Number: "01012345678"})
	in := within(t, r.invites, "INVITE")
	call, peer := r.answer(in, false)
	defer peer.close()
	r.modem.expect(t, "answer")
	within(t, r.audio, "audio to open")
	waiting := modem.Call{Index: 2, State: modem.Waiting, Number: "01099998888"}
	r.modem.set(modem.Call{Index: 1, State: modem.Active, Number: "01012345678"}, waiting)
	select {
	case <-call.Done():
		t.Fatal("the call ended when another began to wait")
	case <-time.After(200 * time.Millisecond):
	}
	r.modem.set(waiting)
	within(t, call.Done(), "BYE")
}
