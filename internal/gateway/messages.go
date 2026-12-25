package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/in-jun/modem-sip-gateway/internal/at"
	"github.com/in-jun/modem-sip-gateway/internal/mms"
	"github.com/in-jun/modem-sip-gateway/internal/number"
	"github.com/in-jun/modem-sip-gateway/internal/pdu"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

const (
	// outboxSize is how many texts, and how many multimedia messages, may
	// wait to be sent.
	outboxSize = 32
	// redeliver is how often a text that could not be delivered is tried
	// again.
	redeliver = time.Minute
)

// finishWait is how long a message that is being sent is gone on with after
// a stop: with the command that is under way then, up to four minutes.
const finishWait = time.Minute

// finishing returns a context that ends finishWait after ctx does, for what
// would be left half done if it ended with it.
func finishing(ctx context.Context) (context.Context, func()) {
	late, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(finishWait, cancel) })
	return late, func() { stop(); cancel() }
}

// partsWait is how long the missing parts of a long text are waited for
// before what arrived is delivered.
var partsWait = 10 * time.Minute

// fetchAgain is how long to wait before each further try to retrieve a
// multimedia message. They are few: each costs data, and where it goes is
// the sender's word.
var fetchAgain = []time.Duration{time.Minute, 10 * time.Minute}

// givenFor is how long what was delivered is known again.
const givenFor = 24 * time.Hour

// try is how often a retrieval failed, and when it did last.
type try struct {
	failed int
	last   time.Time
}

// Message is a text, multimedia or data message.
type Message struct {
	// ID is the same each time a received message is delivered.
	ID      string
	From    string
	To      string
	Subject string
	Body    string  // the text
	Media   []Media // what else a multimedia message carries
	Data    []byte  // the content of a data message, which is for an application
	Port    int     // the port of the application a data message is for; 0 if none
	Time    time.Time
}

// Media is one attachment of a multimedia message.
type Media struct {
	ContentType string
	Name        string
	Data        []byte
}

// Report is what the network tells became of a sent message at the one it
// was sent to.
type Report struct {
	Ref  string // what the network called the message when it took it
	To   string
	Time time.Time
	// Delivered means the message got there. Failure is why it never will.
	Delivered bool
	Failure   string
}

type outgoing struct {
	text       Message
	multimedia bool
	report     bool // a report on its delivery is asked for
	done       func(ref string, err error)
}

// awaited is a text whose status reports are waited for.
type awaited struct {
	ref  string
	to   string
	left int // parts that are not reported as received yet
}

var (
	// ErrBusy means too many messages are waiting to be sent.
	ErrBusy = errors.New("gateway: too many messages are waiting")
	// ErrNoCentre means multimedia messages cannot be sent for want of a
	// centre to send them to.
	ErrNoCentre = errors.New("gateway: no multimedia message centre is set")
	errClosed   = errors.New("gateway: the service ended before the message was sent")
	// ErrInCall means the line is in a call, during which no multimedia
	// message is sent: sending one keeps the modem from its call for long.
	ErrInCall = errors.New("gateway: the line is in a call")
)

// SendText queues a text for sending. report asks the network to report
// what becomes of it. done, if not nil, is called with the outcome: what a
// report on the text will name, or the error.
func (g *Gateway) SendText(to, body string, report bool, done func(ref string, err error)) error {
	to, err := number.Dialable(to)
	if err != nil {
		return err
	}
	select {
	case g.outbox <- outgoing{Message{To: to, Body: body}, false, report, done}:
		return nil
	default:
		return ErrBusy
	}
}

// SendMultimedia queues a multimedia message for sending: a text, which
// may be empty, and attachments, which go as they are. report asks the
// centre to report what becomes of it. done, if not nil, is called with the
// centre's answer: what it calls the message, which is what a report on it
// names, or the error.
func (g *Gateway) SendMultimedia(to, subject, body string, media []Media, report bool, done func(ref string, err error)) error {
	to, err := number.Dialable(to)
	switch {
	case err != nil:
		return err
	case strings.Trim(to, "+0123456789") != "":
		return number.ErrNotNumber // a centre takes numbers, not what else can be dialed
	case g.cfg.MMSC == "":
		return ErrNoCentre
	case g.current() != nil:
		return ErrInCall
	}
	select {
	case g.posts <- outgoing{Message{To: to, Subject: subject, Body: body, Media: media}, true, report, done}:
		return nil
	default:
		return ErrBusy
	}
}

