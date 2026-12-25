package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// event is what a webhook request carries.
type event struct {
	ID         string    `json:"id"`
	Type       string    `json:"event_type"`
	OccurredAt time.Time `json:"occurred_at"`
	Payload    any       `json:"payload"`
}

func newEvent(eventType string, payload any) event {
	return event{ID: newID(), Type: eventType, OccurredAt: time.Now().UTC(), Payload: payload}
}

const (
	// queued is how many events may wait to be posted.
	queued = 256
	// postTimeout bounds one request.
	postTimeout = 10 * time.Second
)

// retries is how long to wait before each further attempt to post an event.
// The events behind it wait as well, so the steps stay short: a receiver that
// was away for a while hears of everything soon after it is back.
var retries = append([]time.Duration{5 * time.Second}, slices.Repeat([]time.Duration{30 * time.Second}, 10)...)

// webhook posts events to one URL, signed as the Standard Webhooks
// specification describes: the headers webhook-id, webhook-timestamp and
// webhook-signature, the last being "v1," and the base64 HMAC-SHA256 of
// "id.timestamp.body".
type webhook struct {
	url    string
	secret []byte
	client *http.Client
	log    *slog.Logger
	queue  chan event
	stop   chan struct{}
	wg     sync.WaitGroup
}

// poster follows only the redirects that have the request made again as it
// is (307 and 308). After the others comes a GET that carries nothing, whose
// success would tell nothing.
var poster = &http.Client{Timeout: postTimeout, CheckRedirect: func(next *http.Request, via []*http.Request) error {
	if next.Method != http.MethodPost || len(via) > maxRedirects {
		return http.ErrUseLastResponse
	}
	return nil
}}

func newWebhook(url string, secret []byte, log *slog.Logger) *webhook {
	h := &webhook{url: url, secret: secret, client: poster, log: log,
		queue: make(chan event, queued), stop: make(chan struct{})}
	h.wg.Add(1)
	go h.run()
	return h
}

func (h *webhook) close() {
	close(h.stop)
	h.wg.Wait()
}

// enqueue posts an event in the background, in order with the others.
func (h *webhook) enqueue(e event) {
	select {
	case h.queue <- e:
	default:
		h.log.Warn("event dropped: too many are waiting", "event", e.Type)
	}
}

func (h *webhook) run() {
	defer h.wg.Done()
	for {
		select {
		case <-h.stop:
			h.last(nil)
			return
		case e := <-h.queue:
			h.deliver(e)
		}
	}
}

// last tries what waits once more, first if it is not nil and then the
// queue, within one request's time.
func (h *webhook) last(first *event) {
	ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
	defer cancel()
	try := func(e event) {
		if err := h.post(ctx, e); err != nil {
			h.log.Warn("event not delivered", "event", e.Type, "error", err.Error())
		}
	}
	if first != nil {
		try(*first)
	}
	for {
		select {
		case e := <-h.queue:
			try(e)
		default:
			return
		}
	}
}

func (h *webhook) deliver(e event) {
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
		err := h.post(ctx, e)
		cancel()
		if err == nil {
			return
		}
		if attempt == len(retries) {
			h.log.Warn("event not delivered", "event", e.Type, "error", err.Error())
			return
		}
		select {
		case <-h.stop:
			h.last(&e)
			return
		case <-time.After(retries[attempt]):
		}
	}
}

// sign returns the webhook-signature value for a body.
func sign(secret []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%s.%s.", id, timestamp)
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// post makes one attempt to deliver an event. Any 2xx answer takes it.
func (h *webhook) post(ctx context.Context, e event) error {
	body, err := json.Marshal(map[string]any{"data": e})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", e.ID)
	req.Header.Set("webhook-timestamp", timestamp)
	req.Header.Set("webhook-signature", sign(h.secret, e.ID, timestamp, body))
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("api: the webhook answered %s", resp.Status)
	}
	return nil
}
