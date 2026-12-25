package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/mms"
	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/number"
	"github.com/in-jun/modem-sip-gateway/internal/pdu"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// stamp encodes a service centre time stamp.
func stamp(at time.Time) string {
	at = at.UTC()
	var b strings.Builder
	for _, v := range []int{at.Year() % 100, int(at.Month()), at.Day(), at.Hour(), at.Minute(), at.Second(), 0} {
		fmt.Fprintf(&b, "%d%d", v%10, v/10)
	}
	return b.String()
}

// asDeliver turns submit PDUs into the deliver PDUs their recipient gets
// when the network took them at the given time.
func asDeliver(t *testing.T, from, text string, ref uint8) []string {
	t.Helper()
	return asDeliverAt(t, from, text, ref, time.Now())
}

func asDeliverAt(t *testing.T, from, text string, ref uint8, at time.Time) []string {
	t.Helper()
	subs, err := pdu.EncodeSubmit(from, text, ref, false)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range subs {
		h := s.Hex[2:]
		first := "04"
		if h[:2] == "41" {
			first = "44"
		}
		digits := len(strings.TrimPrefix(from, "+"))
		addrEnd := 4 + 4 + (digits+1)/2*2
		out = append(out, "00"+first+h[4:addrEnd]+h[addrEnd:addrEnd+4]+stamp(at)+h[addrEnd+4:])
	}
	return out
}

// during sets a variable for the time of a test, which is before what reads
// it is started.
func during[T any](t *testing.T, v *T, value T) {
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

func TestTextFromModemToTrunk(t *testing.T) {
	during(t, &partsWait, time.Second)
	texts := make(chan string, 4)
	refuse := make(chan int, 1)
	r := newRigWith(t, false, func(peer *sip.Config, gw *Config) {
		peer.OnMessage = func(from sip.Addr, to, ct string, body []byte) int {
			select {
			case status := <-refuse:
				return status
			default:
			}
			if ct != "text/plain;charset=UTF-8" {
				body = append(body, " "+ct...)
			}
			texts <- from.URI.User + ">" + to + ":" + string(body)
			return 200
		}
	})
	r.modem.store(asDeliver(t, "+821012345678", "안녕하세요", 1)...)
	if got := within(t, texts, "MESSAGE"); got != "+821012345678>+821000000000:안녕하세요" {
		t.Fatalf("text = %q", got)
	}
	eventually(t, "the message to be deleted", func() bool { return r.modem.left() == 0 })

	// The parts of a long text are joined, in whatever order they arrive.
	long := strings.Repeat("긴 문자 시험입니다. ", 20)
	parts := asDeliver(t, "01012345678", long, 9)
	if len(parts) < 3 {
		t.Fatalf("%d parts", len(parts))
	}
	r.modem.store(parts[2], parts[0])
	r.modem.store(parts[1])
	r.modem.store(parts[3:]...)
	if got := within(t, texts, "long MESSAGE"); got != "+821012345678>+821000000000:"+long {
		t.Fatalf("text = %q", got)
	}
	eventually(t, "the parts to be deleted", func() bool { return r.modem.left() == 0 })

	// A long text whose other parts never came is delivered as it is, once
	// they were waited for here: that the centre held it does not count.
	old := asDeliverAt(t, "0109", long, 3, time.Now().Add(-time.Hour))
	r.modem.store(old[0])
	select {
	case got := <-texts:
		t.Fatalf("a part was delivered at once: %q", got)
	case <-time.After(partsWait + 200*time.Millisecond):
	}
	r.gw.messageStored() // as the next minute would
	if got := within(t, texts, "partial MESSAGE"); !strings.HasPrefix(long, strings.TrimPrefix(got, "+82109>+821000000000:")) || len(got) < 60 {
		t.Fatalf("text = %q", got)
	}

	// A text the trunk refuses stays in the modem.
	refuse <- 503
	r.modem.store(asDeliver(t, "0101", "keep", 2)...)
	eventually(t, "the refusal", func() bool { return len(refuse) == 0 })
	if r.modem.left() != 1 {
		t.Fatal("an undelivered text was deleted")
	}
	r.gw.messageStored() // as the next message or the next minute would
	if got := within(t, texts, "the text again"); got != "+82101>+821000000000:keep" {
		t.Fatalf("text = %q", got)
	}
	eventually(t, "the text to be deleted", func() bool { return r.modem.left() == 0 })
	// A data message goes as it is.
	r.modem.store("00440B918210214365F70004" + stamp(time.Now()) + "0A" + "06050423F423F4" + "AABBCC")
	if got := within(t, texts, "the data"); got != "+28011234567>+821000000000:\xaa\xbb\xcc application/octet-stream" {
		t.Fatalf("data = %q", got)
	}
	eventually(t, "the data to be deleted", func() bool { return r.modem.left() == 0 })
	// So does what cannot be read.
	r.modem.store("00FF")
	if got := within(t, texts, "the unreadable message"); got != "anonymous>+821000000000:00FF application/octet-stream" {
		t.Fatalf("data = %q", got)
	}
	eventually(t, "it to be deleted", func() bool { return r.modem.left() == 0 })
}

func TestTextFromTrunkToModem(t *testing.T) {
	r := newRig(t, false)
	ctx := context.Background()
	if err := r.peer.SendMessage(ctx, "peer", "", "+821012345678", "text/plain;charset=UTF-8", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the text to be sent", func() bool {
		r.modem.mu.Lock()
		defer r.modem.mu.Unlock()
		return len(r.modem.sent) == 1
	})
	want, _ := pdu.EncodeSubmit("+821012345678", "hello", 1, false)
	if r.modem.sent[0] != want[0].Hex {
		t.Fatalf("sent %s", r.modem.sent[0])
	}
	var se *sip.StatusError
	if err := r.peer.SendMessage(ctx, "peer", "", "+8210", "image/png", []byte{1}); !errors.As(err, &se) || se.Status != 415 {
		t.Fatalf("err = %v", err)
	}
	if err := r.peer.SendMessage(ctx, "peer", "", "alice", "text/plain", []byte("x")); !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("err = %v", err)
	}
	if err := r.peer.SendMessage(ctx, "peer", "", "+", "text/plain", []byte("x")); !errors.As(err, &se) || se.Status != 484 {
		t.Fatalf("err = %v", err)
	}
	// The outcome of a send is reported.
	r.modem.mu.Lock()
	r.modem.sendErr = errors.New("no service")
	r.modem.mu.Unlock()
	outcome := make(chan error, 1)
	if err := r.gw.SendText("0101", "x", false, func(_ string, err error) { outcome <- err }); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome"); err == nil || err.Error() != "no service" {
		t.Fatalf("outcome = %v", err)
	}
}