func (g *Gateway) messageStored() {
	select {
	case g.stored <- struct{}{}:
	default:
	}
}

// onMessage takes a text from the trunk.
func (g *Gateway) onMessage(_ sip.Addr, to, contentType string, body []byte) int {
	mediaType, _, _ := strings.Cut(contentType, ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), "text/plain") {
		return 415
	}
	switch err := g.SendText(to, string(body), false, nil); {
	case err == nil:
		return 202
	case errors.Is(err, ErrBusy):
		return 503
	default:
		return refusal(err)
	}
}

// texts sends queued texts and takes the reports on them. It is apart from
// messages, so that no text waits for a receiver or a centre that is slow.
func (g *Gateway) texts(ctx context.Context, m Modem) {
	for ctx.Err() == nil { // what waits then is for the next modem, or Close
		select {
		case <-ctx.Done():
			return
		case out := <-g.outbox:
			if !g.dispatch(ctx, m, out) {
				return // what waits is for the next modem
			}
		case report := <-g.statuses:
			if s, err := pdu.ParseStatus(report); err != nil {
				g.log.Warn("unreadable status report", "error", err.Error())
			} else {
				g.status(s)
			}
		}
	}
}

// messages takes arrived messages out of the modem and sends queued
// multimedia messages: the modem makes one HTTP request at a time.
func (g *Gateway) messages(ctx context.Context, m Modem) {
	sending := make(chan struct{})
	go func() {
		defer close(sending)
		g.texts(ctx, m)
	}()
	defer func() { <-sending }()
	g.messageStored() // what arrived while nothing was serving
	retry := time.NewTimer(redeliver)
	defer retry.Stop()
	held := false // messages stay in the modem for want of a taker
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case out := <-g.posts:
			if !g.dispatch(ctx, m, out) {
				return
			}
		case <-g.stored:
			if g.cfg.Deliver == nil && !g.ua.Allows(sip.MESSAGE) {
				// Nothing takes messages: they stay until something does.
				if !held {
					held = true
					g.log.Warn("received messages stay in the modem: the trunk does not take MESSAGE")
				}
				retry.Reset(redeliver)
				continue
			}
			held = false
			if !g.collect(ctx, m) {
				retry.Reset(redeliver)
			}
		case <-g.idle:
			// What a call kept from being retrieved has its turn.
			g.messageStored()
		case <-retry.C:
			g.messageStored()
		}
	}
}

// dispatch sends a queued message and tells the outcome. It returns false
// once the modem's port is gone.
func (g *Gateway) dispatch(ctx context.Context, m Modem, out outgoing) bool {
	ctx, end := finishing(ctx)
	defer end()
	send := g.send
	if out.multimedia {
		send = g.sendMultimedia
	}
	ref, err := "", ErrInCall // a call that began while the message waited
	if !out.multimedia || g.current() == nil {
		ref, err = send(ctx, m, out.text, out.report)
	}
	g.sent(out, ref, err)
	return !errors.Is(err, at.ErrClosed) && !errors.Is(err, at.ErrTimeout)
}

// sent tells the outcome of a queued message.
func (g *Gateway) sent(out outgoing, ref string, err error) {
	kind := "text"
	if out.multimedia {
		kind = "multimedia message"
	}
	if err != nil {
		g.log.Warn(kind+" not sent", "to", out.text.To, "error", err.Error())
	} else {
		g.log.Info(kind+" sent", "to", out.text.To)
	}
	if out.done != nil {
		out.done(ref, err)
	}
}

// sendMultimedia posts a message to the centre over the modem's data
// connection and reads the centre's answer: what it calls the message.
func (g *Gateway) sendMultimedia(ctx context.Context, m Modem, t Message, report bool) (string, error) {
	var parts []mms.Part
	if t.Body != "" {
		parts = append(parts, mms.Part{ContentType: "text/plain;charset=utf-8", Data: []byte(t.Body)})
	}
	for _, a := range t.Media {
		parts = append(parts, mms.Part{ContentType: a.ContentType, Name: a.Name, Data: a.Data})
	}
	id := make([]byte, 8)
	rand.Read(id)
	req, err := mms.SendReq(hex.EncodeToString(id), t.To, t.Subject, parts, report)
	if err != nil {
		return "", err
	}
	answer, err := m.Post(ctx, g.cfg.MMSC, mms.ContentType, req)
	if err != nil {
		return "", err
	}
	return mms.ParseSendConf(answer)
}

