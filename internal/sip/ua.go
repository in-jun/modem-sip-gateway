package sip

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config describes one SIP trunk.
type Config struct {
	Transport string // "udp", "tcp" or "tls"
	Server    string // host or host:port of the peer
	Domain    string // host part of the local and remote addresses; the server host if empty
	Username  string
	Password  string

	// Register makes the user agent keep a registration at the server and
	// take incoming requests over the connection it registered on.
	Register bool
	Expires  time.Duration

	// Listen is the local address to take requests on, for a peer that sends
	// them to a fixed address instead of to a registration.
	Listen    string
	TLS       *tls.Config // for connecting
	ServerTLS *tls.Config // for listening

	UserAgent string
	Logger    *slog.Logger

	// OnInvite is called for each incoming call.
	OnInvite func(*Incoming)
	// OnMessage is called for each incoming MESSAGE, with the user part of
	// the address it is for, and returns the status to answer with.
	OnMessage func(from Addr, to, contentType string, body []byte) int
	// OnRegistered is called when the registration state changes.
	OnRegistered func(registered bool)
}

// UA is a SIP user agent for one trunk.
type UA struct {
	cfg Config
	log *slog.Logger

	reachable atomic.Bool // the peer answered the last time it was asked
	// unanswered counts the times the server did not answer when asked:
	// each moves on to the next of its addresses.
	unanswered atomic.Uint32

	udp        *net.UDPConn
	listener   net.Listener
	listenPort int

	acceptedMu sync.Mutex
	accepted   []*conn // the connections but the one to the server
	flowMu     sync.Mutex
	out        *conn
	flowLost   chan struct{}
	kept       atomic.Bool // the server answered a keep-alive on the flow

	mu       sync.Mutex
	auth     *Authenticator  // for requests that come another way than over the connection this side opened; nil without a password
	denied   map[string]bool // the methods the peer has told it does not take
	allow    string          // the methods this side takes, as an Allow header
	clients  map[string]*clientTx
	servers  map[string]*serverTx
	dialogs  map[string]*Call
	incoming map[string]*Incoming

	regCallID string
	regSeq    uint32
	keep      keeping // what the server told about keep-alives

	stunMu      sync.Mutex
	stunID      [stunTransactionSize]byte // of the Binding Request that waits for its answer
	stunFrom    *net.UDPAddr              // where that request went
	stunAnswers chan stunAnswer           // nil when none waits
	mapped      string                    // the address the server last saw this side at

	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// New returns a user agent. Start makes it take and send requests.
func New(cfg Config) (*UA, error) {
	switch cfg.Transport {
	case "udp", "tcp", "tls":
	default:
		return nil, fmt.Errorf("sip: unknown transport %q", cfg.Transport)
	}
	if cfg.Server == "" {
		return nil, errors.New("sip: no server")
	}
	if cfg.Expires <= 0 {
		cfg.Expires = time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	ua := &UA{
		cfg:       cfg,
		log:       cfg.Logger,
		flowLost:  make(chan struct{}, 1),
		clients:   map[string]*clientTx{},
		servers:   map[string]*serverTx{},
		dialogs:   map[string]*Call{},
		incoming:  map[string]*Incoming{},
		denied:    map[string]bool{},
		regCallID: randomHex(16),
		closed:    make(chan struct{}),
	}
	if ua.cfg.Domain == "" {
		ua.cfg.Domain = ua.serverHost()
	}
	ua.allow = "INVITE, ACK, BYE, CANCEL, OPTIONS"
	if cfg.OnMessage != nil {
		ua.allow += ", MESSAGE"
	}
	if cfg.Password != "" {
		ua.auth = NewAuthenticator(ua.cfg.Domain, cfg.Username, cfg.Password)
	}
	return ua, nil
}

// Start opens the local sockets and, if configured, begins registering.
func (ua *UA) Start() error {
	if err := ua.listen(); err != nil {
		return err
	}
	if ua.cfg.Register {
		ua.wg.Add(1)
		go ua.registerLoop()
	}
	if ua.udp != nil {
		ua.wg.Add(1)
		go ua.keepDatagram()
	}
	ua.wg.Add(1)
	go ua.pingLoop()
	return nil
}

// ping sends OPTIONS to the peer. Any answer shows that it is there.
func (ua *UA) ping(ctx context.Context) error {
	aor := "<" + ua.uri(ua.cfg.Username) + ">"
	req := &Message{Method: OPTIONS, URI: (URI{Scheme: "sip", Host: ua.cfg.Domain}).String()}
	req.Add("Max-Forwards", "70")
	req.Add("From", aor+";tag="+randomHex(6))
	req.Add("To", "<"+req.URI+">")
	req.Add("Call-ID", randomHex(16))
	req.Add("CSeq", "1 OPTIONS")
	req.Add("Accept", "application/sdp")
	seq := uint32(1)
	var tx *clientTx
	resp, err := ua.roundTrip(ctx, req, func() uint32 { seq++; return seq }, func(t *clientTx) { tx = t }, nil)
	if err == nil && resp.Status == 408 {
		err = errors.New("sip: no answer to OPTIONS")
	}
	if err != nil {
		if tx != nil && tx.c.outbound {
			ua.drop(tx.c, err)
		}
		ua.unanswered.Add(1)
		return err
	}
	ua.learn(MESSAGE, resp, false)
	return nil
}

// learn records what a response tells about whether the peer takes a
// method: its Allow header, or the refusal of a request of that method,
// which asked says the request was (RFC 3261 sections 20.5 and 21.4.6).
func (ua *UA) learn(method string, resp *Message, asked bool) {
	allow := resp.Values("Allow")
	refused := asked && (resp.Status == 405 || resp.Status == 501)
	if len(allow) == 0 && !refused {
		return
	}
	ua.mu.Lock()
	ua.denied[method] = !slices.Contains(allow, method)
	ua.mu.Unlock()
}

// Reachable tells whether the peer answered when it was last asked.
func (ua *UA) Reachable() bool { return ua.reachable.Load() }

// Allows tells whether the peer takes a method, as far as it has told.
func (ua *UA) Allows(method string) bool {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	return !ua.denied[method]
}

func (ua *UA) pingLoop() {
	defer ua.wg.Done()
	reachable, known := false, false
	for {
		ctx, cancel := context.WithTimeout(context.Background(), timerTimeout)
		err := ua.ping(ctx)
		cancel()
		select {
		case <-ua.closed:
			return
		default:
		}
		ua.reachable.Store(err == nil)
		if ok := err == nil; !known || ok != reachable {
			changed := known
			reachable, known = ok, true
			if ok {
				ua.log.Info("the peer answers")
			} else {
				ua.log.Warn("the peer does not answer", "error", err.Error())
			}
			// Over UDP nothing else tells that the server went away, and
			// it may have come back without the registration.
			if changed && ua.cfg.Register && ua.cfg.Transport == "udp" {
				ua.signalFlowLost()
			}
		}
		select {
		case <-ua.closed:
			return
		case <-time.After(pingInterval):
		}
	}
}

// Close ends the registration and closes every socket.
func (ua *UA) Close() {
	ua.closeOnce.Do(func() {
		if ua.cfg.Register {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			ua.register(ctx, 0)
			cancel()
		}
		close(ua.closed)
		if ua.udp != nil {
			ua.udp.Close()
		}
		if ua.listener != nil {
			ua.listener.Close()
		}
	})
	ua.wg.Wait()
}

// LocalPort returns the port the user agent takes requests on, or 0.
func (ua *UA) LocalPort() int {
	if ua.udp != nil {
		return ua.udp.LocalAddr().(*net.UDPAddr).Port
	}
	return ua.listenPort
}

// LocalHost returns the local address that reaches the peer.
func (ua *UA) LocalHost(ctx context.Context) (string, error) {
	c, err := ua.flow(ctx)
	if err != nil {
		return "", err
	}
	host, _ := c.localAddr()
	return strings.Trim(host, "[]"), nil
}

func (ua *UA) signalFlowLost() {
	select {
	case ua.flowLost <- struct{}{}:
	default:
	}
}

func (ua *UA) transportName() string { return strings.ToUpper(ua.cfg.Transport) }

// uri returns the address of user at the trunk's domain.
func (ua *UA) uri(user string) string {
	return (URI{Scheme: "sip", User: user, Host: ua.cfg.Domain}).String()
}

// from returns the From header value for a sender, without its tag. A
// sender with no address is the anonymous one of RFC 3323 section 4.1.1.3,
// under the name it is shown by if it has one.
func (ua *UA) from(user, name string) string {
	switch {
	case user != "":
		return "<" + ua.uri(user) + ">"
	case name == "":
		name = "Anonymous"
	}
	// What is no text of one line has no place in a header.
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	return quote(name) + " <sip:anonymous@anonymous.invalid>"
}

// transport returns the URI parameter that names the transport. TLS is
// named as servers name it, "tls": RFC 3261 section 26.2.2 deprecates
// that, and gives a "sip" URI no other way to say it.
func (ua *UA) transport() string {
	if ua.cfg.Transport == "udp" {
		return ""
	}
	return ";transport=" + ua.cfg.Transport
}

// requestURI returns the Request-URI for user at the server.
func (ua *UA) requestURI(user string) string {
	return (URI{Scheme: "sip", User: user, Host: ua.cfg.Domain, Params: ua.transport()}).String()
}

func (ua *UA) contact(c *conn) string {
	host, port := c.localAddr()
	u := URI{Scheme: "sip", User: ua.cfg.Username, Host: host, Port: port, Params: ua.transport()}
	return "<" + u.String() + ">"
}

// ---- client transactions ----

type clientTx struct {
	ua   *UA
	key  string
	req  *Message // as sent, with its Via
	raw  []byte
	c    *conn
	resp chan *Message
	done chan struct{} // closed with the final response

	other bool // the request is for somebody other than the server

	mu          sync.Mutex
	provisional bool
	final       bool
	cancel      bool
	keep        keeping // what the responses to an INVITE told about keep-alives
	dialog      *Call   // of an INVITE that a 2xx answered
}

func txKey(branch, method string) string {
	if method == ACK {
		method = INVITE
	}
	return branch + "|" + method
}

// send starts a client transaction for req with the server.
func (ua *UA) send(ctx context.Context, req *Message, branch string) (*clientTx, error) {
	c, err := ua.flow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := ua.sendOver(c, req, branch)
	if err != nil && c.outbound {
		// The connection had ended unnoticed: the request goes over a new
		// one.
		ua.drop(c, err)
		if c, err = ua.flow(ctx); err != nil {
			return nil, err
		}
		tx, err = ua.sendOver(c, req, branch)
	}
	return tx, err
}

// sendOver starts a client transaction for req on a connection. A Via header
// is added; branch is generated unless given.
func (ua *UA) sendOver(c *conn, req *Message, branch string) (*clientTx, error) {
	if branch == "" {
		branch = "z9hG4bK" + randomHex(12)
	}
	host, port := c.localAddr()
	out := &Message{Method: req.Method, URI: req.URI, Body: req.Body}
	via := fmt.Sprintf("%s/%s %s:%d;branch=%s;rport", version, ua.transportName(), host, port, branch)
	if req.Method == REGISTER || req.Method == INVITE {
		via += ";keep" // willing to send keep-alives (RFC 6223 section 4.3)
	}
	out.Add("Via", via)
	for _, h := range req.Headers {
		if canonical(h.Name) == "contact" && h.Value == "" {
			h.Value = ua.contact(c)
		}
		out.Headers = append(out.Headers, h)
	}
	if ua.cfg.UserAgent != "" {
		out.Set("User-Agent", ua.cfg.UserAgent)
	}
	tx := &clientTx{ua: ua, key: txKey(branch, req.Method), req: out, raw: out.Marshal(), c: c,
		resp: make(chan *Message, 16), done: make(chan struct{})}
	if req.Method == ACK {
		return tx, c.write(tx.raw)
	}
	ua.mu.Lock()
	ua.clients[tx.key] = tx
	ua.mu.Unlock()
	if err := c.write(tx.raw); err != nil {
		tx.remove()
		return nil, err
	}
	ua.wg.Add(1)
	go tx.run()
	return tx, nil
}

func (tx *clientTx) remove() {
	tx.ua.mu.Lock()
	if tx.ua.clients[tx.key] == tx {
		delete(tx.ua.clients, tx.key)
	}
	tx.ua.mu.Unlock()
}

// run retransmits the request over an unreliable transport and ends the
// transaction when no response arrives in time (timers A, B, E and F).
func (tx *clientTx) run() {
	defer tx.ua.wg.Done()
	interval := timerT1
	retransmit := time.NewTimer(interval)
	defer retransmit.Stop()
	if tx.c.reliable() {
		retransmit.Stop()
	}
	var lost <-chan struct{} // the connection a ringing INVITE went over ended
	if tx.req.Method == INVITE {
		lost = tx.c.done
	}
	timeout := time.NewTimer(timerTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-tx.done:
			if tx.c.reliable() {
				tx.remove()
				return
			}
			// Stay to absorb retransmitted responses (timers D and K).
			select {
			case <-time.After(timerTimeout):
			case <-tx.ua.closed:
			}
			tx.remove()
			return
		case <-tx.ua.closed:
			tx.remove()
			return
		case <-retransmit.C:
			tx.mu.Lock()
			quiet := !tx.provisional
			tx.mu.Unlock()
			if quiet || tx.req.Method != INVITE {
				tx.c.write(tx.raw)
				if interval *= 2; tx.req.Method != INVITE && interval > timerT2 {
					interval = timerT2
				}
				retransmit.Reset(interval)
			}
		case <-lost:
			lost = nil
			tx.take(tx.req.Response(503, "Service Unavailable", ""), false)
		case <-timeout.C:
			tx.mu.Lock()
			waiting := tx.provisional && tx.req.Method == INVITE
			tx.mu.Unlock()
			if waiting {
				continue // an INVITE that is ringing has no time limit here
			}
			if c := tx.c; tx.req.Method == INVITE && c.outbound && time.Since(time.Unix(0, c.heard.Load())) >= timerTimeout {
				// Nothing else came either: the next request, of the next
				// caller maybe, goes over a new connection.
				tx.ua.drop(c, errors.New("sip: no answer to INVITE"))
			}
			// Nothing came: there is no response to acknowledge (section
			// 17.1.1.2).
			tx.take(tx.req.Response(408, "Request Timeout", ""), false)
		}
	}
}

// deliver hands a response that arrived to the transaction.
func (tx *clientTx) deliver(m *Message) { tx.take(m, true) }

// take hands a response to the transaction: one that arrived, or the one
// that stands for none having arrived.
func (tx *clientTx) take(m *Message, arrived bool) {
	tx.mu.Lock()
	if arrived && tx.req.Method == INVITE && m.Status >= 300 {
		tx.c.write(tx.ackFor(m).Marshal())
	}
	if tx.final {
		tx.mu.Unlock()
		if arrived && tx.req.Method == INVITE && m.Status >= 200 && m.Status < 300 {
			// A retransmitted 2xx: the ACK was lost, and each 2xx gets
			// one (section 13.2.2.4).
			if d := tx.ua.dialogFor(m, true); d != nil {
				d.resendACK()
			}
		}
		return
	}
	if tx.req.Method == INVITE {
		// Any response of the INVITE may tell (RFC 6223 section 4.3).
		tx.keep = tx.keep.and(viaKeeping(m))
	}
	sendCancel := false
	if m.Status < 200 {
		sendCancel = tx.cancel && !tx.provisional
		tx.provisional = true
	} else {
		tx.final = true
		close(tx.done)
		if tx.req.Method == INVITE && m.Status < 300 {
			tx.establish(m)
		}
	}
	tx.mu.Unlock()
	select {
	case tx.resp <- m:
	default:
		// A slow reader loses provisional responses only.
		if m.Status >= 200 {
			select {
			case <-tx.resp:
			default:
			}
			tx.resp <- m
		}
	}
	if sendCancel {
		tx.sendCancel()
	}
}

// ackFor builds the ACK for a non-2xx final response (RFC 3261 section
// 17.1.1.3).
func (tx *clientTx) ackFor(resp *Message) *Message {
	ack := &Message{Method: ACK, URI: tx.req.URI}
	ack.Add("Via", tx.req.Get("Via"))
	for _, r := range tx.req.Values("Route") {
		ack.Add("Route", r)
	}
	ack.Add("Max-Forwards", "70")
	ack.Add("From", tx.req.Get("From"))
	ack.Add("To", resp.Get("To"))
	ack.Add("Call-ID", tx.req.Get("Call-ID"))
	seq, _ := tx.req.CSeq()
	ack.Add("CSeq", fmt.Sprintf("%d ACK", seq))
	return ack
}

// Cancel asks the server to stop processing the INVITE. CANCEL may only be
// sent once a provisional response has arrived (RFC 3261 section 9.1).
func (tx *clientTx) Cancel() {
	tx.mu.Lock()
	already := tx.cancel
	tx.cancel = true
	ready := tx.provisional && !tx.final
	tx.mu.Unlock()
	if ready && !already {
		tx.sendCancel()
	}
}

func (tx *clientTx) sendCancel() {
	cancel := &Message{Method: CANCEL, URI: tx.req.URI}
	for _, r := range tx.req.Values("Route") {
		cancel.Add("Route", r)
	}
	cancel.Add("Max-Forwards", "70")
	cancel.Add("From", tx.req.Get("From"))
	cancel.Add("To", tx.req.Get("To"))
	cancel.Add("Call-ID", tx.req.Get("Call-ID"))
	seq, _ := tx.req.CSeq()
	cancel.Add("CSeq", fmt.Sprintf("%d CANCEL", seq))
	via, err := ParseVia(tx.req.Get("Via"))
	if err != nil {
		return
	}
	ctx, done := context.WithTimeout(context.Background(), timerTimeout)
	go func() {
		defer done()
		send := tx.ua.send
		if !tx.c.reliable() {
			// To the server that has the INVITE (RFC 3263 section 4).
			send = func(_ context.Context, m *Message, branch string) (*clientTx, error) {
				return tx.ua.sendOver(tx.c, m, branch)
			}
		}
		if cancelTx, err := send(ctx, cancel, via.Param("branch")); err == nil {
			cancelTx.wait(ctx, nil)
		}
	}()
}

// wait returns the final response. onProvisional is called for each
// provisional one.
func (tx *clientTx) wait(ctx context.Context, onProvisional func(*Message)) (*Message, error) {
	for {
		select {
		case m := <-tx.resp:
			if m.Status >= 200 {
				return m, nil
			}
			if onProvisional != nil {
				onProvisional(m)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tx.ua.closed:
			return nil, errors.New("sip: user agent closed")
		}
	}
}

// roundTrip sends req to the server and returns the final response, answering
// one digest challenge of the server's: the password is for no other. nextSeq
// gives the CSeq number for the repeated request.
func (ua *UA) roundTrip(ctx context.Context, req *Message, nextSeq func() uint32, onTx func(*clientTx), onProvisional func(*Message)) (*Message, error) {
	return ua.exchange(ctx, ua.send, req, nextSeq, onTx, onProvisional)
}

// exchange is roundTrip with what sends the request.
func (ua *UA) exchange(ctx context.Context, send func(context.Context, *Message, string) (*clientTx, error), req *Message, nextSeq func() uint32, onTx func(*clientTx), onProvisional func(*Message)) (*Message, error) {
	for attempt := 0; ; attempt++ {
		tx, err := send(ctx, req, "")
		if err != nil {
			return nil, err
		}
		if onTx != nil {
			onTx(tx)
		}
		resp, err := tx.wait(ctx, onProvisional)
		if err != nil {
			return nil, err
		}
		if (resp.Status != 401 && resp.Status != 407) || ua.cfg.Password == "" || tx.other || attempt >= 2 {
			return resp, nil
		}
		challengeHeader, answerHeader := "WWW-Authenticate", "Authorization"
		if resp.Status == 407 {
			challengeHeader, answerHeader = "Proxy-Authenticate", "Proxy-Authorization"
		}
		ch, err := PickChallenge(resp.Fields(challengeHeader))
		if err != nil || (attempt > 0 && !ch.Stale) {
			return resp, nil // the credentials were refused
		}
		next := &Message{Method: req.Method, URI: req.URI, Body: req.Body}
		for _, h := range req.Headers {
			switch canonical(h.Name) {
			case "authorization", "proxy-authorization":
			case "cseq":
				next.Add("CSeq", fmt.Sprintf("%d %s", nextSeq(), req.Method))
			default:
				next.Headers = append(next.Headers, h)
			}
		}
		next.Add(answerHeader, ch.Authorize(ua.cfg.Username, ua.cfg.Password, req.Method, req.URI, 1, randomHex(8)))
		req = next
	}
}

// ---- server transactions ----

type serverTx struct {
	ua  *UA
	key string
	req *Message
	c   *conn

	mu    sync.Mutex
	last  []byte
	final bool
	other *conn         // where responses go since c has ended
	known bool          // the request is from the server or proved the trunk's credentials
	acked chan struct{} // closed by the ACK of a final response that is no 2xx
	once  sync.Once
}

func (tx *serverTx) respond(m *Message) {
	if tx.ua.cfg.UserAgent != "" {
		m.Set("Server", tx.ua.cfg.UserAgent)
	}
	raw := m.Marshal()
	tx.mu.Lock()
	if tx.final {
		tx.mu.Unlock()
		return
	}
	tx.last = raw
	if m.Status >= 200 {
		tx.final = true
		// Stay to answer retransmitted requests (timers H and J).
		time.AfterFunc(timerTimeout, func() {
			tx.ua.mu.Lock()
			delete(tx.ua.servers, tx.key)
			tx.ua.mu.Unlock()
		})
	}
	tx.mu.Unlock()
	tx.write(raw)
	if tx.req.Method == INVITE && m.Status >= 300 && !tx.c.reliable() {
		go tx.repeat(raw)
	}
}

// write sends a response over the connection the request came from. If that
// has ended, it goes over a new one to where the request came from and the
// port its Via names, or else to the host the Via names (RFC 3261 section
// 18.2.2). That host is for who is known to name: others could have this side
// connect to whom they like.
func (tx *serverTx) write(raw []byte) {
	tx.mu.Lock()
	c := tx.c
	if tx.other != nil {
		c = tx.other
	}
	tx.mu.Unlock()
	if c.write(raw) == nil || !c.reliable() {
		return
	}
	via, err := ParseVia(tx.req.Values("Via")[0])
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), otherTimeout)
	defer cancel()
	from := tx.c.remoteIP()
	hosts := []string{hostString(from)}
	if tx.known {
		hosts = append(hosts, via.Host)
	}
	for _, host := range hosts {
		if c, err = tx.ua.reach(ctx, URI{Host: host, Port: via.Port}, from, nil); err == nil && c.write(raw) == nil {
			tx.mu.Lock()
			tx.other = c
			tx.mu.Unlock()
			return
		}
	}
	tx.ua.log.Debug("a response could not be sent", "error", fmt.Sprint(err))
}

