package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// receiving returns a rig whose received messages come out of the channel.
func receiving(t *testing.T) (*rig, chan Message) {
	got := make(chan Message, 16)
	return newRigWith(t, false, func(_ *sip.Config, gw *Config) {
		gw.MMSC = "http://mmsc.example/ack"
		gw.Deliver = func(_ context.Context, m Message) error { got <- m; return nil }
	}), got
}

// A receiver that takes the connection and never answers holds up no text.
func TestTextIsSentWhileTheReceiverHangs(t *testing.T) {
	asked := make(chan struct{}, 1)
	r := newRigWith(t, false, func(_ *sip.Config, gw *Config) {
		gw.Deliver = func(ctx context.Context, _ Message) error {
			select {
			case asked <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}
	})
	r.modem.store(asDeliver(t, "0101", "one", 1)...)
	within(t, asked, "the receiver to be asked")
	outcome := make(chan error, 1)
	if err := r.gw.SendText("0101", "x", false, func(_ string, err error) { outcome <- err }); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the text to be sent"); err != nil {
		t.Fatal(err)
	}
	if r.modem.left() != 1 {
		t.Fatal("the message nobody took is gone")
	}
}

// The centre stamps a message when it takes it, not when it hands it on: the
// parts of a text that waited there for an hour still arrive one by one.
func TestLongTextThatWaitedAtTheCentre(t *testing.T) {
	r, got := receiving(t)
	long := strings.Repeat("긴 문자 ", 25)
	parts := asDeliverAt(t, "0101", long, 9, time.Now().Add(-time.Hour))
	r.modem.store(parts[0])
	time.Sleep(200 * time.Millisecond)
	r.modem.store(parts[1:]...)
	if m := within(t, got, "the text"); m.Body != long {
		t.Fatalf("a text of %d octets was delivered with %d", len(long), len(m.Body))
	}
}

// The same for the notification of a multimedia message.
func TestNotificationThatWaitedAtTheCentre(t *testing.T) {
	r, got := receiving(t)
	location := "http://mmsc.example/m/" + strings.Repeat("x", 120)
	r.modem.mu.Lock()
	r.modem.pages = map[string][]byte{location: []byte("\x8c\x84\x84\x83hello")}
	r.modem.mu.Unlock()
	parts := dataParts(wapPush(location), 7)
	old := stamp(time.Now().Add(-time.Hour))
	for i, p := range parts {
		const at = len("00440B818210214365F70004")
		parts[i] = p[:at] + old + p[at+14:]
	}
	r.modem.store(parts[0])
	time.Sleep(200 * time.Millisecond)
	r.modem.store(parts[1])
	if m := within(t, got, "the message"); m.Body != "hello" {
		t.Fatalf("delivered as %d octets of data for port %d", len(m.Data), m.Port)
	}
}

// A part that arrives twice does not stand for the one that is missing.
func TestPartTwice(t *testing.T) {
	r, got := receiving(t)
	long := strings.Repeat("a", 153) + strings.Repeat("b", 100)
	parts := asDeliver(t, "0101", long, 9)
	r.modem.store(parts[0], parts[0])
	time.Sleep(200 * time.Millisecond)
	r.modem.store(parts[1])
	if m := within(t, got, "the text"); m.Body != long {
		t.Fatalf("delivered %d a and %d b", strings.Count(m.Body, "a"), strings.Count(m.Body, "b"))
	}
}

// A part that the network sends again after the text was delivered is no
// message of its own.
func TestPartAgainAfterTheText(t *testing.T) {
	during(t, &partsWait, 100*time.Millisecond)
	r, got := receiving(t)
	parts := asDeliver(t, "0101", strings.Repeat("a", 200), 9)
	r.modem.store(parts...)
	within(t, got, "the text")
	eventually(t, "the text to be deleted", func() bool { return r.modem.left() == 0 })
	r.modem.store(parts[1])
	time.Sleep(partsWait + 100*time.Millisecond)
	r.gw.messageStored()
	select {
	case m := <-got:
		t.Fatalf("delivered again: %q", m.Body)
	case <-time.After(200 * time.Millisecond):
	}
	if r.modem.left() != 0 {
		t.Fatal("the part was not deleted")
	}
}

