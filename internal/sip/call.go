package sip

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Call is an established dialog (RFC 3261 section 12).
type Call struct {
	ua *UA

	callID, localTag, remoteTag string
	local, remote               string // From/To header values of requests this side sends
	target                      string // the remote target
	routes                      []string
	keep                        keeping // what the peer told about keep-alives for this call

	// RemoteSDP is the session description of the other side. Of a call that
	// was taken with an offer it is what AwaitAnswer returned.
	RemoteSDP []byte
	// Source is the address the other side's messages came from when the
	// call was set up.
	Source   net.IP
	localSDP []byte

	mu        sync.Mutex
	localSeq  uint32
	remoteSeq uint32
	ack       *Message // UAC: the ACK of the 2xx, kept to answer retransmissions
	ackBranch string   // the branch it went with: each copy is the same request
	called    bool     // this side took the call
	leaving   bool     // it is to be ended once its ACK is there
	acked     chan struct{}
	ackOnce   sync.Once

	sending sync.Mutex // held while a request is sent
	astray  string     // the URI that requests could not be sent to

	done     chan struct{}
	doneOnce sync.Once
	reason   string
}

func (d *Call) key() string { return d.callID + "|" + d.localTag + "|" + d.remoteTag }

// Done is closed when the call has ended, by either side.
func (d *Call) Done() <-chan struct{} { return d.done }

// Reason says why the call ended, once Done is closed.
func (d *Call) Reason() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reason
}

func (d *Call) end(reason string) {
	d.doneOnce.Do(func() {
		d.mu.Lock()
		d.reason = reason
		d.mu.Unlock()
		d.ua.mu.Lock()
		delete(d.ua.dialogs, d.key())
		d.ua.mu.Unlock()
		close(d.done)
	})
}

func (d *Call) nextSeq() uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.localSeq++
	return d.localSeq
}

// request builds a request within the dialog (RFC 3261 section 12.2.1.1).
func (d *Call) request(method string, seq uint32) *Message {
	d.mu.Lock()
	m := &Message{Method: method, URI: d.target}
	d.mu.Unlock()
	for _, r := range d.routes {
		m.Add("Route", r)
	}
	m.Add("Max-Forwards", "70")
	m.Add("From", d.local)
	m.Add("To", d.remote)
	m.Add("Call-ID", d.callID)
	m.Add("CSeq", fmt.Sprintf("%d %s", seq, method))
	return m
}

