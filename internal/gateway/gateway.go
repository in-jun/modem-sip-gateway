// Package gateway joins a modem's voice calls to a SIP trunk: a call that
// comes in at the modem is offered to the trunk, and a call the trunk offers
// is dialed at the modem.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/number"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// Modem is what the gateway needs of a modem.
type Modem interface {
	Events() <-chan modem.Event
	Calls(ctx context.Context) ([]modem.Call, error)
	Answer(ctx context.Context) error
	Dial(ctx context.Context, number string) error
	Hangup(ctx context.Context) error
	SendTone(ctx context.Context, digit byte) error
	Messages(ctx context.Context) ([]modem.Message, error)
	DeleteMessage(ctx context.Context, index int) error
	SendMessage(ctx context.Context, pdu string, length int) (int, error)
	Status(ctx context.Context) (modem.Status, error)
	Cause(ctx context.Context) (int, error)
	Get(ctx context.Context, url string) ([]byte, error)
	Post(ctx context.Context, url, contentType string, body []byte) ([]byte, error)
}

// Config describes the line.
type Config struct {
	// Number is the line's own number in international form, which calls
	// from the modem are addressed to at the trunk.
	Number string
	// TrunkPrefix is what the network puts before national numbers.
	TrunkPrefix string
	// SRTP makes media encryption mandatory in both directions.
	SRTP bool
	// MediaAddress is the address the peer is told to send media to; the
	// local address that reaches the peer if empty.
	MediaAddress string
	// OpenAudio opens the modem's voice channel for one call.
	OpenAudio func() (capture, playback Audio, err error)
	// MMSC is the URL of the network's multimedia message centre, which
	// multimedia messages are sent to, and which is told of each retrieved
	// one. Without it none can be sent.
	MMSC string
	// Deliver takes a message that arrived at the modem; the message stays
	// in the modem until it returns nil. Messages go to the trunk with the
	// MESSAGE method, as text, if it is nil.
	Deliver func(ctx context.Context, m Message) error
	// Report takes what the network tells became of a sent message.
	Report func(Report)
	// OnCall is called each time the status of a call changes.
	OnCall func(CallInfo)
	Logger *slog.Logger
}

// The statuses of a call.
const (
	Initiated = "initiated"
	Ringing   = "ringing"
	Answered  = "answered"
	Completed = "completed"
	Failed    = "failed"
)

// CallInfo describes a call. An inbound call came in at the modem; an
// outbound one was dialed there.
type CallInfo struct {
	ID        string
	Direction string // "inbound" or "outbound"
	From, To  string
	Status    string
	Reason    string // why it ended
}

const (
	// idlePoll is how often an idle modem is asked for its calls, which is
	// also what notices a modem that stopped answering.
	idlePoll = 10 * time.Second
	// callPoll is how often it is asked during a call.
	callPoll = time.Second
	// toneQueue is how many digits may wait to be sent.
	toneQueue = 32
	// reports is how many status reports may wait for the one that sends
	// texts: one for each message reference there is.
	reports = 256
)

// call is the one call a line can carry.
type call struct {
	info     CallInfo
	ctx      context.Context // ends with the call at the modem or the service
	cancel   context.CancelFunc
	done     chan struct{}
	state    chan modem.CallState // the latest state at the modem
	gone     chan struct{}        // closed when the modem no longer has the call
	atModem  bool                 // the modem has the call: false until a call to dial is dialed
	dialed   time.Time            // when the modem took the number to dial
	index    int                  // the modem's number for the call; 0 until it is known
	active   bool                 // the modem had the call as active: it does not ring again
	goneOnce sync.Once
}

func (c *call) setState(s modem.CallState) {
	select {
	case <-c.state:
	default:
	}
	c.state <- s
}