// repeat sends the final response that refuses an INVITE again and again
// over an unreliable transport until its ACK arrives (RFC 3261 section
// 17.2.1, timers G and H).
func (tx *serverTx) repeat(raw []byte) {
	interval := timerT1
	end := time.NewTimer(timerTimeout)
	defer end.Stop()
	for {
		select {
		case <-time.After(interval):
			tx.c.write(raw)
			if interval *= 2; interval > timerT2 {
				interval = timerT2
			}
		case <-tx.acked:
			return
		case <-end.C:
			return
		case <-tx.ua.closed:
			return
		}
	}
}

func (tx *serverTx) reply(status int, reason string) {
	tx.respond(tx.req.Response(status, reason, randomHex(4)))
}

// ---- receiving ----

func (ua *UA) receive(m *Message, c *conn) {
	via, err := ParseVia(m.Values("Via")[0])
	if err != nil {
		return
	}
	branch := via.Param("branch")
	if !m.IsRequest() {
		_, method := m.CSeq()
		ua.mu.Lock()
		tx := ua.clients[txKey(branch, method)]
		ua.mu.Unlock()
		if tx != nil {
			tx.deliver(m)
		} else if method == INVITE && m.Status >= 200 && m.Status < 300 {
			// A retransmitted 2xx: the ACK was lost.
			if d := ua.dialogFor(m, true); d != nil {
				d.resendACK()
			}
		}
		return
	}

	if ip, port := c.remote(); ip != nil {
		// Over UDP the response goes to the port the request came from if
		// the request asks for that, and to the port it names if not (RFC
		// 3261 section 18.2.2).
		if rport := m.Received(ip, port); !rport && c.stream == nil {
			to := via.Port
			if to == 0 {
				to = 5060
			}
			c = &conn{ua: ua, raddr: &net.UDPAddr{IP: ip, Port: to, Zone: c.raddr.Zone}}
		}
	}
	key := txKey(branch, m.Method) + "|" + via.Host + ":" + strconv.Itoa(via.Port)
	ua.mu.Lock()
	tx := ua.servers[key]
	if tx == nil && m.Method != ACK {
		tx = &serverTx{ua: ua, key: key, req: m, c: c, acked: make(chan struct{})}
		ua.servers[key] = tx
		ua.mu.Unlock()
		ua.handle(tx)
		return
	}
	ua.mu.Unlock()
	if tx == nil {
		// An ACK for a 2xx is its own transaction and goes to the dialog.
		if d := ua.dialogFor(m, false); d != nil {
			d.gotACK(m)
		}
		return
	}
	if m.Method == ACK {
		// The ACK of a non-2xx final response ends the transaction. A peer
		// that reuses the INVITE's branch for the ACK of a 2xx ends up here
		// too.
		tx.once.Do(func() { close(tx.acked) })
		if d := ua.dialogFor(m, false); d != nil {
			d.gotACK(m)
		}
		return
	}
	tx.mu.Lock()
	last := tx.last
	tx.mu.Unlock()
	if last != nil {
		c.write(last) // a retransmitted request gets the same response again
	}
}