// A text that the network sent twice is one text, also when both copies wait
// for the receiver to come back.
func TestTextStoredTwice(t *testing.T) {
	r, got := receiving(t)
	one := asDeliver(t, "0101", "one", 1)[0]
	r.modem.store(one, one)
	within(t, got, "the text")
	eventually(t, "both copies to be deleted", func() bool { return r.modem.left() == 0 })
	select {
	case m := <-got:
		t.Fatalf("delivered twice: %q", m.Body)
	case <-time.After(200 * time.Millisecond):
	}
}

// What the modem did not delete is deleted later, and not delivered again.
func TestDeletionRefused(t *testing.T) {
	r, got := receiving(t)
	r.stop()
	within(t, r.served, "Serve to return")
	r.served <- nil // for the cleanup
	r.modem.stored = asDeliver(t, "0101", "one", 1)
	r.modem.keeps = 1
	if r.gw.collect(context.Background(), r.modem) {
		t.Fatal("nothing is to be tried again, though the text is still stored")
	}
	if !r.gw.collect(context.Background(), r.modem) || r.modem.left() != 0 {
		t.Fatal("the text is still stored")
	}
	if len(got) != 1 {
		t.Fatalf("the text was delivered %d times", len(got))
	}
}

// Two long texts of one sender with one reference, both waiting for the
// receiver to come back, stay two texts.
func TestReferenceUsedAgain(t *testing.T) {
	r, got := receiving(t)
	one, two := strings.Repeat("1", 200), strings.Repeat("2", 200)
	now := time.Now()
	r.modem.store(append(asDeliverAt(t, "0101", one, 9, now.Add(-2*time.Minute)), asDeliverAt(t, "0101", two, 9, now)...)...)
	if m := within(t, got, "the text"); m.Body != one && m.Body != two {
		t.Fatalf("delivered %d of one and %d of the other as one text", strings.Count(m.Body, "1"), strings.Count(m.Body, "2"))
	}
}

// A character of two code units that the sender split between two parts is
// put together again.
func TestSplitSurrogatePair(t *testing.T) {
	r, got := receiving(t)
	part := func(seq int, units string) string {
		return fmt.Sprintf("0044038101F10008%s%02X0500030902%02X%s", stamp(time.Now()), 6+len(units)/2, seq, units)
	}
	r.modem.store(part(1, "0041D83D"), part(2, "DE000042"))
	if m := within(t, got, "the text"); m.Body != "A😀B" {
		t.Fatalf("body = %q", m.Body)
	}
}

// A centre that says, with HTTP status 200, that it cannot give the message
// now has not given it.
func TestRetrievalRefused(t *testing.T) {
	for name, body := range map[string]string{
		"transient": "\x8c\x84\x8d\x92\x99\xc2\x9aTry later\x00\x84\x83",
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			r, got := receiving(t)
			r.modem.mu.Lock()
			r.modem.pages = map[string][]byte{"http://mmsc.example/m": []byte(body)}
			r.modem.mu.Unlock()
			r.modem.store(dataParts(wapPush("http://mmsc.example/m"), 7)...)
			select {
			case m := <-got:
				time.Sleep(100 * time.Millisecond)
				r.modem.mu.Lock()
				defer r.modem.mu.Unlock()
				t.Fatalf("delivered with body %q and media %+v; told the centre %q", m.Body, m.Media, r.modem.posted)
			case <-time.After(300 * time.Millisecond):
			}
			if r.modem.left() != 1 {
				t.Fatal("the notification was deleted")
			}
		})
	}
}

// The centre notifies again of a message it was not told the retrieval of.
// That is the same message, with the same ID.
func TestNotifiedAgain(t *testing.T) {
	r, got := receiving(t)
	r.modem.mu.Lock()
	r.modem.pages = map[string][]byte{"http://mmsc.example/m": []byte("\x8c\x84\x84\x83hello")}
	r.modem.postErr = errors.New("no answer")
	r.modem.mu.Unlock()
	r.modem.store(dataParts(wapPush("http://mmsc.example/m"), 7)...)
	first := within(t, got, "the message")
	r.modem.store(dataParts(wapPush("http://mmsc.example/m"), 8)...)
	select {
	case again := <-got:
		if again.ID != first.ID {
			t.Fatalf("one message was delivered as %s and as %s", first.ID, again.ID)
		}
	case <-time.After(300 * time.Millisecond):
	}
}
