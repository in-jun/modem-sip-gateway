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
var retries = []time.Duration{5 * time.Second, 30 * time.Second, 5 * time.Minute}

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

func newWebhook(url string, secret []byte, log *slog.Logger) *webhook {
	h := &webhook{url: url, secret: secret, client: &http.Client{Timeout: postTimeout}, log: log,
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
			// What waits is tried once more, within one request's time.
			ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
			defer cancel()
			for {
				select {
				case e := <-h.queue:
					if err := h.post(ctx, e); err != nil {
						h.log.Warn("event not delivered", "event", e.Type, "error", err.Error())
					}
				default:
					return
				}
			}
		case e := <-h.queue:
			h.deliver(e)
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