// Gateway bridges one modem line and one trunk.
type Gateway struct {
	cfg  Config
	plan number.Plan // makes the network's numbers international
	log  *slog.Logger
	ua   *sip.UA

	mu      sync.Mutex
	modem   Modem
	serving context.Context
	cur     *call

	stored chan struct{} // a message may be waiting in the modem
	// statuses carries the status reports on sent texts to the one that
	// sends them.
	statuses chan string
	idle     chan struct{} // a call has ended
	outbox   chan outgoing // texts
	posts    chan outgoing // multimedia messages
	ref      uint8         // concatenation reference of the last long message
	// awaited holds, by message reference, the sent texts whose status
	// reports are waited for.
	awaited map[uint8]*awaited
	// retrieved holds, by location, the multimedia messages that were
	// fetched and wait to be delivered, so that each is fetched once.
	retrieved map[string]Message
	// tries holds, by location, the failed retrievals; kept the locations
	// that are not tried any more.
	tries map[string]try
	kept  map[string]bool
	// partial holds since when the missing parts of a long text are waited
	// for.
	partial map[string]time.Time
	// given holds when the messages that were delivered lately were, by
	// what was stored of them.
	given map[string]time.Time
	// unknown is since when the modem cannot tell its calls; zero if it can.
	// Only Serve uses it.
	unknown time.Time
}

// New returns a gateway whose trunk is described by trunk.
func New(cfg Config, trunk sip.Config) (*Gateway, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	plan, err := number.PlanOf(cfg.Number, cfg.TrunkPrefix)
	if err != nil {
		return nil, err
	}
	g := &Gateway{cfg: cfg, plan: plan, log: cfg.Logger, stored: make(chan struct{}, 1), statuses: make(chan string, reports), idle: make(chan struct{}, 1), outbox: make(chan outgoing, outboxSize), posts: make(chan outgoing, outboxSize),
		retrieved: map[string]Message{}, tries: map[string]try{}, kept: map[string]bool{}, awaited: map[uint8]*awaited{}, given: map[string]time.Time{}}
	trunk.OnInvite = g.onInvite
	trunk.OnMessage = g.onMessage
	trunk.Logger = cfg.Logger
	ua, err := sip.New(trunk)
	if err != nil {
		return nil, err
	}
	g.ua = ua
	return g, nil
}

// Start starts the trunk side.
func (g *Gateway) Start() error { return g.ua.Start() }

// Close stops the trunk side and gives up the messages that wait to be
// sent. It is called once Serve has returned.
func (g *Gateway) Close() {
	g.ua.Close()
	for {
		select {
		case out := <-g.outbox:
			g.sent(out, "", errClosed)
		case out := <-g.posts:
			g.sent(out, "", errClosed)
		default:
			return
		}
	}
}

// Trunk returns the SIP user agent of the trunk.
func (g *Gateway) Trunk() *sip.UA { return g.ua }

// Serve handles the calls of m until ctx is done or the modem fails, and
// returns once no call is left.
func (g *Gateway) Serve(ctx context.Context, m Modem) error {
	ctx, cancel := context.WithCancel(ctx)
	g.unknown = time.Time{}
	g.mu.Lock()
	g.serving = ctx
	g.mu.Unlock()
	texts := make(chan struct{})
	go func() {
		defer close(texts)
		g.messages(ctx, m)
	}()
	defer func() {
		g.mu.Lock()
		g.modem, g.serving = nil, nil
		cur := g.cur
		g.mu.Unlock()
		cancel()
		if cur != nil {
			<-cur.done
		}
		<-texts
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-m.Events():
			switch ev.Kind {
			case modem.MessageStored:
				g.messageStored()
				continue
			case modem.StatusReported:
				select {
				case g.statuses <- ev.PDU:
				default: // calls do not wait for texts
					g.log.Warn("status report dropped: too many are waiting")
				}
				continue
			}
		case <-timer.C:
		}
		busy, err := g.poll(ctx, m)
		if err != nil {
			return err
		}
		// The trunk's calls are taken once it is known what the modem has.
		g.mu.Lock()
		g.modem = m
		g.mu.Unlock()
		if busy {
			timer.Reset(callPoll)
		} else {
			timer.Reset(idlePoll)
		}
	}
}

// unknownWait is how long a modem may not know its calls, as it does while
// one ends, before it is taken for one that fails.
var unknownWait = time.Minute