// send sends a text. One a report is asked for gets a name, by which the
// reports on its parts are told as one.
func (g *Gateway) send(ctx context.Context, m Modem, t Message, report bool) (string, error) {
	g.ref++
	parts, err := pdu.EncodeSubmit(t.To, t.Body, g.ref, report)
	if err != nil {
		return "", err
	}
	var text *awaited
	if report {
		id := make([]byte, 8)
		rand.Read(id)
		text = &awaited{ref: hex.EncodeToString(id), to: g.plan.International(t.To), left: len(parts)}
	}
	for i, p := range parts {
		mr, err := m.SendMessage(ctx, p.Hex, p.Length)
		if err != nil {
			if i > 0 {
				err = fmt.Errorf("%d of %d parts were sent: %w", i, len(parts), err)
			}
			return "", err
		}
		if report {
			// A reference comes round again after 255 messages: the
			// message that had it is not waited for any more.
			g.awaited[uint8(mr)] = text
		}
	}
	if report {
		return text.ref, nil
	}
	return "", nil
}

// status takes the status report on one part of a sent text.
func (g *Gateway) status(s *pdu.Status) {
	text := g.awaited[s.Ref]
	if text == nil || text.to != g.plan.International(s.To) {
		return
	}
	rep := Report{Ref: text.ref, To: text.to, Time: s.Time}
	switch {
	case s.Failed:
		rep.Failure = "the service centre gave up"
	case s.Delivered:
		delete(g.awaited, s.Ref)
		if text.left--; text.left > 0 {
			return
		}
		rep.Delivered = true
	default:
		return // the centre still tries
	}
	for mr, other := range g.awaited {
		if other == text {
			delete(g.awaited, mr)
		}
	}
	g.log.Info("text reported", "to", rep.To, "delivered", rep.Delivered, "failure", rep.Failure)
	if g.cfg.Report != nil {
		g.cfg.Report(rep)
	}
}

type stored struct {
	index int
	pdu   string
	d     *pdu.Deliver
}

// group is a message as it is stored: a whole one, or the parts of a long
// one.
type group struct {
	key    string
	parts  []stored // each part once, in order
	again  []int    // where parts are stored that came once more
	concat *pdu.Concat
}

// take adds a part, and reports whether it is one of this message.
func (g *group) take(p stored) bool {
	i, there := slices.BinarySearchFunc(g.parts, p, func(a, b stored) int { return cmp.Compare(a.d.Concat.Seq, b.d.Concat.Seq) })
	switch {
	case !there:
		g.parts = slices.Insert(g.parts, i, p)
	case g.parts[i].pdu == p.pdu:
		g.again = append(g.again, p.index)
	default:
		return false // of another message, whose reference is the same
	}
	return true
}

// arrange puts the stored parts of each message together, the earliest
// first.
func arrange(list []stored) (groups []*group) {
	slices.SortStableFunc(list, func(a, b stored) int { return a.d.Time.Compare(b.d.Time) })
next:
	for _, p := range list {
		c := p.d.Concat
		if c == nil {
			// The network may have sent the same one twice.
			for _, g := range groups {
				if g.concat == nil && g.parts[0].pdu == p.pdu {
					g.again = append(g.again, p.index)
					continue next
				}
			}
			groups = append(groups, &group{parts: []stored{p}})
			continue
		}
		key := fmt.Sprintf("%s %d %d", p.d.From, c.Ref, c.Total)
		for _, g := range groups {
			if g.key == key && g.take(p) {
				continue next
			}
		}
		groups = append(groups, &group{key: key, parts: []stored{p}, concat: c})
	}
	return groups
}

// text puts the text of the parts together. A character may be split
// between two of them.
func text(parts []stored) string {
	var s strings.Builder
	var units []uint16
	for _, p := range parts {
		if p.d.Units == nil {
			s.WriteString(string(utf16.Decode(units)))
			s.WriteString(p.d.Text)
			units = nil
			continue
		}
		units = append(units, p.d.Units...)
	}
	s.WriteString(string(utf16.Decode(units)))
	return s.String()
}

