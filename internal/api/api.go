// Package api is the gateway's HTTP interface: calls and messages as
// resources, and their events as webhooks.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/gateway"
)

// Line is what the interface drives.
type Line interface {
	SendText(to, body string, report bool, done func(ref string, err error)) error
	SendMultimedia(to, subject, body string, media []gateway.Media, report bool, done func(ref string, err error)) error
	Status(ctx context.Context) (gateway.Status, error)
}

const (
	// kept is how many calls and how many messages are remembered.
	kept = 1000
	// maxBody bounds a request body.
	maxBody = 64 << 10
	// maxMedia bounds what is fetched for one message, and fetchWait how
	// long that may take.
	maxMedia  = 8 << 20
	fetchWait = 30 * time.Second
	// maxRedirects is how many times one attachment may be redirected.
	maxRedirects = 5
	// statusWait is how long the modem is given to tell where it stands.
	statusWait = 5 * time.Second
	// inCallRetry is when a request refused for a call may be made again,
	// in seconds.
	inCallRetry = "60"
	// defaultPage and maxPage bound a list.
	defaultPage = 20
	maxPage     = 100
)

// Message is a text or multimedia message.
type Message struct {
	ID        string    `json:"id"`
	Direction string    `json:"direction"` // "inbound" or "outbound"
	From      string    `json:"from"`
	To        string    `json:"to"`
	Subject   string    `json:"subject,omitempty"`
	Text      string    `json:"text"`
	MediaURLs []string  `json:"media_urls,omitempty"` // what a sent message's attachments were fetched from
	Media     []Media   `json:"media,omitempty"`
	Data      []byte    `json:"data,omitempty"` // a data message's content; base64 in JSON
	Port      int       `json:"port,omitempty"` // the application port a data message is for
	Status    string    `json:"status"`         // queued, sent, delivered, failed or received
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`

	ref string // what the network calls a sent message in its reports
}

// Media is an attachment of a multimedia message. Its data is carried by
// the event that announces a received message only.
type Media struct {
	ContentType string `json:"content_type"`
	Name        string `json:"name,omitempty"`
	Size        int    `json:"size"`
	Data        []byte `json:"data,omitempty"` // base64 in JSON
}

// Call is a voice call.
type Call struct {
	ID         string     `json:"id"`
	Direction  string     `json:"direction"` // "inbound" or "outbound"
	From       string     `json:"from"`
	To         string     `json:"to"`
	Status     string     `json:"status"` // initiated, ringing, answered, completed or failed
	Reason     string     `json:"reason,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

// reply is the answer to a request with an idempotency key.
type reply struct {
	status int      // 0 while the request is being handled
	sum    [32]byte // of the request body
	body   []byte
}

// keptReply is a reply as the state file holds it.
type keptReply struct {
	Key    string `json:"key"`
	Status int    `json:"status"`
	Sum    []byte `json:"sum"`
	Body   []byte `json:"body"`
}

// stateFile is the file, in the state directory, that the replies to
// requests with an idempotency key are kept in, so that a request repeated
// after a restart is still not acted on twice.
const stateFile = "idempotency.json"

// Server serves the interface for one line.
type Server struct {
	line   Line
	number string
	token  string
	hook   *webhook
	log    *slog.Logger

	mu       sync.Mutex
	messages []*Message // oldest first
	calls    []*Call
	replies  map[string]reply // by idempotency key
	keys     []string         // of the finished ones, oldest first
	state    string           // the file they are kept in; none if empty
	saving   sync.Mutex       // held while they are written there, and taken before mu
}

// New returns a server for the line with the given number. Requests must
// carry token as a bearer token. Events are posted to webhookURL, signed
// with secret, if it is not empty. The replies to requests with an
// idempotency key are kept in stateDir, or until the server ends if that is
// empty.
func New(number, token, webhookURL string, secret []byte, stateDir string, log *slog.Logger) (*Server, error) {
	s := &Server{number: number, token: token, log: log, replies: map[string]reply{}}
	if stateDir != "" {
		s.state = filepath.Join(stateDir, stateFile)
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	if webhookURL != "" {
		s.hook = newWebhook(webhookURL, secret, log)
	}
	return s, nil
}

// load reads the kept replies.
func (s *Server) load() error {
	data, err := os.ReadFile(s.state)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var all []keptReply
	if err := json.Unmarshal(data, &all); err != nil {
		return fmt.Errorf("api: %s: %w", s.state, err)
	}
	for _, k := range all {
		if len(k.Sum) != sha256.Size || k.Status == 0 {
			return fmt.Errorf("api: %s: a reply is incomplete", s.state)
		}
		s.replies[k.Key] = reply{status: k.Status, sum: [sha256.Size]byte(k.Sum), body: k.Body}
		s.keys = append(s.keys, k.Key)
	}
	return nil
}

// save writes the kept replies: to a new file that then takes the place of
// the old one, so that the file is whole whenever it is read. The disk may
// be slow, and calls do not wait for it.
func (s *Server) save() error {
	s.saving.Lock()
	defer s.saving.Unlock()
	s.mu.Lock()
	all := make([]keptReply, 0, len(s.keys))
	for _, key := range s.keys {
		r := s.replies[key]
		all = append(all, keptReply{Key: key, Status: r.status, Sum: r.sum[:], Body: r.body})
	}
	s.mu.Unlock()
	data, err := json.Marshal(all)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.state+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	// On the disk before the name is: a power cut leaves the old or the new.
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(s.state+".new", s.state)
}

// Close stops the delivery of events.
func (s *Server) Close() {
	if s.hook != nil {
		s.hook.close()
	}
}

func newID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Handler returns the HTTP handler, whose requests act on line.
func (s *Server) Handler(line Line) http.Handler {
	s.line = line
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/line", s.getLine)
	mux.HandleFunc("POST /v1/messages", s.once(s.createMessage))
	mux.HandleFunc("GET /v1/messages", s.listMessages)
	mux.HandleFunc("GET /v1/messages/{id}", s.getMessage)
	mux.HandleFunc("GET /v1/calls", s.listCalls)
	mux.HandleFunc("GET /v1/calls/{id}", s.getCall)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The name of the scheme is in any case (RFC 9110 section 11.1).
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r)
	})
}

