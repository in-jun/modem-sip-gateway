package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/gateway"
	"github.com/in-jun/modem-sip-gateway/internal/modem"
)

type fakeLine struct {
	mu        sync.Mutex
	texts     []string
	done      []func(string, error)
	reports   []bool // whether a report was asked for, by message
	textErr   error
	status    gateway.Status
	statusErr error
	// entered, if not nil, is told of each text, which then waits for hold.
	entered, hold chan struct{}
}

func (l *fakeLine) Status(context.Context) (gateway.Status, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status, l.statusErr
}
func (l *fakeLine) SendMultimedia(to, subject, body string, media []gateway.Media, report bool, done func(string, error)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.textErr != nil {
		return l.textErr
	}
	text := to + ":" + subject + ":" + body
	for _, a := range media {
		text += fmt.Sprintf(" [%s %s %q]", a.ContentType, a.Name, a.Data)
	}
	l.texts = append(l.texts, text)
	l.done = append(l.done, done)
	l.reports = append(l.reports, report)
	return nil
}
func (l *fakeLine) SendText(to, body string, report bool, done func(string, error)) error {
	if l.entered != nil {
		l.entered <- struct{}{}
		<-l.hold
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.textErr != nil {
		return l.textErr
	}
	l.texts = append(l.texts, to+":"+body)
	l.done = append(l.done, done)
	l.reports = append(l.reports, report)
	return nil
}

type hookSink struct {
	mu     sync.Mutex
	events []map[string]any
	fail   int // answer 500 this many times
	server *httptest.Server
}

func newSink(t *testing.T, secret []byte) *hookSink {
	s := &hookSink{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if want := sign(secret, r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"), body); r.Header.Get("webhook-signature") != want {
			t.Errorf("bad signature %q", r.Header.Get("webhook-signature"))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fail > 0 {
			s.fail--
			w.WriteHeader(500)
			return
		}
		var e struct {
			Data map[string]any `json:"data"`
		}
		json.Unmarshal(body, &e)
		if e.Data["id"] != r.Header.Get("webhook-id") {
			t.Errorf("webhook-id %q does not match the event", r.Header.Get("webhook-id"))
		}
		s.events = append(s.events, e.Data)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *hookSink) wait(t *testing.T, eventType string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		for i, e := range s.events {
			if e["event_type"] == eventType {
				s.events = append(s.events[:i], s.events[i+1:]...)
				s.mu.Unlock()
				return e["payload"].(map[string]any)
			}
		}
		s.mu.Unlock()
	}
	t.Fatalf("no %s event", eventType)
	return nil
}

type client struct {
	t   *testing.T
	url string
}

func (c client) do(method, path, body string, headers ...string) (int, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+path, bytes.NewBufferString(body))
	req.Header.Set("Authorization", "bearer token")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.t.Fatalf("%s %s: %d with a body that is not JSON: %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, out
}

func setup(t *testing.T) (*Server, *fakeLine, *hookSink, client) {
	secret := []byte("secret")
	sink := newSink(t, secret)
	line := &fakeLine{}
	s, err := New("+821000000000", "token", sink.server.URL, secret, "", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	srv := httptest.NewServer(s.Handler(line))
	t.Cleanup(srv.Close)
	return s, line, sink, client{t, srv.URL}
}

func errorCode(body map[string]any) string {
	errs, _ := body["errors"].([]any)
	if len(errs) != 1 {
		return ""
	}
	return errs[0].(map[string]any)["code"].(string)
}

func TestAuthorization(t *testing.T) {
	_, _, _, c := setup(t)
	if status, body := c.do("GET", "/v1/calls", "", "Authorization", "Bearer wrong"); status != 401 || errorCode(body) != "unauthorized" {
		t.Fatalf("%d %v", status, body)
	}
	if status, _ := c.do("GET", "/v1/calls", "", "Authorization", ""); status != 401 {
		t.Fatalf("status = %d", status)
	}
}

func TestMessages(t *testing.T) {
	s, line, sink, c := setup(t)
	status, body := c.do("POST", "/v1/messages", `{"to":"+821012345678","text":"안녕"}`, "Idempotency-Key", "k1")
	if status != 202 {
		t.Fatalf("%d %v", status, body)
	}
	m := body["data"].(map[string]any)
	if m["status"] != "queued" || m["direction"] != "outbound" || m["from"] != "+821000000000" || m["to"] != "+821012345678" || m["text"] != "안녕" {
		t.Fatalf("%v", m)
	}
	id := m["id"].(string)
	// The same key gets the same answer and sends nothing more.
	if status, again := c.do("POST", "/v1/messages", `{"to":"+821012345678","text":"안녕"}`, "Idempotency-Key", "k1"); status != 202 || again["data"].(map[string]any)["id"] != id {
		t.Fatalf("%d %v", status, again)
	}
	if len(line.texts) != 1 || line.texts[0] != "+821012345678:안녕" {
		t.Fatalf("texts = %q", line.texts)
	}
	line.done[0]("", nil)
	if p := sink.wait(t, "message.sent"); p["id"] != id || p["status"] != "sent" {
		t.Fatalf("%v", p)
	}
	if _, body := c.do("GET", "/v1/messages/"+id, ""); body["data"].(map[string]any)["status"] != "sent" {
		t.Fatalf("%v", body)
	}

	c.do("POST", "/v1/messages", `{"to":"0101","text":"x"}`)
	line.done[1]("", errors.New("no service"))
	if p := sink.wait(t, "message.failed"); p["status"] != "failed" || p["error"] != "no service" {
		t.Fatalf("%v", p)
	}

	// A received text is posted first and remembered once it was taken.
	sink.mu.Lock()
	sink.fail = 1
	sink.mu.Unlock()
	text := gateway.Message{From: "01099998888", To: "+821000000000", Body: "hi", Time: time.Now()}
	if err := s.Deliver(context.Background(), text); err == nil {
		t.Fatal("a refused event was taken as delivered")
	}
	if err := s.Deliver(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	if p := sink.wait(t, "message.received"); p["from"] != "01099998888" || p["text"] != "hi" || p["status"] != "received" {
		t.Fatalf("%v", p)
	}

	// Lists are newest first and continue after a given item.
	_, body = c.do("GET", "/v1/messages?limit=2", "")
	page := body["data"].([]any)
	if len(page) != 2 || body["has_more"] != true || page[0].(map[string]any)["direction"] != "inbound" {
		t.Fatalf("%v", body)
	}
	_, body = c.do("GET", "/v1/messages?limit=2&after="+page[1].(map[string]any)["id"].(string), "")
	if rest := body["data"].([]any); len(rest) != 1 || rest[0].(map[string]any)["id"] != id || body["has_more"] != false {
		t.Fatalf("%v", body)
	}

	for body, want := range map[string]string{`{"to":"0101"}`: "invalid_request", `{"to":"0101","text":"x","x":1}`: "invalid_request", `nope`: "invalid_request", `{"to":"0101","text":"x"} {}`: "invalid_request"} {
		if status, got := c.do("POST", "/v1/messages", body); status != 400 || errorCode(got) != want {
			t.Errorf("%s: %d %v", body, status, got)
		}
	}
	line.textErr = gateway.ErrBusy
	if status, got := c.do("POST", "/v1/messages", `{"to":"0101","text":"x"}`, "Idempotency-Key", "k2"); status != 503 || errorCode(got) != "busy" {
		t.Fatalf("%d %v", status, got)
	}
	// A request that failed that way may be repeated with its key.
	line.textErr = nil
	if status, _ := c.do("POST", "/v1/messages", `{"to":"0101","text":"x"}`, "Idempotency-Key", "k2"); status != 202 {
		t.Fatalf("status = %d", status)
	}
	if status, got := c.do("GET", "/v1/messages/nope", ""); status != 404 || errorCode(got) != "not_found" {
		t.Fatalf("%d %v", status, got)
	}
	if status, _ := c.do("GET", "/v1/messages?limit=0", ""); status != 400 {
		t.Fatalf("status = %d", status)
	}
	if status, _ := c.do("GET", "/v1/messages?after=nope", ""); status != 400 {
		t.Fatalf("status = %d", status)
	}
}

func TestCalls(t *testing.T) {
	s, _, sink, c := setup(t)
	info := gateway.CallInfo{ID: "call0101", Direction: "outbound", From: "+821000000000", To: "0101"}
	for _, st := range []string{gateway.Initiated, gateway.Ringing, gateway.Answered} {
		info.Status = st
		s.OnCall(info)
		if p := sink.wait(t, "call."+st); p["id"] != "call0101" || p["status"] != st || p["direction"] != "outbound" || p["to"] != "0101" {
			t.Fatalf("%v", p)
		}
	}
	info.Status, info.Reason = gateway.Completed, "hangup at the trunk"
	s.OnCall(info)
	if p := sink.wait(t, "call.hangup"); p["status"] != "completed" || p["reason"] != "hangup at the trunk" || p["answered_at"] == nil || p["ended_at"] == nil {
		t.Fatalf("%v", p)
	}

	// A call that came in at the line appears too.
	s.OnCall(gateway.CallInfo{ID: "in0109", Direction: "inbound", From: "0109", To: "+821000000000", Status: gateway.Initiated})
	_, body := c.do("GET", "/v1/calls", "")
	if calls := body["data"].([]any); len(calls) != 2 || calls[0].(map[string]any)["direction"] != "inbound" {
		t.Fatalf("%v", body)
	}
	if status, body := c.do("GET", "/v1/calls/call0101", ""); status != 200 || body["data"].(map[string]any)["status"] != "completed" {
		t.Fatalf("%d %v", status, body)
	}
	if status, _ := c.do("GET", "/v1/calls/nope", ""); status != 404 {
		t.Fatalf("status = %d", status)
	}
}

func TestEventIsRetried(t *testing.T) {
	old := retries
	retries = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	defer func() { retries = old }()
	s, _, sink, _ := setup(t)
	sink.mu.Lock()
	sink.fail = 2
	sink.mu.Unlock()
	s.OnCall(gateway.CallInfo{ID: "c", Direction: "inbound", Status: gateway.Initiated})
	sink.wait(t, "call.initiated")
}

func TestMultimediaMessage(t *testing.T) {
	s, _, sink, c := setup(t)
	err := s.Deliver(context.Background(), gateway.Message{ID: "m1", From: "+821012345678", To: "+821000000000", Subject: "Hi", Body: "hello", Time: time.Now(),
		Media: []gateway.Media{{ContentType: "image/jpeg", Name: "a.jpg", Data: []byte{0xff, 0xd8}}}})
	if err != nil {
		t.Fatal(err)
	}
	// The event carries the attachment; the record tells what it was.
	p := sink.wait(t, "message.received")
	media := p["media"].([]any)[0].(map[string]any)
	if p["id"] != "m1" || p["subject"] != "Hi" || media["content_type"] != "image/jpeg" || media["name"] != "a.jpg" || media["size"] != 2.0 || media["data"] != "/9g=" {
		t.Fatalf("%v", p)
	}
	_, body := c.do("GET", "/v1/messages", "")
	media = body["data"].([]any)[0].(map[string]any)["media"].([]any)[0].(map[string]any)
	if _, has := media["data"]; has || media["size"] != 2.0 {
		t.Fatalf("%v", media)
	}
}

// allow replaces the rule for where attachments are fetched from, for
// servers that can only be on this host.
func allow(t *testing.T, rule func(netip.Addr) bool) {
	old := fetched
	fetched = rule
	t.Cleanup(func() { fetched = old })
}

func TestFetched(t *testing.T) {
	for a, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true, "::ffff:8.8.8.8": true,
		// Not of the public Internet, and in no network that was named.
		"10.0.0.7": false, "192.168.1.7": false, "172.16.0.1": false, "fd00::1": false, "100.64.0.1": false, "100.100.100.200": false,
		"203.0.113.7": false, "198.18.0.1": false, "192.0.0.8": false, "240.0.0.1": false, "255.255.255.255": false,
		"2001:db8::1": false, "64:ff9b::a00:1": false, "2002:a00:1::1": false, "fd00:ec2::254": false,
		"127.0.0.1": false, "127.8.8.8": false, "::1": false, "::ffff:127.0.0.1": false,
		"169.254.169.254": false, "::ffff:169.254.169.254": false, "fe80::1": false, "fe80::1%eth0": false,
		"0.0.0.0": false, "::": false, "224.0.0.1": false, "ff02::1": false,
	} {
		if got := fetched(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s: %v", a, got)
		}
	}
	if fetched(netip.Addr{}) {
		t.Error("no address was allowed")
	}
	// A network that was named is fetched from; this host and its links
	// are not, even so.
	FetchFrom = []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24"), netip.MustParsePrefix("fd00:1::/64"), netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16")}
	t.Cleanup(func() { FetchFrom = nil })
	for a, want := range map[string]bool{"10.1.2.202": true, "::ffff:10.1.2.202": true, "fd00:1::9": true, "10.1.3.1": false, "127.0.0.1": false, "169.254.169.254": false} {
		if got := fetched(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s with networks named: %v", a, got)
		}
	}
}

// Where attachments are fetched from is decided by the address that is
// connected to, on every connection.
func TestFetchAddresses(t *testing.T) {
	_, line, _, c := setup(t)
	file := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("JPEG"))
	}
	// A server on this host is not fetched from, by address or by name.
	here := httptest.NewServer(http.HandlerFunc(file))
	defer here.Close()
	_, port, _ := net.SplitHostPort(here.Listener.Addr().String())
	for _, u := range []string{here.URL + "/a.jpg", "http://localhost:" + port + "/a.jpg", "http://[::ffff:127.0.0.1]:" + port + "/a.jpg"} {
		if status, body := c.do("POST", "/v1/messages", `{"to":"0101","media_urls":["`+u+`"]}`); status != 422 || errorCode(body) != "invalid_media" {
			t.Errorf("%s: %d %v", u, status, body)
		}
	}

	// Nor is one that an allowed server redirects to.
	l, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip(err)
	}
	other := httptest.NewUnstartedServer(http.HandlerFunc(file))
	other.Listener = l
	other.Start()
	defer other.Close()
	var loops *httptest.Server
	loops = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/a.jpg", http.StatusFound)
		case "/near":
			http.Redirect(w, r, "/a.jpg", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			file(w, r)
		}
	}))
	defer loops.Close()
	allow(t, func(a netip.Addr) bool { return a != netip.MustParseAddr("127.0.0.2") })
	for u, want := range map[string]int{loops.URL + "/near": 202, loops.URL + "/away": 422, loops.URL + "/loop": 422, other.URL + "/a.jpg": 422} {
		if status, body := c.do("POST", "/v1/messages", `{"to":"0101","media_urls":["`+u+`"]}`); status != want {
			t.Errorf("%s: %d %v", u, status, body)
		}
	}
	if len(line.texts) != 1 {
		t.Fatalf("sent %q", line.texts)
	}
}