// dialogFor finds the dialog a message belongs to. fromLocal says the
// message's From header is the local side, as in responses to our requests.
func (ua *UA) dialogFor(m *Message, fromLocal bool) *Call {
	from, err1 := ParseAddr(m.Get("From"))
	to, err2 := ParseAddr(m.Get("To"))
	if err1 != nil || err2 != nil {
		return nil
	}
	local, remote := to.Param("tag"), from.Param("tag")
	if fromLocal {
		local, remote = remote, local
	}
	ua.mu.Lock()
	defer ua.mu.Unlock()
	return ua.dialogs[m.Get("Call-ID")+"|"+local+"|"+remote]
}

// authenticate tells whether a request that came another way than over the
// connection this side opened proves the trunk's credentials (RFC 3261
// section 22), and answers it if it does not.
func (ua *UA) authenticate(tx *serverTx) bool {
	m := tx.req
	if ua.auth == nil {
		ua.log.Warn("request refused: there are no credentials to ask it for", "method", m.Method, "from", tx.c.remoteIP().String())
		tx.reply(403, "Forbidden")
		return false
	}
	ok, stale := ua.auth.Verify(m.Fields("Authorization"), m.Method, m.URI)
	if !ok {
		r := m.Response(401, "Unauthorized", randomHex(4))
		for _, ch := range ua.auth.Challenges(stale) {
			r.Add("WWW-Authenticate", ch)
		}
		tx.dismiss(r)
	}
	return ok
}