// wapPush wraps a notification as the data of a WAP push.
func wapPush(location string) []byte {
	b := []byte{0x01, 0x06, 0x03, 0xbe, 0xaf, 0x84, 0x8c, 0x82, 0x98}
	b = append(b, "TID7\x00"...)
	b = append(b, 0x8d, 0x92, 0x83)
	return append(append(b, location...), 0)
}

// dataParts splits data into the PDUs of a concatenated 8-bit message to
// the WAP push port.
func dataParts(data []byte, ref byte) []string {
	const max = 128
	n := (len(data) + max - 1) / max
	var out []string
	for i := range n {
		chunk := data[i*max : min(len(data), (i+1)*max)]
		udh := []byte{0x0b, 0x05, 0x04, 0x0b, 0x84, 0x23, 0xf0, 0x00, 0x03, ref, byte(n), byte(i + 1)}
		out = append(out, fmt.Sprintf("00440B818210214365F70004%s%02X%X%X", stamp(time.Now()), len(udh)+len(chunk), udh, chunk))
	}
	return out
}

func TestMultimediaMessage(t *testing.T) {
	during(t, &fetchAgain, []time.Duration{0, 0})
	got := make(chan Message, 2)
	var refusing, refused atomic.Bool
	var refusedID atomic.Value
	refusing.Store(true)
	r := newRigWith(t, false, func(_ *sip.Config, gw *Config) {
		gw.MMSC = "http://mmsc.example/ack"
		gw.Deliver = func(_ context.Context, m Message) error {
			if refusing.Load() {
				refusedID.Store(m.ID)
				refused.Store(true)
				return errors.New("not now")
			}
			got <- m
			return nil
		}
	})
	// A retrieved message: a text and an image.
	body := []byte{0x8c, 0x84, 0x8b}
	body = append(body, "id1\x00"...)
	body = append(body, 0x89, 0x0d, 0x80)
	body = append(body, "01012345678\x00"...)
	body = append(body, 0x96)
	body = append(body, "Hi\x00"...)
	body = append(body, 0x84, 0xa3, 0x02) // multipart.mixed, two parts
	body = append(body, 0x01, 0x05, 0x83)
	body = append(body, "hello"...)
	body = append(body, 0x01, 0x04, 0x9e, 0xff, 0xd8, 0xff, 0xe0)
	location := "http://mmsc.example:9083/m/" + strings.Repeat("x", 120) // long enough for two parts
	r.modem.mu.Lock()
	r.modem.pages = map[string][]byte{location: body}
	r.modem.mu.Unlock()

	// While the receiver refuses, the notification stays and nothing is
	// acknowledged.
	parts := dataParts(wapPush(location), 7)
	if len(parts) != 2 {
		t.Fatalf("%d parts", len(parts))
	}
	r.modem.store(parts[0])
	r.modem.store(parts[1])
	eventually(t, "the refusal", refused.Load)
	if r.modem.left() != 2 || len(r.modem.posted) != 0 {
		t.Fatalf("%d left, posted %q", r.modem.left(), r.modem.posted)
	}
	refusing.Store(false)
	r.gw.messageStored()
	m := within(t, got, "the message")
	r.modem.mu.Lock()
	fetched := len(r.modem.fetched)
	r.modem.mu.Unlock()
	if fetched != 1 {
		t.Fatalf("fetched %d times", fetched)
	}
	if m.ID == "" || m.ID != refusedID.Load() {
		t.Fatalf("delivered again as %q, first as %q", m.ID, refusedID.Load())
	}
	if m.From != "+821012345678" || m.Subject != "Hi" || m.Body != "hello" || len(m.Media) != 1 || m.Media[0].ContentType != "image/jpeg" || len(m.Media[0].Data) != 4 {
		t.Fatalf("%+v", m)
	}
	eventually(t, "the notification to be deleted and acknowledged", func() bool {
		r.modem.mu.Lock()
		defer r.modem.mu.Unlock()
		return len(r.modem.posted) == 1
	})
	if want := "http://mmsc.example/ack application/vnd.wap.mms-message \x8c\x83\x98TID7\x00\x8d\x92\x95\x81"; r.modem.posted[0] != want {
		t.Fatalf("posted %q", r.modem.posted[0])
	}
	if r.modem.left() != 0 {
		t.Fatal("the notification was not deleted")
	}

	// A message that cannot be fetched stays, and is given up after a few
	// tries; data for another application is delivered as it is.
	r.modem.store(dataParts(wapPush("http://mmsc.example/gone"), 8)...)
	r.modem.store("00440B918210214365F70004" + stamp(time.Now()) + "0A" + "06050423F423F4" + "AABBCC")
	m = within(t, got, "the data message")
	if m.Port != 9204 || !bytes.Equal(m.Data, []byte{0xaa, 0xbb, 0xcc}) || m.From != "+28011234567" || m.Body != "" {
		t.Fatalf("%+v", m)
	}
	eventually(t, "only the notification to be left", func() bool { return r.modem.left() == 1 })
	tries := 1 + len(fetchAgain)
	gone := func() (n int) {
		r.modem.mu.Lock()
		defer r.modem.mu.Unlock()
		for _, u := range r.modem.fetched {
			if u == "http://mmsc.example/gone" {
				n++
			}
		}
		return n
	}
	for range 2 * tries {
		before := gone()
		r.gw.messageStored()
		eventually(t, "the next try", func() bool { return gone() > before || gone() == tries })
	}
	time.Sleep(50 * time.Millisecond)
	if gone() != tries || r.modem.left() != 1 {
		t.Fatalf("fetched %d times, %d left", gone(), r.modem.left())
	}

	// A notification that names no place on the web is not followed: it is
	// delivered as the data it is.
	push := wapPush("file:///etc/passwd")
	r.modem.store(dataParts(push, 9)...)
	if m = within(t, got, "the notification"); m.Port != 2948 || !bytes.Equal(m.Data, push) || len(m.Media) != 0 {
		t.Fatalf("%+v", m)
	}
	if n := len(r.modem.fetched); n != 1+tries {
		t.Fatalf("%d fetches: %q", n, r.modem.fetched)
	}
}