// poll reads the modem's calls and applies them to the current call, or
// starts one for a call that is coming in.
func (g *Gateway) poll(ctx context.Context, m Modem) (busy bool, err error) {
	calls, err := m.Calls(ctx)
	if !errors.Is(err, modem.ErrCallsUnknown) {
		g.unknown = time.Time{}
	} else if g.unknown.IsZero() {
		g.unknown = time.Now()
	}
	if err != nil {
		if !g.unknown.IsZero() && time.Since(g.unknown) < unknownWait {
			return true, nil // the next poll tells
		}
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.cur; c != nil {
		switch {
		case !c.atModem:
			// Not dialed yet: the modem cannot have lost it.
		default:
			// The call is the one with its number in the modem's list.
			// The number of a call that was dialed is that of the first
			// outgoing call that is listed after it. A number is given
			// again once its call has ended.
			var mine *modem.Call
			for i := range calls {
				mc := &calls[i]
				if mc.Outgoing == (c.info.Direction == "outbound") && (mc.Index == c.index || c.index == 0) &&
					!(c.active && mc.State == modem.Incoming) {
					mine = mc
					break
				}
			}
			if mine == nil {
				if time.Since(c.dialed) < callPoll && c.index == 0 {
					break // the modem may not list it yet; the next poll tells
				}
				c.goneOnce.Do(func() {
					close(c.gone)
					c.cancel()
				})
				break
			}
			c.index = mine.Index
			c.active = c.active || mine.State == modem.Active
			c.setState(mine.State)
		}
		return true, nil
	}
	for _, mc := range calls {
		if mc.State == modem.Incoming {
			c := g.begin("inbound", g.plan.International(mc.Number), g.cfg.Number)
			c.atModem, c.index = true, mc.Index
			go g.fromModem(c, m)
			return true, nil
		}
	}
	for _, mc := range calls {
		if mc.State != modem.Waiting {
			// Nobody here is in the call: it was up when the port failed or
			// the service was killed, or it did not end when it was hung up.
			// The line is taken until it has ended.
			g.log.Warn("hanging up a call that was left at the modem")
			c := g.begin("inbound", "", "")
			if mc.Outgoing {
				c.info.Direction = "outbound"
			}
			c.atModem, c.index = true, mc.Index
			go g.finish(c, m)
			return true, nil
		}
	}
	return false, nil
}

func (g *Gateway) current() *call {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cur
}

// begin makes the current call. The caller holds g.mu.
func (g *Gateway) begin(direction, from, to string) *call {
	var id [16]byte
	rand.Read(id[:])
	parent := g.serving
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	c := &call{info: CallInfo{ID: hex.EncodeToString(id[:]), Direction: direction, From: from, To: to},
		ctx: ctx, cancel: cancel, done: make(chan struct{}), state: make(chan modem.CallState, 1),
		gone: make(chan struct{})}
	g.cur = c
	return c
}

// report tells the listener the call's new status.
func (g *Gateway) report(c *call, status, reason string) {
	g.mu.Lock()
	c.info.Status, c.info.Reason = status, reason
	info := c.info
	g.mu.Unlock()
	if g.cfg.OnCall != nil {
		g.cfg.OnCall(info)
	}
}

// fail ends a call that was never connected.
func (g *Gateway) fail(c *call, log *slog.Logger, err error) {
	log.Warn("call failed", "error", err.Error())
	g.report(c, Failed, err.Error())
}

// finish releases the modem's side of a call and frees the line once the
// modem lists no call any more.
func (g *Gateway) finish(c *call, m Modem) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !g.over(ctx, c, m) {
		if err := m.Hangup(ctx); err != nil {
			g.log.Warn("hangup at the modem failed", "error", err.Error())
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// A new call must not be taken for this one, so the line stays busy
		// until the modem has dropped it.
		for {
			select {
			case <-c.gone:
			case <-ctx.Done():
			case <-time.After(callPoll):
				if calls, err := m.Calls(ctx); err == nil && len(calls) > 0 || errors.Is(err, modem.ErrCallsUnknown) {
					continue
				}
			}
			break
		}
	}
	c.cancel()
	g.mu.Lock()
	g.cur = nil
	g.mu.Unlock()
	select {
	case g.idle <- struct{}{}:
	default:
	}
	close(c.done)
}

// over reports whether nothing of the call is left to hang up. Hanging up
// ends every call at the modem, also that of the next caller.
func (g *Gateway) over(ctx context.Context, c *call, m Modem) bool {
	g.mu.Lock()
	atModem := c.atModem
	g.mu.Unlock()
	if atModem && !isClosed(c.gone) {
		return false
	}
	// A call whose dialing failed may be there all the same.
	calls, err := m.Calls(ctx)
	return err == nil && !slices.ContainsFunc(calls, func(mc modem.Call) bool { return mc.Outgoing })
}

// fromModem offers a call that came in at the modem to the trunk and
// answers it at the modem once the trunk has answered.
func (g *Gateway) fromModem(c *call, m Modem) {
	defer g.finish(c, m)
	log := g.log.With("call", c.info.ID, "direction", c.info.Direction, "from", c.info.From)
	g.report(c, Initiated, "")
	sc, med, err := g.invite(c, log)
	if err != nil {
		g.fail(c, log, err)
		return
	}
	defer med.close()
	defer g.bye(sc, log)
	if err := m.Answer(c.ctx); err != nil {
		g.fail(c, log, fmt.Errorf("the modem did not answer the call: %w", err))
		return
	}
	g.bridge(c, m, med, sc, log)
}

// invite offers the call to the trunk as coming from the far end of the
// modem's call.
func (g *Gateway) invite(c *call, log *slog.Logger) (*sip.Call, *media, error) {
	far := c.info.From
	med, err := newMedia()
	if err != nil {
		return nil, nil, err
	}
	addr, err := g.mediaAddress(c.ctx)
	if err != nil {
		med.close()
		return nil, nil, err
	}
	offer := med.offer(addr, g.cfg.SRTP)
	log.Info("offering the call to the trunk")
	log.Debug("session description sent", "sdp", string(offer))
	sc, err := g.ua.Invite(c.ctx, far, g.cfg.Number, offer, nil)
	if err != nil {
		med.close()
		return nil, nil, fmt.Errorf("the trunk did not take the call: %w", err)
	}
	log.Debug("session description received", "sdp", string(sc.RemoteSDP))
	med.signalling = sc.Source
	// The caller is connected from here on: what the trunk played before,
	// such as a ringing tone, is not for them. What it says now is, though
	// the modem has yet to answer.
	if err = med.forget(); err == nil {
		err = med.apply(sc.RemoteSDP, g.cfg.SRTP)
	}
	if err != nil {
		g.bye(sc, log)
		med.close()
		return nil, nil, err
	}
	med.listen()
	return sc, med, nil
}

// released means the modem's call ended before it was answered, with the
// cause of ITU-T Q.850 that the network gave for it, or 0 if it gave none.
type released int

// errGone is a call that ended before it was answered for no cause that
// is known.
const errGone = released(0)

// The causes that have a SIP status of their own, with their names (RFC
// 3398 section 7.2.4.1).
var causes = map[released]struct {
	status int
	name   string
}{
	1: {404, "unallocated number"}, 2: {404, "no route to network"}, 3: {404, "no route to destination"},
	17: {486, "user busy"}, 18: {408, "no user responding"}, 19: {480, "no answer from the user"}, 20: {480, "subscriber absent"},
	21: {403, "call rejected"}, 22: {410, "number changed"}, 23: {410, "redirection to new destination"},
	26: {404, "non-selected user clearing"}, 27: {502, "destination out of order"}, 28: {484, "address incomplete"},
	29: {501, "facility rejected"}, 31: {480, "normal unspecified"}, 34: {503, "no circuit available"},
	38: {503, "network out of order"}, 41: {503, "temporary failure"}, 42: {503, "switching equipment congestion"},
	47: {503, "resource unavailable"}, 55: {403, "incoming calls barred within CUG"}, 57: {403, "bearer capability not authorized"},
	58: {503, "bearer capability not presently available"}, 65: {488, "bearer capability not implemented"},
	70: {488, "only restricted digital available"}, 79: {501, "service or option not implemented"},
	87: {403, "user not member of CUG"}, 88: {503, "incompatible destination"}, 102: {504, "recovery of timer expiry"},
	111: {500, "protocol error"}, 127: {500, "interworking unspecified"},
}

func (r released) Error() string {
	const ended = "the call ended before it was answered"
	switch c, named := causes[r]; {
	case r == 0:
		return ended
	case named:
		return fmt.Sprintf("%s: %s (cause %d)", ended, c.name, int(r))
	}
	return fmt.Sprintf("%s (cause %d)", ended, int(r))
}

// status returns the status that tells a trunk of the release: 480 for a
// normal clearing or none, which RFC 3398 gives no status, and 500 for a
// cause the table does not have.
func (r released) status() int {
	switch c, named := causes[r]; {
	case named:
		return c.status
	case r == 0, r == 16:
		return 480
	}
	return 500
}

// reason returns the Reason header that carries the cause (RFC 3326), if
// there is one.
func (r released) reason() []sip.Header {
	if r == 0 {
		return nil
	}
	return []sip.Header{{Name: "Reason", Value: fmt.Sprintf("Q.850;cause=%d", int(r))}}
}

// release asks the modem why the call that has gone was released.
func (g *Gateway) release(m Modem) released {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cause, err := m.Cause(ctx)
	if err != nil {
		return errGone
	}
	return released(cause)
}

// dial dials the call's number and waits for the far end to answer.
// canceled, if not nil, is closed when the party that asked for the call
// gives it up.
func (g *Gateway) dial(c *call, m Modem, log *slog.Logger, onRinging func(), canceled <-chan struct{}) error {
	log.Info("dialing")
	// The modem may be busy for long: a call that is given up meanwhile is
	// not dialed any more.
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	go func() {
		select {
		case <-canceled:
			cancel()
		case <-ctx.Done():
		}
	}()
	// A call that is still there would be taken for the one that is dialed.
	calls, err := m.Calls(ctx)
	if err == nil && len(calls) > 0 {
		err = errors.New("the modem has another call")
	}
	if err == nil {
		err = m.Dial(ctx, c.info.To)
	}
	if err != nil {
		if isClosed(canceled) {
			return errCanceled
		}
		return err
	}
	g.mu.Lock()
	c.atModem, c.dialed = true, time.Now()
	g.mu.Unlock()
	for ringing := false; ; {
		select {
		case s := <-c.state:
			if s == modem.Alerting && !ringing {
				ringing = true
				g.report(c, Ringing, "")
				onRinging()
			}
			if s == modem.Active {
				return nil
			}
		case <-c.gone:
			return g.release(m)
		case <-canceled:
			return errCanceled
		case <-c.ctx.Done():
			if isClosed(c.gone) {
				return g.release(m)
			}
			return errCanceled
		}
	}
}

var errCanceled = errors.New("the call was given up")

// refusal returns the status that refuses a request for an address that
// number.Dialable does not take (RFC 3261 sections 21.4.5 and 21.4.22).
func refusal(err error) int {
	if errors.Is(err, number.ErrIncomplete) {
		return 484
	}
	return 404
}

// toModem dials a call the trunk offers and answers the trunk once the far
// end has answered.
func (g *Gateway) toModem(c *call, m Modem, in *sip.Incoming) {
	defer g.finish(c, m)
	log := g.log.With("call", c.info.ID, "direction", c.info.Direction, "to", c.info.To)
	g.report(c, Initiated, "")
	refuse := func(status int, err error, headers ...sip.Header) {
		in.Reject(status, sip.ReasonPhrase(status), headers...)
		g.fail(c, log, err)
	}
	med, err := newMedia()
	if err != nil {
		refuse(500, err)
		return
	}
	defer med.close()
	addr, err := g.mediaAddress(c.ctx)
	if err != nil {
		refuse(500, err)
		return
	}
	log.Debug("session description received", "sdp", string(in.Offer))
	med.signalling = in.Source
	var description []byte
	if len(in.Offer) == 0 {
		description = med.offer(addr, g.cfg.SRTP)
	} else if description, err = med.accept(in.Offer, addr, g.cfg.SRTP); err != nil {
		refuse(488, err)
		return
	}
	var gone released
	switch err := g.dial(c, m, log, in.Ringing, in.Canceled()); {
	case err == nil:
	case errors.As(err, &gone):
		refuse(gone.status(), err, gone.reason()...)
		return
	default:
		refuse(503, err)
		return
	}
	log.Debug("session description sent", "sdp", string(description))
	sc, err := in.Answer(description)
	if err != nil {
		g.fail(c, log, errCanceled)
		return
	}
	defer g.bye(sc, log)
	if len(in.Offer) == 0 {
		answer, err := sc.AwaitAnswer(c.ctx)
		if err == nil {
			log.Debug("session description received", "sdp", string(answer))
			err = med.apply(answer, g.cfg.SRTP)
		}
		if err != nil {
			g.fail(c, log, err)
			return
		}
	}
	med.listen()
	g.bridge(c, m, med, sc, log)
}

// Status is where the line stands.
type Status struct {
	// Modem is nil while no modem is served.
	Modem *modem.Status
	// Trunk is whether the trunk answered when it was last asked.
	Trunk bool
	// Call is the ID of the call the line is in; empty if none.
	Call string
}

// Status asks the modem where it stands with the network and tells where
// the line stands.
func (g *Gateway) Status(ctx context.Context) (Status, error) {
	s := Status{Trunk: g.ua.Reachable()}
	g.mu.Lock()
	m := g.modem
	if g.cur != nil {
		s.Call = g.cur.info.ID
	}
	g.mu.Unlock()
	if m == nil {
		return s, nil
	}
	ms, err := m.Status(ctx)
	if err != nil {
		return s, err
	}
	s.Modem = &ms
	return s, nil
}

func (g *Gateway) mediaAddress(ctx context.Context) (string, error) {
	if g.cfg.MediaAddress != "" {
		return g.cfg.MediaAddress, nil
	}
	return g.ua.LocalHost(ctx)
}

func (g *Gateway) bye(sc *sip.Call, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sc.Bye(ctx); err != nil {
		log.Warn("BYE failed", "error", err.Error())
	}
}

// bridge carries the audio and the digits of an answered call until either
// side ends it.
func (g *Gateway) bridge(c *call, m Modem, med *media, sc *sip.Call, log *slog.Logger) {
	capture, playback, err := g.cfg.OpenAudio()
	if err != nil {
		g.fail(c, log, fmt.Errorf("cannot open the modem's audio: %w", err))
		return
	}
	defer capture.Close()
	defer playback.Close()
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	go func() {
		select {
		case <-sc.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case d := <-med.tones:
				if err := m.SendTone(ctx, d); err != nil && ctx.Err() == nil {
					log.Warn("sending a tone failed", "error", err.Error())
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	log.Info("call connected", "codec", med.codec.Name, "srtp", med.out != nil)
	g.report(c, Answered, "")
	started := time.Now()
	err = med.run(ctx, capture, playback)
	cancel()
	wg.Wait()
	packets, source, played, keysOut, keysIn := med.stats()
	end := "the gateway stopped"
	switch {
	case err != nil:
		end = err.Error()
	case isClosed(sc.Done()):
		end = "hangup at the trunk"
	case isClosed(c.gone):
		end = "hangup at the modem"
	}
	log.Info("call ended", "reason", end, "seconds", int(time.Since(started).Seconds()),
		"packets_received", packets, "media_source", source, "keys_sent", keysOut, "keys_received", keysIn,
		"concealed_ms", played.Concealed*10, "shortened", played.Shortened, "lengthened", played.Lengthened,
		"late_packets", played.Late, "playout_wait_ms", played.Wait.Milliseconds(), "playback_xruns", playback.Xruns())
	g.report(c, Completed, end)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// onInvite takes a call offered by the trunk.
func (g *Gateway) onInvite(in *sip.Incoming) {
	g.mu.Lock()
	m := g.modem
	if m == nil {
		g.mu.Unlock()
		in.Reject(503, "Service Unavailable")
		return
	}
	if g.cur != nil {
		g.mu.Unlock()
		in.Reject(486, "Busy Here")
		return
	}
	to, err := number.Dialable(in.To)
	if err != nil {
		g.mu.Unlock()
		status := refusal(err)
		in.Reject(status, sip.ReasonPhrase(status))
		return
	}
	c := g.begin("outbound", in.From.URI.User, to)
	g.mu.Unlock()
	g.toModem(c, m, in)
}