// dismiss answers a request of who may be anyone: once, and nothing of the
// request is kept (RFC 3261 section 26.3.2.4).
func (tx *serverTx) dismiss(r *Message) {
	ua := tx.ua
	ua.mu.Lock()
	delete(ua.servers, tx.key)
	ua.mu.Unlock()
	if ua.cfg.UserAgent != "" {
		r.Set("Server", ua.cfg.UserAgent)
	}
	tx.c.write(r.Marshal())
}

func (ua *UA) handle(tx *serverTx) {
	m := tx.req
	if m.Method == CANCEL {
		via, _ := ParseVia(m.Values("Via")[0])
		inviteKey := txKey(via.Param("branch"), INVITE) + "|" + via.Host + ":" + strconv.Itoa(via.Port)
		ua.mu.Lock()
		in := ua.incoming[inviteKey]
		ua.mu.Unlock()
		if in == nil {
			tx.reply(481, "Call/Transaction Does Not Exist")
			return
		}
		tx.reply(200, "OK")
		in.cancel()
		return
	}
	if to, err := ParseAddr(m.Get("To")); err == nil && to.Param("tag") != "" {
		if d := ua.dialogFor(m, false); d == nil {
			// BYE ends a call that is not answered yet too (section 15).
			if in := ua.ringing(m, to.Param("tag")); in != nil && m.Method == BYE {
				tx.reply(200, "OK")
				in.cancel()
				return
			}
			tx.dismiss(m.Response(481, "Call/Transaction Does Not Exist", ""))
		} else if !ua.unsupported(tx) {
			d.handle(tx)
		}
		return
	}
	if !tx.c.outbound && !ua.authenticate(tx) {
		return
	}
	tx.known = true
	if ua.unsupported(tx) {
		return
	}
	switch m.Method {
	case OPTIONS:
		r := m.Response(200, "OK", randomHex(4))
		r.Add("Allow", ua.allow)
		r.Add("Accept", "application/sdp")
		tx.respond(r)
	case INVITE:
		ua.newIncoming(tx)
	case MESSAGE:
		if ua.cfg.OnMessage == nil {
			ua.notAllowed(tx)
			return
		}
		from, _ := ParseAddr(m.Get("From"))
		target, _ := ParseURI(m.URI)
		status := ua.cfg.OnMessage(from, target.User, m.Get("Content-Type"), m.Body)
		tx.reply(status, ReasonPhrase(status))
	default:
		ua.notAllowed(tx)
	}
}