// Without a webhook a multimedia message stays in the modem unfetched, and
// texts still go to the trunk.
func TestMultimediaMessageWithoutWebhook(t *testing.T) {
	r := newRigWith(t, false, func(peer *sip.Config, _ *Config) {
		peer.OnMessage = func(sip.Addr, string, string, []byte) int { return 200 }
	})
	r.modem.store(dataParts(wapPush("http://mmsc.example/m"), 7)...)
	r.modem.store(asDeliver(t, "0101", "text", 2)...)
	r.gw.messageStored()
	eventually(t, "the text to be taken", func() bool { return r.modem.left() == 1 })
	r.gw.messageStored()
	time.Sleep(50 * time.Millisecond)
	if r.modem.left() != 1 || len(r.modem.fetched) != 0 {
		t.Fatalf("%d left, fetched %q", r.modem.left(), r.modem.fetched)
	}
}

// With a trunk that does not take MESSAGE and nothing else to take them,
// messages stay in the modem and the trunk is not asked again.
func TestNothingTakesMessages(t *testing.T) {
	r := newRig(t, false)
	eventually(t, "the trunk to tell what it takes", func() bool { return !r.gw.ua.Allows(sip.MESSAGE) })
	r.modem.store(asDeliver(t, "0101", "keep", 2)...)
	r.gw.messageStored()
	time.Sleep(100 * time.Millisecond)
	if r.modem.left() != 1 {
		t.Fatal("the message is gone")
	}
}