// A key that is used while its first request is still being handled, or
// for another request, is refused.
func TestSendMultimediaMessage(t *testing.T) {
	srv, line, sink, c := setup(t)
	allow(t, func(netip.Addr) bool { return true })
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/cat.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("JPEG"))
		case "/note":
			w.Header().Set("Content-Type", "Text/Plain; Charset=UTF-8")
			w.Write([]byte("메모"))
		case "/big":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(make([]byte, maxMedia+1))
		case "/untyped":
			w.Header()["Content-Type"] = nil
			w.Write([]byte{0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer files.Close()
	status, body := c.do("POST", "/v1/messages", `{"to":"+821012345678","subject":"제목","text":"안녕","media_urls":["`+files.URL+`/a/cat.jpg","`+files.URL+`/note"]}`)
	if status != 202 {
		t.Fatalf("%d %v", status, body)
	}
	m := body["data"].(map[string]any)
	media := m["media"].([]any)
	if m["status"] != "queued" || m["subject"] != "제목" || len(m["media_urls"].([]any)) != 2 || len(media) != 2 ||
		media[0].(map[string]any)["content_type"] != "image/jpeg" || media[0].(map[string]any)["name"] != "cat.jpg" || media[0].(map[string]any)["size"] != 4.0 ||
		media[0].(map[string]any)["data"] != nil {
		t.Fatalf("%v", m)
	}
	if want := `+821012345678:제목:안녕 [image/jpeg cat.jpg "JPEG"] [text/plain;charset=utf-8 note "메모"]`; len(line.texts) != 1 || line.texts[0] != want {
		t.Fatalf("sent %q", line.texts)
	}
	line.done[0]("", errors.New("mms: the centre refused the message: content not accepted"))
	if p := sink.wait(t, "message.failed"); p["id"] != m["id"] || p["error"] != "mms: the centre refused the message: content not accepted" {
		t.Fatalf("%v", p)
	}
	// Attachments alone make a message.
	if status, body = c.do("POST", "/v1/messages", `{"to":"0101","media_urls":["`+files.URL+`/a/cat.jpg"]}`); status != 202 {
		t.Fatalf("%d %v", status, body)
	}
	if line.reports[0] || line.reports[1] {
		t.Fatal("a report was asked for unasked")
	}
	line.done[1]("M-9", nil)
	if p := sink.wait(t, "message.sent"); p["status"] != "sent" {
		t.Fatalf("%v", p)
	}
	// What the network reports of the message it took: nothing final,
	// which changes nothing, and then that it was delivered. A report on
	// another message is none on this one.
	id := body["data"].(map[string]any)["id"].(string)
	stands := func() any {
		_, body := c.do("GET", "/v1/messages/"+id, "")
		return body["data"].(map[string]any)["status"]
	}
	srv.Report(gateway.Report{Ref: "M-9"})
	srv.Report(gateway.Report{Ref: "M-8", Delivered: true})
	srv.Report(gateway.Report{Delivered: true})
	if got := stands(); got != "sent" {
		t.Fatalf("status = %v", got)
	}
	srv.Report(gateway.Report{Ref: "M-9", Delivered: true})
	if p := sink.wait(t, "message.delivered"); p["id"] != id || p["status"] != "delivered" {
		t.Fatalf("%v", p)
	}
	srv.Report(gateway.Report{Ref: "M-9", Failure: "expired"}) // it was delivered
	if got := stands(); got != "delivered" {
		t.Fatalf("status = %v", got)
	}

	// What cannot be fetched, or is not known for what it is, sends
	// nothing.
	for _, u := range []string{files.URL + "/none", files.URL + "/big", files.URL + "/untyped", "ftp://example.com/a", "file:///etc/passwd", "/a", "http://127.0.0.1:1/a"} {
		if status, body := c.do("POST", "/v1/messages", `{"to":"0101","media_urls":["`+u+`"]}`); status != 422 || errorCode(body) != "invalid_media" {
			t.Errorf("%s: %d %v", u, status, body)
		}
	}
	if status, body := c.do("POST", "/v1/messages", `{"to":"0101","text":"x","subject":"s"}`); status != 400 {
		t.Errorf("a subject without attachments: %d %v", status, body)
	}
	if len(line.texts) != 2 {
		t.Fatalf("sent %q", line.texts)
	}
	// The report is asked for by the one who sends.
	if status, body = c.do("POST", "/v1/messages", `{"to":"0101","text":"x","delivery_report":true}`); status != 202 || !line.reports[2] {
		t.Fatalf("%d %v, reports %v", status, body, line.reports)
	}
	line.mu.Lock()
	line.textErr = gateway.ErrNoCentre
	line.mu.Unlock()
	if status, body := c.do("POST", "/v1/messages", `{"to":"0101","media_urls":["`+files.URL+`/a/cat.jpg"]}`); status != 501 || errorCode(body) != "not_configured" {
		t.Errorf("%d %v", status, body)
	} // During a call none is sent, and the answer tells when to ask again.
	line.mu.Lock()
	line.textErr = gateway.ErrInCall
	line.mu.Unlock()
	req, _ := http.NewRequest("POST", c.url+"/v1/messages", strings.NewReader(`{"to":"0101","media_urls":["`+files.URL+`/a/cat.jpg"]}`))
	req.Header.Set("Authorization", "Bearer token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 409 || resp.Header.Get("Retry-After") != inCallRetry {
		t.Errorf("%d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestLine(t *testing.T) {
	_, line, _, c := setup(t)
	// No modem.
	status, body := c.do("GET", "/v1/line", "")
	if l, _ := body["data"].(map[string]any); status != 200 || l["number"] != "+821000000000" || l["modem"] != nil || l["trunk"].(map[string]any)["reachable"] != false {
		t.Fatalf("%d %v", status, body)
	}
	line.mu.Lock()
	line.status = gateway.Status{Modem: &modem.Status{Registered: true, Operator: "Example", Technology: "E-UTRAN", Signal: -63}, Trunk: true, Call: "c1"}
	line.mu.Unlock()
	_, body = c.do("GET", "/v1/line", "")
	l := body["data"].(map[string]any)
	m := l["modem"].(map[string]any)
	if l["call_id"] != "c1" || l["trunk"].(map[string]any)["reachable"] != true || m["registered"] != true || m["roaming"] != false ||
		m["operator"] != "Example" || m["technology"] != "E-UTRAN" || m["signal_dbm"] != -63.0 {
		t.Fatalf("%v", body)
	}
	// A signal that is not known is null, not zero.
	line.mu.Lock()
	line.status = gateway.Status{Modem: &modem.Status{}}
	line.mu.Unlock()
	_, body = c.do("GET", "/v1/line", "")
	if m := body["data"].(map[string]any)["modem"].(map[string]any); m["signal_dbm"] != nil || m["registered"] != false {
		t.Fatalf("%v", body)
	}
	line.mu.Lock()
	line.statusErr = errors.New("timeout")
	line.mu.Unlock()
	if status, body := c.do("GET", "/v1/line", ""); status != 503 || errorCode(body) != "unavailable" {
		t.Fatalf("%d %v", status, body)
	}
}

func TestIdempotencyKey(t *testing.T) {
	_, line, _, c := setup(t)
	line.entered, line.hold = make(chan struct{}), make(chan struct{})
	const body = `{"to":"0101","text":"x"}`
	first := make(chan int)
	go func() {
		status, _ := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k")
		first <- status
	}()
	<-line.entered
	if status, got := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k"); status != 409 || errorCode(got) != "request_in_progress" {
		t.Fatalf("%d %v", status, got)
	}
	close(line.hold)
	if status := <-first; status != 202 {
		t.Fatalf("status = %d", status)
	}
	line.entered = nil
	if status, got := c.do("POST", "/v1/messages", `{"to":"0102","text":"x"}`, "Idempotency-Key", "k"); status != 422 || errorCode(got) != "idempotency_key_reused" {
		t.Fatalf("%d %v", status, got)
	}
	if status, _ := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k"); status != 202 || len(line.texts) != 1 {
		t.Fatalf("status = %d, texts = %q", status, line.texts)
	}
}

// A request repeated after a restart gets the answer the first one got.
func TestIdempotencyKeyAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	const body = `{"to":"0101","text":"x"}`
	var id any
	for run := range 2 {
		s, err := New("+821000000000", "token", "", nil, dir, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		line := &fakeLine{}
		srv := httptest.NewServer(s.Handler(line))
		c := client{t, srv.URL}
		status, got := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k")
		if status != 202 {
			t.Fatalf("run %d: %d %v", run, status, got)
		}
		switch run {
		case 0:
			id = got["data"].(map[string]any)["id"]
			if len(line.texts) != 1 {
				t.Fatalf("texts = %q", line.texts)
			}
		case 1:
			if got["data"].(map[string]any)["id"] != id || len(line.texts) != 0 {
				t.Fatalf("%v, texts = %q", got, line.texts)
			}
			if status, got := c.do("POST", "/v1/messages", `{"to":"0102","text":"x"}`, "Idempotency-Key", "k"); status != 422 || errorCode(got) != "idempotency_key_reused" {
				t.Fatalf("%d %v", status, got)
			}
		}
		srv.Close()
		s.Close()
	}
	// A state file that cannot be read is not passed over.
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New("+821000000000", "token", "", nil, dir, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("a broken state file was taken")
	}
}

// Events that wait when the server is closed are still posted.
func TestEventsAtClose(t *testing.T) {
	secret := []byte("secret")
	sink := newSink(t, secret)
	s, err := New("+821000000000", "token", sink.server.URL, secret, "", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	info := gateway.CallInfo{ID: "c1", Direction: "inbound", Status: gateway.Completed}
	for range 5 {
		s.OnCall(info)
	}
	s.Close()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) != 5 {
		t.Fatalf("%d events", len(sink.events))
	}
}

// The example of the Standard Webhooks specification.
func TestSignatureVector(t *testing.T) {
	key, err := base64.StdEncoding.DecodeString("MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	got := sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`))
	if got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatalf("signature = %s", got)
	}
}