// ringing returns the call that is not answered yet of a request within its
// early dialog, or nil.
func (ua *UA) ringing(m *Message, tag string) *Incoming {
	from, err := ParseAddr(m.Get("From"))
	if err != nil {
		return nil
	}
	ua.mu.Lock()
	defer ua.mu.Unlock()
	for _, in := range ua.incoming {
		if in.toTag == tag && in.Request.Get("Call-ID") == m.Get("Call-ID") && in.From.Param("tag") == from.Param("tag") {
			return in
		}
	}
	return nil
}

// unsupported refuses a request that requires an extension, and reports
// whether it did: this side has none (RFC 3261 section 8.2.2.3).
func (ua *UA) unsupported(tx *serverTx) bool {
	required := tx.req.Values("Require")
	if len(required) == 0 {
		return false
	}
	r := tx.req.Response(420, "Bad Extension", randomHex(4))
	r.Add("Unsupported", strings.Join(required, ", "))
	tx.respond(r)
	return true
}

// notAllowed refuses a request whose method this side does not take.
func (ua *UA) notAllowed(tx *serverTx) {
	r := tx.req.Response(405, "Method Not Allowed", randomHex(4))
	r.Add("Allow", ua.allow)
	tx.respond(r)
}

// ReasonPhrase returns the usual reason phrase of a status.
func ReasonPhrase(status int) string {
	switch status {
	case 200:
		return "OK"
	case 202:
		return "Accepted"
	case 400:
		return "Bad Request"
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 408:
		return "Request Timeout"
	case 410:
		return "Gone"
	case 415:
		return "Unsupported Media Type"
	case 420:
		return "Bad Extension"
	case 480:
		return "Temporarily Unavailable"
	case 484:
		return "Address Incomplete"
	case 486:
		return "Busy Here"
	case 487:
		return "Request Terminated"
	case 488:
		return "Not Acceptable Here"
	case 500:
		return "Server Internal Error"
	case 501:
		return "Not Implemented"
	case 502:
		return "Bad Gateway"
	case 503:
		return "Service Unavailable"
	case 504:
		return "Server Time-out"
	case 603:
		return "Decline"
	}
	return "Status " + strconv.Itoa(status)
}