func TestSendMultimedia(t *testing.T) {
	const centre = "http://mmsc.example/send"
	r := newRigWith(t, false, func(_ *sip.Config, gw *Config) { gw.MMSC = centre })
	accepted := append([]byte{0x8c, 0x81, 0x92, 0x80, 0x8b}, "id-1\x00"...)
	r.modem.mu.Lock()
	r.modem.pages = map[string][]byte{"POST " + centre: accepted}
	r.modem.mu.Unlock()
	posted := func() []string {
		r.modem.mu.Lock()
		defer r.modem.mu.Unlock()
		return append([]string(nil), r.modem.posted...)
	}
	outcome := make(chan error, 1)
	done := func(_ string, err error) { outcome <- err }
	media := []Media{{ContentType: "image/jpeg", Name: "cat.jpg", Data: []byte{0xff, 0xd8}}}

	if err := r.gw.SendMultimedia("+82-10-1234-5678", "제목", "안녕", media, false, done); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome"); err != nil {
		t.Fatal(err)
	}
	// What went to the centre is the message: to the number, the text
	// before the attachment.
	sent := posted()
	prefix := centre + " " + mms.ContentType + " "
	if len(sent) != 1 || !strings.HasPrefix(sent[0], prefix) {
		t.Fatalf("posted %q", sent)
	}
	body := []byte(strings.TrimPrefix(sent[0], prefix))
	if !bytes.Contains(body, []byte("+821012345678/TYPE=PLMN\x00")) {
		t.Fatalf("% x", body)
	}
	body[1] = 0x84 // as its receiver retrieves it
	msg, err := mms.ParseMessage(body)
	if err != nil || msg.Subject != "제목" || len(msg.Parts) != 2 || msg.Parts[0].ContentType != "text/plain;charset=utf-8" || string(msg.Parts[0].Data) != "안녕" ||
		msg.Parts[1].ContentType != "image/jpeg" || msg.Parts[1].Name != "cat.jpg" || !bytes.Equal(msg.Parts[1].Data, []byte{0xff, 0xd8}) {
		t.Fatalf("%+v, %v", msg, err)
	}

	// The centre's refusal, an answer that is none, and a request that
	// did not get through are failures.
	for answer, want := range map[string]string{
		"\x8c\x81\x92\x87\x93too large\x00": "mms: the centre refused the message: content not accepted: too large",
		"":                                  "mms: message type 0 is not the answer to a sent message",
		"<html>":                            "mms: truncated",
	} {
		r.modem.mu.Lock()
		r.modem.pages["POST "+centre] = []byte(answer)
		r.modem.mu.Unlock()
		if err := r.gw.SendMultimedia("0101", "", "", media, false, done); err != nil {
			t.Fatal(err)
		}
		if err := within(t, outcome, "the outcome"); err == nil || err.Error() != want {
			t.Errorf("answer %q: %v", answer, err)
		}
	}
	r.modem.mu.Lock()
	r.modem.postErr = errors.New("modem: HTTP status 500")
	r.modem.mu.Unlock()
	if err := r.gw.SendMultimedia("0101", "", "x", nil, false, done); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome"); err == nil || err.Error() != "modem: HTTP status 500" {
		t.Fatalf("%v", err)
	}
	r.modem.mu.Lock()
	r.modem.postErr, r.modem.pages["POST "+centre] = nil, accepted
	r.modem.mu.Unlock()

	// An attachment that cannot be written fails the message and sends
	// nothing.
	before := len(posted())
	if err := r.gw.SendMultimedia("0101", "", "", []Media{{ContentType: "image"}}, false, done); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome"); err == nil || len(posted()) != before {
		t.Fatalf("%v, posted %d", err, len(posted())-before)
	}

	// A centre takes numbers only.
	for _, to := range []string{"alice", "*31#0101", "0101A", "+", ""} {
		if err := r.gw.SendMultimedia(to, "", "x", nil, false, nil); !errors.Is(err, number.ErrNotNumber) && !errors.Is(err, number.ErrIncomplete) {
			t.Errorf("%q: %v", to, err)
		}
	}

	// During a call none is sent, and a text is.
	r.modem.set(modem.Call{Index: 1, State: modem.Incoming})
	in := within(t, r.invites, "INVITE")
	call, peer := r.answer(in, false)
	defer peer.close()
	r.modem.expect(t, "answer")
	within(t, r.audio, "audio to open")
	before = len(posted())
	if err := r.gw.SendMultimedia("0101", "", "in the call", nil, false, done); !errors.Is(err, ErrInCall) {
		t.Fatalf("%v", err)
	}
	if err := r.gw.SendText("0101", "now", false, done); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome of the text"); err != nil || len(posted()) != before {
		t.Fatalf("%v, posted %d", err, len(posted())-before)
	}
	if err := call.Bye(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.modem.expect(t, "hangup")
	eventually(t, "the line to be free", func() bool { return r.gw.current() == nil })
	if err := r.gw.SendMultimedia("0101", "", "after the call", nil, false, done); err != nil {
		t.Fatal(err)
	}
	if err := within(t, outcome, "the outcome"); err != nil || len(posted()) != before+1 {
		t.Fatalf("%v, posted %d", err, len(posted())-before)
	}
}