type apiError struct {
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	write(w, status, map[string]any{"errors": []apiError{{Code: code, Title: http.StatusText(status), Detail: detail}}})
}

func data(w http.ResponseWriter, status int, v any) {
	write(w, status, map[string]any{"data": v})
}

// recorder keeps what a handler answered.
type recorder struct {
	http.ResponseWriter
	reply
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.body = append(r.body, b...)
	return r.ResponseWriter.Write(b)
}

// once makes a request that repeats an Idempotency-Key get the answer the
// first one got instead of acting again. A repeat while the first is still
// being handled is refused, and so is a key used again for another request
// (draft-ietf-httpapi-idempotency-key-header).
func (s *Server) once(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			h(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			fail(w, http.StatusRequestEntityTooLarge, "invalid_request", "the body is too large")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		sum := sha256.Sum256(body)
		key = r.URL.Path + " " + key
		s.mu.Lock()
		old, seen := s.replies[key]
		if !seen {
			s.replies[key] = reply{sum: sum}
		}
		s.mu.Unlock()
		switch {
		case !seen:
		case old.sum != sum:
			fail(w, http.StatusUnprocessableEntity, "idempotency_key_reused", "the key was used for another request")
			return
		case old.status == 0:
			fail(w, http.StatusConflict, "request_in_progress", "the request with this key is being handled")
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(old.status)
			w.Write(old.body)
			return
		}
		rec := &recorder{ResponseWriter: w, reply: reply{status: http.StatusOK, sum: sum}}
		handled := false
		defer func() {
			s.mu.Lock()
			if !handled || rec.status >= 400 {
				delete(s.replies, key) // nothing was done; the request may be tried again
				s.mu.Unlock()
				return
			}
			s.replies[key] = rec.reply
			s.keys = append(s.keys, key)
			if len(s.keys) > kept {
				delete(s.replies, s.keys[0])
				s.keys = s.keys[1:]
			}
			s.mu.Unlock()
			if s.state != "" {
				if err := s.save(); err != nil {
					s.log.Warn("the reply is not kept beyond a restart", "error", err.Error())
				}
			}
		}()
		h(rec, r)
		handled = true
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return false
	}
	if _, err := d.Token(); err != io.EOF {
		fail(w, http.StatusBadRequest, "invalid_request", "the body must be one JSON object")
		return false
	}
	return true
}