// ---- registration ----

// instanceID is a stable identifier of this user agent for the
// "+sip.instance" Contact parameter (RFC 5626 section 4.1).
func (ua *UA) instanceID() string {
	h := sha256.Sum256([]byte(ua.cfg.Username + "@" + ua.cfg.Domain))
	h[6] = h[6]&0x0f | 0x50
	h[8] = h[8]&0x3f | 0x80
	return fmt.Sprintf("<urn:uuid:%x-%x-%x-%x-%x>", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// register sends one REGISTER and returns the lifetime the server granted.
func (ua *UA) register(ctx context.Context, expires time.Duration) (time.Duration, error) {
	c, err := ua.flow(ctx)
	if err != nil {
		return 0, err
	}
	aor := "<" + ua.uri(ua.cfg.Username) + ">"
	nextSeq := func() uint32 {
		ua.mu.Lock()
		defer ua.mu.Unlock()
		ua.regSeq++
		return ua.regSeq
	}
	req := &Message{Method: REGISTER, URI: (URI{Scheme: "sip", Host: ua.cfg.Domain}).String()}
	req.Add("Max-Forwards", "70")
	req.Add("From", aor+";tag="+randomHex(6))
	req.Add("To", aor)
	req.Add("Call-ID", ua.regCallID)
	req.Add("CSeq", fmt.Sprintf("%d REGISTER", nextSeq()))
	// The registrar is to reach this side over the flow the request came on.
	req.Add("Supported", "path, outbound")
	req.Add("Contact", strings.Replace(ua.contact(c), ">", ";ob>", 1)+`;reg-id=1;+sip.instance="`+ua.instanceID()+`"`)
	req.Add("Expires", strconv.Itoa(int(expires.Seconds())))
	req.Add("Allow", ua.allow)
	resp, err := ua.roundTrip(ctx, req, nextSeq, nil, nil)
	if c.outbound && (err != nil || resp.Status == 408) {
		// Nothing comes over it: the next request goes over a new one.
		ua.drop(c, errors.New("sip: no answer to REGISTER"))
	}
	if err != nil {
		return 0, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		return 0, refusal(resp)
	}
	if k := keepingOf(resp); k != ua.setKeeping(k) {
		select {
		case c.told <- struct{}{}:
		default:
		}
	}
	granted := expires
	if v := resp.Get("Expires"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			granted = time.Duration(n) * time.Second
		}
	}
	// Of the contacts that are registered, the one this request gave tells
	// how long it stays (RFC 3261 section 10.2.4).
	mine, _ := ParseAddr(ua.contact(c))
	// A server may show another address in it: the instance tells then.
	found := false
	for _, v := range resp.Values("Contact") {
		a, err := ParseAddr(v)
		if err != nil {
			continue
		}
		same := a.URI.User == mine.URI.User && strings.EqualFold(a.URI.Host, mine.URI.Host) && a.URI.Port == mine.URI.Port
		if !same && (found || a.Param("+sip.instance") != ua.instanceID()) {
			continue
		}
		if n, err := strconv.Atoi(a.Param("expires")); err == nil {
			granted, found = time.Duration(n)*time.Second, found || same
		}
	}
	return granted, nil
}

// The times of RFC 5626 section 4.5 for forming a flow again: the base time
// when no flow is left, and the most that is waited.
var (
	recoveryBase = 30 * time.Second
	recoveryMax  = 1800 * time.Second
)

// recoveryWait returns how long to wait before registering again after the
// given number of failures in a row: a random time between half and all of
// the base time doubled for each failure, up to the maximum.
func recoveryWait(failures int) time.Duration {
	upper := recoveryMax
	if failures < 16 && recoveryBase<<failures < recoveryMax {
		upper = recoveryBase << failures
	}
	return upper - upTo(upper/2)
}

func (ua *UA) registerLoop() {
	defer ua.wg.Done()
	registered := false
	set := func(v bool) {
		if v != registered {
			registered = v
			ua.log.Info("registration", "registered", v)
			if ua.cfg.OnRegistered != nil {
				ua.cfg.OnRegistered(v)
			}
		}
	}
	failures := 0
	var formed time.Time // when the flow was registered over; zero without one
	answered := false    // keep-alives are in use on it: the server answers them
	// ended takes the end of the flow, and reports whether it was a success:
	// a keep-alive was answered on it, or if none are in use, it stood for the
	// base time (RFC 5626 section 4.5).
	ended := func() (success bool) {
		set(false)
		if success = ua.kept.Swap(false); !answered {
			success = !formed.IsZero() && time.Since(formed) >= recoveryBase
		}
		if formed = (time.Time{}); success {
			failures = 0
		}
		return success
	}
	for {
		// A loss that was told before this attempt does not concern it.
		select {
		case <-ua.flowLost:
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), timerTimeout)
		granted, err := ua.register(ctx, ua.cfg.Expires)
		cancel()
		lost := ua.flowLost
		var wait time.Duration
		if err != nil {
			ended()
			failures++
			lost, wait = nil, recoveryWait(failures) // also when the server closes the connection
			var refused *StatusError
			if errors.As(err, &refused) && refused.RetryAfter > wait {
				wait = refused.RetryAfter
			}
			ua.log.Warn("registration failed", "error", err.Error(), "again_in", wait.Round(time.Second).String())
		} else {
			set(true)
			if answered = ua.keeping().answered; formed.IsZero() {
				formed = time.Now()
			}
			// Refresh well before the registration expires.
			if wait = granted / 2; wait < 5*time.Second {
				wait = 5 * time.Second
			}
		}
		select {
		case <-ua.closed:
			return
		case <-time.After(wait):
			continue
		case <-lost:
		}
		if ended() {
			continue
		}
		failures++
		wait = recoveryWait(failures)
		ua.log.Warn("the flow was lost soon after the registration", "again_in", wait.Round(time.Second).String())
		select {
		case <-ua.closed:
			return
		case <-time.After(wait):
		}
	}
}

