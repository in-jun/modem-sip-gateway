package api

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/gateway"
)

// A redirect of the webhook is no answer that takes the event: following it
// turns the POST into a GET without the event.
func TestWebhookRedirect(t *testing.T) {
	var got []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, fmt.Sprintf("%s %s %d bytes", r.Method, r.URL.Path, len(body)))
		if r.URL.Path == "/events" {
			http.Redirect(w, r, "/login", http.StatusFound)
		}
	}))
	defer hook.Close()
	s, err := New("+821000000000", "token", hook.URL+"/events", []byte("secret"), "", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Deliver(context.Background(), gateway.Message{ID: "m", From: "0101", Body: "code 1234", Time: time.Now()}); err == nil {
		t.Fatalf("the message counts as delivered, and is deleted from the modem, after %q", got)
	}
}

// The request that Retry-After asks to repeat is acted on when repeated.
func TestIdempotencyInCall(t *testing.T) {
	_, line, _, c := setup(t)
	const body = `{"to":"0101","text":"x"}`
	line.textErr = gateway.ErrInCall
	if status, _ := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k"); status != 409 {
		t.Fatalf("status = %d", status)
	}
	line.textErr = nil // the call has ended
	if status, got := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k"); status != 202 {
		t.Fatalf("repeated after the call: %d %v, sent %q", status, got, line.texts)
	}
}

// A client that gave up waiting repeats its request with its key.
func TestIdempotencyClientGone(t *testing.T) {
	_, line, _, c := setup(t)
	allow(t, func(netip.Addr) bool { return true })
	var slow atomic.Bool
	slow.Store(true)
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("JPEG"))
	}))
	defer files.Close()
	body := `{"to":"0101","media_urls":["` + files.URL + `/a.jpg"]}`
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", c.url+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Idempotency-Key", "k")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	time.Sleep(300 * time.Millisecond)
	slow.Store(false)
	if status, got := c.do("POST", "/v1/messages", body, "Idempotency-Key", "k"); status != 202 {
		t.Fatalf("repeated: %d %v, sent %q", status, got, line.texts)
	}
}

// A client that does not read its answers holds up nobody else.
func TestStalledReader(t *testing.T) {
	s, _, _, c := setup(t)
	status, body := c.do("POST", "/v1/messages", `{"to":"0101","text":"`+strings.Repeat("<", 60000)+`"}`)
	if status != 202 {
		t.Fatal(status)
	}
	id := body["data"].(map[string]any)["id"].(string)
	conn, err := net.Dial("tcp", strings.TrimPrefix(c.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	w := bufio.NewWriter(conn)
	for range 60 {
		fmt.Fprintf(w, "GET /v1/messages/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer token\r\n\r\n", id)
	}
	w.Flush()
	time.Sleep(time.Second)
	done := make(chan struct{})
	go func() {
		s.OnCall(gateway.CallInfo{ID: "c", Direction: "inbound", Status: gateway.Initiated})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		conn.Close()
		<-done
		t.Fatal("a call was held up for 5 s, until the client that does not read went away")
	}
}

// An event that waits for its next attempt is among those that are tried
// once more at the end.
func TestRetriedEventAtClose(t *testing.T) {
	secret := []byte("secret")
	sink := newSink(t, secret)
	sink.fail = 1
	var log bytes.Buffer
	s, err := New("+821000000000", "token", sink.server.URL, secret, "", slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.OnCall(gateway.CallInfo{ID: "c", Direction: "inbound", Status: gateway.Completed})
	time.Sleep(200 * time.Millisecond) // the first attempt has failed
	s.OnCall(gateway.CallInfo{ID: "d", Direction: "inbound", Status: gateway.Completed})
	s.Close()
	if len(sink.events) != 2 {
		t.Fatalf("%d of 2 events were posted; log: %q", len(sink.events), log.String())
	}
}