// page returns the items after the one with ID after, newest first.
func page[T any](r *http.Request, items []*T, id func(*T) string) (out []T, more bool, err error) {
	limit := defaultPage
	if v := r.URL.Query().Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxPage {
			return nil, false, errors.New("limit must be between 1 and " + strconv.Itoa(maxPage))
		}
	}
	end := len(items)
	if after := r.URL.Query().Get("after"); after != "" {
		end = -1
		for i, it := range items {
			if id(it) == after {
				end = i
			}
		}
		if end < 0 {
			return nil, false, errors.New("after names no known item")
		}
	}
	out = []T{}
	for i := end - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, *items[i])
	}
	return out, end-len(out) > 0, nil
}

func list[T any](s *Server, w http.ResponseWriter, r *http.Request, items *[]*T, id func(*T) string) {
	s.mu.Lock()
	out, more, err := page(r, *items, id)
	s.mu.Unlock()
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	write(w, http.StatusOK, map[string]any{"data": out, "has_more": more})
}

// find returns a copy of the item that is it, so that a client that reads
// its answer slowly holds nothing up.
func find[T any](s *Server, items *[]*T, is func(*T) bool) (item T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.IndexFunc(*items, is); i >= 0 {
		return *(*items)[i], true
	}
	return item, false
}

func keep[T any](items *[]*T, it *T) {
	*items = append(*items, it)
	if len(*items) > kept {
		*items = (*items)[1:]
	}
}

// ---- line ----

// LineStatus is where the line stands.
type LineStatus struct {
	Number string       `json:"number"`
	Modem  *ModemStatus `json:"modem"` // null while there is no modem
	Trunk  TrunkStatus  `json:"trunk"`
	CallID string       `json:"call_id,omitempty"` // the call the line is in
}

// ModemStatus is where the modem stands with the network.
type ModemStatus struct {
	Registered bool   `json:"registered"`
	Roaming    bool   `json:"roaming"`
	Operator   string `json:"operator,omitempty"`
	Technology string `json:"technology,omitempty"`
	SignalDBM  *int   `json:"signal_dbm"` // null if not known
}

// TrunkStatus is whether the trunk answered when it was last asked.
type TrunkStatus struct {
	Reachable bool `json:"reachable"`
}

func (s *Server) getLine(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), statusWait)
	defer cancel()
	st, err := s.line.Status(ctx)
	if err != nil {
		// The modem is there and does not answer in time: it is busy with
		// something long, or it is failing.
		fail(w, http.StatusServiceUnavailable, "unavailable", "the modem did not tell where it stands: "+err.Error())
		return
	}
	line := LineStatus{Number: s.number, Trunk: TrunkStatus{Reachable: st.Trunk}, CallID: st.Call}
	if m := st.Modem; m != nil {
		line.Modem = &ModemStatus{Registered: m.Registered, Roaming: m.Roaming, Operator: m.Operator, Technology: m.Technology}
		if m.Signal != 0 {
			line.Modem.SignalDBM = &m.Signal
		}
	}
	data(w, http.StatusOK, line)
}

// ---- messages ----