// Bye ends the call.
func (d *Call) Bye(ctx context.Context) error {
	select {
	case <-d.done:
		return nil
	default:
	}
	// The called side may not say BYE before it has the ACK (RFC 3261 section
	// 15): awaitACK does then.
	d.mu.Lock()
	if d.called && !isClosed(d.acked) {
		d.leaving = true
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	return d.bye(ctx)
}

func (d *Call) bye(ctx context.Context) error {
	defer d.end("local hangup")
	req := d.request(BYE, d.nextSeq())
	_, err := d.ua.exchange(ctx, d.send, req, d.nextSeq, nil, nil)
	return err
}

// send sends a request within the dialog to the first of its route set, or
// if there is none, to where the peer says it is (RFC 3261 section 8.1.2). A
// side that is registered sends everything over the connection it is
// registered over, and what cannot be sent to the peer goes to the server.
func (d *Call) send(ctx context.Context, req *Message, branch string) (*clientTx, error) {
	if d.ua.cfg.Register {
		return d.ua.send(ctx, req, branch)
	}
	next := req.URI
	if len(d.routes) > 0 {
		next = d.routes[0]
	}
	d.sending.Lock()
	defer d.sending.Unlock()
	if d.astray == next {
		return d.ua.send(ctx, req, branch)
	}
	flow, _ := d.ua.flow(ctx)
	a, err := ParseAddr(next)
	if err == nil {
		var c *conn
		if c, err = d.ua.reach(ctx, a.URI, d.Source, flow); err == nil && !c.outbound {
			var tx *clientTx
			if tx, err = d.ua.sendOver(c, req, branch); err == nil {
				tx.other = c != flow && !c.remoteIP().Equal(d.Source)
				return tx, nil
			}
		}
	}
	if err != nil {
		d.astray = next
		d.ua.log.Debug("the peer is not where it says", "reason", err.Error())
	}
	return d.ua.send(ctx, req, branch)
}

func (d *Call) resendACK() {
	d.mu.Lock()
	ack, branch := d.ack, d.ackBranch
	d.mu.Unlock()
	if ack != nil {
		d.ua.wg.Add(1)
		go func() { // what called this reads what arrives
			defer d.ua.wg.Done()
			d.send(context.Background(), ack, branch)
		}()
	}
}

// gotACK takes the ACK of the 2xx, with the answer if the 2xx had the offer.
func (d *Call) gotACK(m *Message) {
	d.ackOnce.Do(func() {
		d.mu.Lock()
		if len(d.RemoteSDP) == 0 {
			d.RemoteSDP = m.Body
		}
		d.mu.Unlock()
		close(d.acked)
	})
}

// AwaitAnswer waits for the ACK of a call that was taken with an offer, and
// returns the answer it carries.
func (d *Call) AwaitAnswer(ctx context.Context) ([]byte, error) {
	select {
	case <-d.acked:
	case <-d.done:
		return nil, errors.New("sip: the call ended before its ACK")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if len(d.RemoteSDP) == 0 {
		return nil, errors.New("sip: the ACK has no answer to the offer")
	}
	return d.RemoteSDP, nil
}

// handle answers a request received within the dialog.
func (d *Call) handle(tx *serverTx) {
	m := tx.req
	seq, _ := m.CSeq()
	d.mu.Lock()
	stale := d.remoteSeq != 0 && seq <= d.remoteSeq
	if !stale {
		d.remoteSeq = seq
	}
	d.mu.Unlock()
	if stale {
		tx.reply(500, "Server Internal Error") // an out-of-order request (section 12.2.2)
		return
	}
	switch m.Method {
	case BYE:
		tx.reply(200, "OK")
		d.end("remote hangup")
	case INVITE:
		// A re-INVITE. One that describes the session as it is, or leaves
		// the description to this side, is answered with this side's. One
		// that would change the session is refused, and the session stays
		// as it is (RFC 3261 section 14.2).
		d.mu.Lock()
		changes := len(m.Body) > 0 && !bytes.Equal(m.Body, d.RemoteSDP)
		if contact, err := parseTarget(m.Get("Contact")); err == nil && !changes {
			d.target = contact.URI.String() // where the peer is reached from now on (section 12.2.2)
		}
		d.mu.Unlock()
		if changes {
			tx.reply(488, "Not Acceptable Here")
			return
		}
		r := m.Response(200, "OK", "")
		r.Add("Contact", d.ua.contact(tx.c))
		r.Add("Allow", d.ua.allow)
		r.Add("Content-Type", "application/sdp")
		r.Body = d.localSDP
		tx.respond(r)
	case OPTIONS:
		r := m.Response(200, "OK", "")
		r.Add("Allow", d.ua.allow)
		tx.respond(r)
	default:
		r := m.Response(405, "Method Not Allowed", "")
		r.Add("Allow", d.ua.allow)
		tx.respond(r)
	}
}

// Invite calls to with the session description offer and returns once the
// call is answered. from is the user part of the caller's address, empty if
// the caller has none. Cancelling
// ctx gives the call up. onProgress, if not nil, is called with the status of
// each provisional response.
func (ua *UA) Invite(ctx context.Context, from, to string, offer []byte, onProgress func(status int)) (*Call, error) {
	callID, localTag := randomHex(16), randomHex(6)
	seq := uint32(1)
	req := &Message{Method: INVITE, URI: ua.requestURI(to), Body: offer}
	req.Add("Max-Forwards", "70")
	req.Add("From", ua.from(from, "")+";tag="+localTag)
	req.Add("To", "<"+ua.uri(to)+">")
	req.Add("Call-ID", callID)
	req.Add("CSeq", "1 INVITE")
	req.Add("Contact", "")
	req.Add("Allow", ua.allow)
	req.Add("Content-Type", "application/sdp")

	// The transaction outlives ctx: after a CANCEL the final response still
	// has to be taken, and a 2xx that crossed the CANCEL has to be ended.
	txCtx, stop := context.WithCancel(context.Background())
	defer stop()
	var mu sync.Mutex
	var current *clientTx
	cancelled := false
	go func() {
		select {
		case <-ctx.Done():
			mu.Lock()
			cancelled = true
			tx := current
			mu.Unlock()
			if tx != nil {
				tx.Cancel()
			}
			select {
			case <-time.After(timerTimeout):
				stop()
			case <-txCtx.Done():
			}
		case <-txCtx.Done():
		}
	}()
	resp, err := ua.roundTrip(txCtx, req, func() uint32 { seq++; return seq },
		func(tx *clientTx) {
			mu.Lock()
			current = tx
			gone := cancelled
			mu.Unlock()
			if gone {
				tx.Cancel()
			}
		},
		func(m *Message) {
			if onProgress != nil && m.Status > 100 {
				onProgress(m.Status)
			}
		})
	mu.Lock()
	tx := current
	mu.Unlock()
	var d *Call
	if tx != nil {
		if err != nil {
			// Nobody waits any more: the transaction ends (section 9.1).
			tx.take(tx.req.Response(408, "Request Timeout", ""), false)
		}
		d = tx.answered()
	}
	if d == nil {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			return nil, err
		case resp.Status < 300:
			return nil, errors.New("sip: the answer does not say whose it is")
		}
		return nil, refusal(resp)
	}

	d.Source = tx.c.remoteIP()
	ack := d.request(ACK, seq)
	branch := "z9hG4bK" + randomHex(12)
	d.mu.Lock()
	d.ack, d.ackBranch = ack, branch
	d.mu.Unlock()
	if _, err := d.send(context.Background(), ack, branch); err != nil {
		d.end("ACK failed")
		return nil, err
	}
	if ctx.Err() != nil {
		// The answer crossed the CANCEL: the call exists and must be ended.
		byeCtx, cancel := context.WithTimeout(context.Background(), timerTimeout)
		defer cancel()
		d.Bye(byeCtx)
		return nil, ctx.Err()
	}
	return d, nil
}

// Incoming is a call offered by the peer that has not been answered yet.
type Incoming struct {
	ua  *UA
	tx  *serverTx
	key string

	// From is the caller; To is the user part of the address called.
	From Addr
	To   string
	// Offer is the caller's session description. If it is empty, the caller
	// leaves the offer to this side (RFC 3261 section 13.2.1).
	Offer []byte
	// Request is the INVITE.
	Request *Message
	// Source is the address the INVITE came from.
	Source net.IP

	toTag    string
	canceled chan struct{}
	finished sync.Once // answered, refused or canceled
}

func (ua *UA) newIncoming(tx *serverTx) {
	if ua.cfg.OnInvite == nil {
		tx.reply(480, "Temporarily Unavailable")
		return
	}
	m := tx.req
	from, err := ParseAddr(m.Get("From"))
	target, err2 := ParseURI(m.URI)
	// The Contact is where the caller is reached for the rest of the call
	// (RFC 3261 section 8.1.1.8).
	_, err3 := parseTarget(m.Get("Contact"))
	if err != nil || err2 != nil || err3 != nil {
		tx.reply(400, "Bad Request")
		return
	}
	in := &Incoming{ua: ua, tx: tx, key: tx.key, From: from, To: target.User, Offer: m.Body, Request: m, Source: tx.c.remoteIP(),
		toTag: randomHex(6), canceled: make(chan struct{})}
	ua.mu.Lock()
	ua.incoming[in.key] = in
	ua.mu.Unlock()
	tx.respond(m.Response(100, "Trying", ""))
	go ua.cfg.OnInvite(in)
}

func (in *Incoming) forget() {
	in.ua.mu.Lock()
	delete(in.ua.incoming, in.key)
	in.ua.mu.Unlock()
}

// Canceled is closed when the caller gave up before the call was answered.
func (in *Incoming) Canceled() <-chan struct{} { return in.canceled }

// cancel ends the call for a CANCEL, unless it has been answered or refused
// already: then the CANCEL changes nothing (RFC 3261 section 9.2).
func (in *Incoming) cancel() {
	in.finished.Do(func() {
		in.forget()
		in.tx.respond(in.tx.req.Response(487, "Request Terminated", in.toTag))
		close(in.canceled)
	})
}

// Ringing tells the caller that the called party is being alerted.
func (in *Incoming) Ringing() {
	r := in.tx.req.Response(180, "Ringing", in.toTag)
	r.Add("Contact", in.ua.contact(in.tx.c))
	in.tx.respond(r)
}

// Reject refuses the call, with the headers that say more about why.
func (in *Incoming) Reject(status int, reason string, headers ...Header) {
	in.finished.Do(func() {
		in.forget()
		r := in.tx.req.Response(status, reason, in.toTag)
		for _, h := range headers {
			r.Add(h.Name, h.Value)
		}
		in.tx.respond(r)
	})
}

// Answer accepts the call with the session description answer, which is an
// offer if the caller made none: AwaitAnswer then returns what it is
// answered.
func (in *Incoming) Answer(answer []byte) (*Call, error) {
	var d *Call
	err := errors.New("sip: call already finished")
	in.finished.Do(func() {
		in.forget()
		m := in.tx.req
		seq, _ := m.CSeq()
		r := m.Response(200, "OK", in.toTag)
		willing(m, r)
		r.Add("Contact", in.ua.contact(in.tx.c))
		r.Add("Allow", in.ua.allow)
		r.Add("Content-Type", "application/sdp")
		r.Body = answer
		d = &Call{ua: in.ua, callID: m.Get("Call-ID"), localTag: in.toTag, remoteTag: in.From.Param("tag"),
			local: r.Get("To"), remote: m.Get("From"), target: m.URI,
			routes: m.Values("Record-Route"), RemoteSDP: in.Offer, Source: in.Source, localSDP: answer,
			remoteSeq: seq, called: true, acked: make(chan struct{}), done: make(chan struct{})}
		if contact, e := parseTarget(m.Get("Contact")); e == nil {
			d.target = contact.URI.String()
		}
		in.ua.mu.Lock()
		in.ua.dialogs[d.key()] = d
		in.ua.mu.Unlock()
		in.tx.respond(r)
		err = nil
		in.ua.wg.Add(1)
		go d.awaitACK(in.tx, r.Marshal())
	})
	return d, err
}

// awaitACK retransmits the 2xx, over any transport, until the ACK arrives,
// and ends the call if it never does (RFC 3261 section 13.3.1.4), or if this
// side wants to.
func (d *Call) awaitACK(tx *serverTx, raw []byte) {
	defer d.ua.wg.Done()
	interval := timerT1
	deadline := time.After(timerTimeout)
	for {
		retransmit := time.After(interval)
		select {
		case <-d.acked:
			d.mu.Lock()
			leaving := d.leaving
			d.mu.Unlock()
			if leaving {
				d.byeNow()
			}
			return
		case <-d.done:
			return
		case <-d.ua.closed:
			return
		case <-retransmit:
			tx.write(raw)
			if interval *= 2; interval > timerT2 {
				interval = timerT2
			}
		case <-deadline:
			d.byeNow()
			return
		}
	}
}

func (d *Call) byeNow() {
	ctx, cancel := context.WithTimeout(context.Background(), timerTimeout)
	defer cancel()
	d.bye(ctx)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// establish makes the dialog of an INVITE that resp, a 2xx, answers. It is
// called as the response is read, so that a request the peer sends within
// the dialog right after it finds the dialog there.
func (tx *clientTx) establish(resp *Message) {
	to, err := ParseAddr(resp.Get("To"))
	from, err2 := ParseAddr(tx.req.Get("From"))
	if err != nil || err2 != nil {
		return
	}
	seq, _ := tx.req.CSeq()
	d := &Call{ua: tx.ua, callID: tx.req.Get("Call-ID"), localTag: from.Param("tag"), remoteTag: to.Param("tag"),
		local: tx.req.Get("From"), remote: resp.Get("To"), target: tx.req.URI,
		RemoteSDP: resp.Body, localSDP: tx.req.Body, localSeq: seq, keep: tx.keep,
		acked: make(chan struct{}), done: make(chan struct{})}
	if contact, err := parseTarget(resp.Get("Contact")); err == nil {
		d.target = contact.URI.String()
	}
	rr := resp.Values("Record-Route")
	for i := len(rr) - 1; i >= 0; i-- {
		d.routes = append(d.routes, rr[i])
	}
	tx.ua.mu.Lock()
	tx.ua.dialogs[d.key()] = d
	tx.ua.mu.Unlock()
	tx.dialog = d
}

// answered returns the dialog of the INVITE, or nil if no 2xx answered it.
func (tx *clientTx) answered() *Call {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.dialog
}