// identify gives a received message its ID, made of what is stored of it.
func identify(parts []stored) string {
	var s strings.Builder
	for _, p := range parts {
		fmt.Fprintf(&s, "%d %s\n", p.index, p.pdu)
	}
	return digest(s.String())
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

// collect delivers every complete text in the modem's storage and deletes
// it. It reports whether nothing is left to try again.
func (g *Gateway) collect(ctx context.Context, m Modem) (done bool) {
	list, err := m.Messages(ctx)
	if err != nil {
		if ctx.Err() == nil {
			g.log.Warn("cannot list the stored messages", "error", err.Error())
		}
		return false
	}
	maps.DeleteFunc(g.given, func(_ string, at time.Time) bool { return time.Since(at) > givenFor })
	done = true
	remove := func(index int) {
		if !g.delete(ctx, m, index) {
			done = false
		}
	}
	var all []stored
	for _, msg := range list {
		if _, again := g.given[msg.PDU]; again {
			// It could not be deleted, or the network sent it once more: no
			// two messages have the same time stamp (3GPP TS 23.040 section
			// 6.2).
			g.given[msg.PDU] = time.Now()
			remove(msg.Index)
			continue
		}
		d, err := pdu.ParseDeliver(msg.PDU)
		if err != nil {
			// Nothing can be made of it here: it goes on as it is.
			g.log.Warn("unreadable stored message", "index", msg.Index, "error", err.Error())
			d = &pdu.Deliver{Data: []byte(msg.PDU), Time: time.Now()}
		}
		all = append(all, stored{msg.Index, msg.PDU, d})
	}
	waited := g.partial
	g.partial = map[string]time.Time{}
	for _, message := range arrange(all) {
		parts := message.parts
		first := parts[0].d
		if c := message.concat; c != nil && len(parts) < int(c.Total) {
			// The time is counted from when a part was first seen here: the
			// centre may have held the message for longer.
			since := time.Now()
			for _, p := range parts {
				if t, seen := waited[p.pdu]; seen && t.Before(since) {
					since = t
				}
			}
			for _, p := range parts {
				g.partial[p.pdu] = since
			}
			if time.Since(since) < partsWait {
				done = false
				continue
			}
		}
		finish := func() {
			for _, p := range parts {
				g.given[p.pdu] = time.Now()
			}
			for _, p := range parts {
				remove(p.index)
			}
			for _, index := range message.again {
				remove(index)
			}
		}
		t := Message{ID: identify(parts), From: g.plan.International(first.From), To: g.cfg.Number, Body: text(parts), Time: first.Time}
		var push []byte
		for _, p := range parts {
			push = append(push, p.d.Data...)
		}
		var note *mms.Notification
		var report *mms.Report
		var err error
		switch {
		case first.Data == nil:
		case first.Ports != nil && first.Ports.Dst == mms.PushPort:
			if note, report, err = mms.ParsePush(push); err != nil {
				err = errNotMultimedia
			} else if note != nil {
				// A notification: the message itself is at the centre.
				err = g.retrieve(ctx, m, note, &t)
			}
		default:
			err = errNotMultimedia
		}
		if report != nil {
			// What became of a message that was sent from here.
			g.log.Info("multimedia message reported", "to", report.To, "delivered", report.Delivered, "failure", report.Failure)
			if g.cfg.Report != nil {
				g.cfg.Report(Report{Ref: report.MessageID, To: g.plan.International(report.To), Time: report.Time, Delivered: report.Delivered, Failure: report.Failure})
			}
			finish()
			continue
		}
		switch {
		case err == nil:
		case errors.Is(err, errNotMultimedia):
			// For an application, not for here: it goes on as it is.
			note, t.Data = nil, push
			if first.Ports != nil {
				t.Port = int(first.Ports.Dst)
			}
		case errors.Is(err, errKept):
			continue
		case errors.Is(err, errLater):
			done = false
			continue
		default:
			g.log.Warn("multimedia message not retrieved", "error", err.Error())
			done = false
			continue
		}
		if err := g.deliver(ctx, t); err != nil {
			g.log.Warn("message not delivered", "from", t.From, "error", err.Error())
			done = false
			continue
		}
		g.log.Info("message delivered", "from", t.From, "media", len(t.Media))
		finish()
		if note != nil {
			delete(g.retrieved, note.Location)
		}
		if note != nil && g.cfg.MMSC != "" {
			// Tells the centre to stop notifying of this message.
			if _, err := m.Post(ctx, g.cfg.MMSC, mms.ContentType, mms.NotifyResp(note.TransactionID)); err != nil {
				g.log.Warn("the multimedia message centre was not told of the retrieval", "error", err.Error())
			}
		}
	}
	return done
}

// delete deletes a stored message and reports whether it did.
func (g *Gateway) delete(ctx context.Context, m Modem, index int) bool {
	// Also at a stop: what is left of a long text would be taken for another.
	if err := m.DeleteMessage(context.WithoutCancel(ctx), index); err != nil {
		g.log.Warn("cannot delete a stored message", "index", index, "error", err.Error())
		return false
	}
	return true
}

var (
	// errNotMultimedia means a message is no notification of a multimedia
	// message that can be retrieved.
	errNotMultimedia = errors.New("not a multimedia message notification")
	// errKept means a notification stays in the modem and is not tried.
	errKept = errors.New("the notification is kept")
	// errLater means it is not time yet to try a retrieval again.
	errLater = errors.New("the retrieval is tried again later")
	// errEmpty means the centre's answer held nothing.
	errEmpty = errors.New("the centre's answer is empty")
)

// retrieve fetches the multimedia message that note notifies of into t.
func (g *Gateway) retrieve(ctx context.Context, m Modem, note *mms.Notification, t *Message) error {
	if u, err := url.Parse(note.Location); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return errNotMultimedia
	}
	// The centre may notify of one message more than once.
	t.ID = digest(note.Location)
	if got, ok := g.retrieved[note.Location]; ok {
		t.From, t.Subject, t.Body, t.Media = got.From, got.Subject, got.Body, got.Media
		return nil
	}
	switch {
	case g.kept[note.Location]:
		return errKept
	case g.cfg.Deliver == nil:
		// A MESSAGE request is no place for attachments (RFC 3428 section 8).
		g.kept[note.Location] = true
		g.log.Warn("multimedia message stays in the modem: nothing but a webhook takes one", "from", t.From)
		return errKept
	case g.current() != nil:
		return ErrInCall
	}
	tried := g.tries[note.Location]
	if n := tried.failed; n > 0 && time.Since(tried.last) < fetchAgain[n-1] {
		return errLater
	}
	data, err := m.Get(ctx, note.Location)
	if err == nil && len(data) == 0 {
		err = errEmpty
	}
	var msg *mms.Message
	var unreadable error
	if err == nil {
		if msg, unreadable = mms.ParseMessage(data); errors.Is(unreadable, mms.ErrNotRetrieved) {
			err = unreadable
		}
	}
	if err != nil {
		g.tries[note.Location] = try{tried.failed + 1, time.Now()}
		if tried.failed == len(fetchAgain) {
			g.kept[note.Location] = true
			g.log.Warn("multimedia message stays in the modem: its retrieval is given up", "from", t.From, "error", err.Error())
			return errKept
		}
		return err
	}
	delete(g.tries, note.Location)
	if unreadable != nil {
		// Nothing can be made of it here: it goes on as it is.
		g.log.Warn("unreadable multimedia message", "from", t.From, "error", unreadable.Error())
		t.Media = []Media{{ContentType: mms.ContentType, Data: data}}
		g.retrieved[note.Location] = *t
		return nil
	}
	from := msg.From
	if from == "" {
		from = note.From
	}
	t.From, t.Subject = g.plan.International(from), msg.Subject
	for _, p := range msg.Parts {
		if text, ok := p.Text(); ok {
			t.Body += text
		} else if p.ContentType != "application/smil" { // the presentation is of no use without a player
			t.Media = append(t.Media, Media{ContentType: p.ContentType, Name: p.Name, Data: p.Data})
		}
	}
	g.retrieved[note.Location] = *t
	return nil
}

func (g *Gateway) deliver(ctx context.Context, t Message) error {
	if g.cfg.Deliver != nil {
		return g.cfg.Deliver(ctx, t)
	}
	contentType, body := "text/plain;charset=UTF-8", []byte(t.Body)
	if t.Data != nil {
		contentType, body = "application/octet-stream", t.Data
	}
	ctx, cancel := context.WithTimeout(ctx, 32*time.Second)
	defer cancel()
	from, name := t.From, ""
	if _, err := number.Dialable(from); err != nil {
		from, name = "", from // a sender shown as a name has no address
	}
	return g.ua.SendMessage(ctx, from, name, t.To, contentType, body)
}