func (s *Server) createMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To        string   `json:"to"`
		Text      string   `json:"text"`
		Subject   string   `json:"subject"`
		MediaURLs []string `json:"media_urls"`
		Report    bool     `json:"delivery_report"`
	}
	if !decode(w, r, &req) {
		return
	}
	multimedia := len(req.MediaURLs) > 0
	switch {
	case req.Text == "" && !multimedia:
		fail(w, http.StatusBadRequest, "invalid_request", "text or media_urls is required")
		return
	case req.Subject != "" && !multimedia:
		fail(w, http.StatusBadRequest, "invalid_request", "a subject is for a message with media_urls")
		return
	}
	m := &Message{ID: newID(), Direction: "outbound", From: s.number, To: req.To, Subject: req.Subject, Text: req.Text, MediaURLs: req.MediaURLs,
		Status: "queued", CreatedAt: time.Now().UTC()}
	done := func(ref string, err error) {
		s.mu.Lock()
		event := "message.sent"
		m.Status, m.ref = "sent", ref
		if err != nil {
			event, m.Status, m.Error = "message.failed", "failed", err.Error()
		}
		copy := *m
		s.mu.Unlock()
		s.emit(event, copy)
	}
	var err error
	if multimedia {
		var media []gateway.Media
		if media, err = fetch(r.Context(), req.MediaURLs); err != nil {
			fail(w, http.StatusUnprocessableEntity, "invalid_media", err.Error())
			return
		}
		for _, a := range media {
			m.Media = append(m.Media, Media{ContentType: a.ContentType, Name: a.Name, Size: len(a.Data)})
		}
		err = s.line.SendMultimedia(req.To, req.Subject, req.Text, media, req.Report, done)
	} else {
		err = s.line.SendText(req.To, req.Text, req.Report, done)
	}
	switch {
	case errors.Is(err, gateway.ErrBusy):
		fail(w, http.StatusServiceUnavailable, "busy", err.Error())
		return
	case errors.Is(err, gateway.ErrInCall):
		w.Header().Set("Retry-After", inCallRetry)
		fail(w, http.StatusConflict, "in_call", err.Error())
		return
	case errors.Is(err, gateway.ErrNoCentre):
		fail(w, http.StatusNotImplemented, "not_configured", err.Error())
		return
	case err != nil:
		fail(w, http.StatusUnprocessableEntity, "invalid_number", err.Error())
		return
	}
	s.mu.Lock()
	keep(&s.messages, m)
	copy := *m
	s.mu.Unlock()
	data(w, http.StatusAccepted, copy)
}

// FetchFrom are the networks, besides the public Internet, that attachments
// may be fetched from. It is set before the server takes requests.
var FetchFrom []netip.Prefix

// notPublic are the address blocks that are not of the public Internet and
// that netip does not tell by itself (the IANA special-purpose address
// registries, RFC 6890).
var notPublic = func() (blocks []netip.Prefix) {
	for _, b := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16",
	} {
		blocks = append(blocks, netip.MustParsePrefix(b))
	}
	return blocks
}()

// fetched tells whether attachments may be fetched from an address: one of
// the public Internet, or of a network in FetchFrom. Whoever holds the token
// is not to reach, through this host, what only this host reaches. This
// host itself and what is only on its own links, such as the address a
// cloud keeps its instance's credentials at, are never fetched from.
var fetched = func(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsValid() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	within := func(p netip.Prefix) bool { return p.Contains(a) }
	return slices.ContainsFunc(FetchFrom, within) || a.IsGlobalUnicast() && !a.IsPrivate() && !slices.ContainsFunc(notPublic, within)
}

// fetcher fetches attachments. Every connection it makes, to where a URL
// names and to where that redirects, is to an address that fetched allows:
// the address is checked when it is connected to, so a name cannot stand
// for one address when it is checked and another when it is used.
var fetcher = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Control: func(_, address string, _ syscall.RawConn) error {
				if ap, err := netip.ParseAddrPort(address); err != nil || !fetched(ap.Addr()) {
					return fmt.Errorf("nothing is fetched from %s", address)
				}
				return nil
			},
		}).DialContext,
		DisableKeepAlives: true,
	},
	CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return fmt.Errorf("redirected more than %d times", maxRedirects)
		}
		return nil
	},
}

// fetch gets the attachments of a message from where they are.
func fetch(ctx context.Context, urls []string) ([]gateway.Media, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchWait)
	defer cancel()
	var media []gateway.Media
	left := int64(maxMedia)
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("%q is not an http or https URL", raw)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, fmt.Errorf("%q is not an http or https URL", raw)
		}
		resp, err := fetcher.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s was not fetched: %w", raw, err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, left+1))
		resp.Body.Close()
		// What it is comes with it: nothing is guessed from its name or
		// its content.
		contentType, params, typeErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s was not fetched: %w", raw, err)
		case resp.StatusCode != http.StatusOK:
			return nil, fmt.Errorf("%s was not fetched: HTTP status %d", raw, resp.StatusCode)
		case typeErr != nil:
			return nil, fmt.Errorf("%s has no content type", raw)
		case int64(len(data)) > left:
			return nil, fmt.Errorf("the attachments are larger than %d bytes", maxMedia)
		}
		left -= int64(len(data))
		if charset := params["charset"]; charset != "" && strings.HasPrefix(contentType, "text/") {
			contentType += ";charset=" + strings.ToLower(charset)
		}
		name := path.Base(u.Path)
		if name == "/" || name == "." {
			name = ""
		}
		media = append(media, gateway.Media{ContentType: contentType, Name: name, Data: data})
	}
	return media, nil
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, &s.messages, func(m *Message) string { return m.ID })
}