// The report on a sent message is handed on with the name the centre gave
// the message when it took it, and leaves the modem.
func TestMultimediaReport(t *testing.T) {
	const centre = "http://mmsc.example/send"
	reports := make(chan Report, 1)
	r := newRigWith(t, false, func(_ *sip.Config, gw *Config) {
		gw.MMSC = centre
		gw.Report = func(rep Report) { reports <- rep }
		gw.Deliver = func(context.Context, Message) error { return errors.New("a report is no message") }
	})
	r.modem.mu.Lock()
	r.modem.pages = map[string][]byte{"POST " + centre: append([]byte{0x8c, 0x81, 0x92, 0x80, 0x8b}, "id-1\x00"...)}
	r.modem.mu.Unlock()
	name := make(chan string, 1)
	if err := r.gw.SendMultimedia("01012345678", "", "x", nil, true, func(ref string, _ error) { name <- ref }); err != nil {
		t.Fatal(err)
	}
	if ref := within(t, name, "the outcome"); ref != "id-1" {
		t.Fatalf("ref = %q", ref)
	}
	r.modem.mu.Lock()
	asked := strings.Contains(r.modem.posted[0], "/TYPE=PLMN\x00\x86\x80\x84")
	r.modem.mu.Unlock()
	if !asked {
		t.Fatal("no report was asked for")
	}
	report := []byte{0x01, 0x06, 0x03, 0xbe, 0xaf, 0x84, 0x8c, 0x86, 0x8d, 0x92, 0x8b}
	report = append(report, "id-1\x00\x9701012345678/TYPE=PLMN\x00\x85\x04\x69\x46\x2b\x80\x95\x81"...)
	r.modem.store(dataParts(report, 9)...)
	rep := within(t, reports, "the report")
	if rep.Ref != "id-1" || rep.To != "+821012345678" || !rep.Delivered || rep.Failure != "" || rep.Time.Unix() != 0x69462b80 {
		t.Fatalf("%+v", rep)
	}
	eventually(t, "the report to leave the modem", func() bool { return r.modem.left() == 0 })
}