// ---- MESSAGE ----

// SendMessage sends a text to user with the MESSAGE method.
// from is the user part of the sender's address; a sender without one is
// anonymous, and shown by name if it has one.
func (ua *UA) SendMessage(ctx context.Context, from, name, to, contentType string, body []byte) error {
	seq := uint32(1)
	req := &Message{Method: MESSAGE, URI: ua.requestURI(to), Body: body}
	req.Add("Max-Forwards", "70")
	req.Add("From", ua.from(from, name)+";tag="+randomHex(6))
	req.Add("To", "<"+ua.uri(to)+">")
	req.Add("Call-ID", randomHex(16))
	req.Add("CSeq", "1 MESSAGE")
	req.Add("Content-Type", contentType)
	resp, err := ua.roundTrip(ctx, req, func() uint32 { seq++; return seq }, nil, nil)
	if err != nil {
		return err
	}
	ua.learn(MESSAGE, resp, true)
	if resp.Status < 200 || resp.Status > 299 {
		return refusal(resp)
	}
	return nil
}

// StatusError is a final response that refuses a request.
type StatusError struct {
	Status     int
	Reason     string
	Cause      string        // the Reason header, which says more (RFC 3326); empty if none
	RetryAfter time.Duration // the Retry-After header; 0 if none
}

// refusal returns the error for a final response that refuses a request.
func refusal(resp *Message) *StatusError {
	e := &StatusError{Status: resp.Status, Reason: resp.Reason, Cause: resp.Get("Reason")}
	// "Retry-After: 120 (in a meeting);duration=60": the seconds come first
	// (RFC 3261 section 20.33).
	seconds, _, _ := strings.Cut(strings.TrimSpace(resp.Get("Retry-After")), " ")
	seconds, _, _ = strings.Cut(seconds, ";")
	seconds, _, _ = strings.Cut(seconds, "(")
	if n, err := strconv.Atoi(seconds); err == nil && n > 0 {
		e.RetryAfter = time.Duration(n) * time.Second
	}
	return e
}

func (e *StatusError) Error() string { return fmt.Sprintf("sip: %d %s", e.Status, e.Reason) }