func (s *Server) getMessage(w http.ResponseWriter, r *http.Request) {
	if m, ok := find(s, &s.messages, func(m *Message) bool { return m.ID == r.PathValue("id") }); ok {
		data(w, http.StatusOK, m)
		return
	}
	fail(w, http.StatusNotFound, "not_found", "no such message")
}

// Report takes what the network tells became of a sent message: delivered,
// or never to be.
func (s *Server) Report(r gateway.Report) {
	s.mu.Lock()
	for _, m := range s.messages {
		if r.Ref == "" || m.ref != r.Ref || m.Status != "sent" {
			continue
		}
		var event string
		switch {
		case r.Delivered:
			event, m.Status = "message.delivered", "delivered"
		case r.Failure != "":
			event, m.Status, m.Error = "message.failed", "failed", "not delivered: "+r.Failure
		default:
			s.mu.Unlock()
			return // not the last word on the message
		}
		copy := *m
		s.mu.Unlock()
		s.emit(event, copy)
		return
	}
	s.mu.Unlock()
}

// Deliver takes a text that arrived at the line: it is posted to the
// webhook and, once that took it, remembered.
func (s *Server) Deliver(ctx context.Context, t gateway.Message) error {
	// A message that is delivered again is the same message and the same
	// event: who receives it can tell.
	m := Message{ID: t.ID, Direction: "inbound", From: t.From, To: t.To, Subject: t.Subject, Text: t.Body, Data: t.Data, Port: t.Port, Status: "received", CreatedAt: t.Time.UTC()}
	for _, a := range t.Media {
		m.Media = append(m.Media, Media{ContentType: a.ContentType, Name: a.Name, Size: len(a.Data), Data: a.Data})
	}
	e := newEvent("message.received", m)
	e.ID = t.ID
	if err := s.hook.post(ctx, e); err != nil {
		return err
	}
	// The record keeps what the attachments are, not their data.
	m.Media = append([]Media(nil), m.Media...)
	for i := range m.Media {
		m.Media[i].Data = nil
	}
	s.mu.Lock()
	keep(&s.messages, &m)
	s.mu.Unlock()
	return nil
}

// ---- calls ----

// call returns the record of a call, made if it is new. The caller holds
// s.mu.
func (s *Server) call(info gateway.CallInfo) *Call {
	for _, c := range s.calls {
		if c.ID == info.ID {
			return c
		}
	}
	c := &Call{ID: info.ID, Direction: info.Direction, From: info.From, To: info.To, Status: info.Status, CreatedAt: time.Now().UTC()}
	keep(&s.calls, c)
	return c
}

// OnCall takes a change in the status of a call.
func (s *Server) OnCall(info gateway.CallInfo) {
	now := time.Now().UTC()
	s.mu.Lock()
	c := s.call(info)
	c.Status, c.Reason = info.Status, info.Reason
	switch info.Status {
	case gateway.Answered:
		c.AnsweredAt = &now
	case gateway.Completed, gateway.Failed:
		c.EndedAt = &now
	}
	copy := *c
	s.mu.Unlock()
	event := "call." + info.Status
	if info.Status == gateway.Completed || info.Status == gateway.Failed {
		event = "call.hangup"
	}
	s.emit(event, copy)
}

func (s *Server) listCalls(w http.ResponseWriter, r *http.Request) {
	list(s, w, r, &s.calls, func(c *Call) string { return c.ID })
}

func (s *Server) getCall(w http.ResponseWriter, r *http.Request) {
	if c, ok := find(s, &s.calls, func(c *Call) bool { return c.ID == r.PathValue("id") }); ok {
		data(w, http.StatusOK, c)
		return
	}
	fail(w, http.StatusNotFound, "not_found", "no such call")
}

func (s *Server) emit(eventType string, payload any) {
	if s.hook != nil {
		s.hook.enqueue(newEvent(eventType, payload))
	}
}