// A text a report is asked for is reported once: received when every part
// of it was, or not to be when the centre gave up on one. A text no report
// is asked for asks the centre for none.
func TestTextReport(t *testing.T) {
	reports := make(chan Report, 1)
	r := newRigWith(t, false, func(_ *sip.Config, gw *Config) {
		gw.Report = func(rep Report) { reports <- rep }
		gw.Deliver = func(context.Context, Message) error { return errors.New("a report is no message") }
	})
	status := func(mr int, to, st string) string {
		return fmt.Sprintf("0006%02X%s%s%s%s", mr, to, stamp(time.Now()), stamp(time.Now()), st)
	}
	const to, other = "0B811010325476F8", "0B811010325476F9"
	name := make(chan string, 1)
	send := func(text string, report bool) string {
		t.Helper()
		if err := r.gw.SendText("01012345678", text, report, func(ref string, _ error) { name <- ref }); err != nil {
			t.Fatal(err)
		}
		return within(t, name, "the outcome")
	}
	if ref := send("x", false); ref != "" {
		t.Fatalf("ref = %q", ref)
	}
	long := send(strings.Repeat("가", 100), true) // two parts, with the references 2 and 3
	r.modem.mu.Lock()
	sent := append([]string(nil), r.modem.sent...)
	r.modem.mu.Unlock()
	if len(sent) != 3 || sent[0][2:4] != "01" || sent[1][2:4] != "61" || sent[2][2:4] != "61" || long == "" {
		t.Fatalf("sent %q, ref %q", sent, long)
	}
	report := func(pdus ...string) {
		for _, p := range pdus {
			r.modem.events <- modem.Event{Kind: modem.StatusReported, PDU: p}
		}
	}
	// Still tried, another number's, a text that is not waited for, and
	// the first part: nothing is told yet.
	report(status(2, to, "20"), status(3, other, "00"), status(1, to, "00"), status(2, to, "00"), "no report")
	select {
	case rep := <-reports:
		t.Fatalf("told early: %+v", rep)
	case <-time.After(200 * time.Millisecond):
	}
	report(status(3, to, "00"))
	if rep := within(t, reports, "the report"); rep.Ref != long || !rep.Delivered || rep.To != "+821012345678" {
		t.Fatalf("%+v", rep)
	}
	// The centre gives up on one part: that is the end of the text.
	failed := send(strings.Repeat("가", 100), true) // 4 and 5
	report(status(5, to, "46"))
	if rep := within(t, reports, "the report"); rep.Ref != failed || rep.Delivered || rep.Failure == "" {
		t.Fatalf("%+v", rep)
	}
	report(status(4, to, "00"))
	select {
	case rep := <-reports:
		t.Fatalf("told twice: %+v", rep)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSendMultimediaWithoutCentre(t *testing.T) {
	r := newRig(t, false)
	if err := r.gw.SendMultimedia("0101", "", "x", nil, false, nil); !errors.Is(err, ErrNoCentre) {
		t.Fatalf("%v", err)
	}
}
