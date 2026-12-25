package modem

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
)

// slow is a modem that answers after a delay the test names for a command.
type slow struct {
	*io.PipeReader
	w     *io.PipeWriter
	delay map[string]time.Duration
	reply map[string]string
	mu    sync.Mutex
	got   []string
}

func newSlow() *slow {
	r, w := io.Pipe()
	return &slow{PipeReader: r, w: w, delay: map[string]time.Duration{},
		reply: map[string]string{"AT+CGSN": "490154203237518\r\n\r\nOK\r\n", "AT+CPIN?": "+CPIN: READY\r\n\r\nOK\r\n"}}
}
func (s *slow) Close() error { s.w.Close(); return s.PipeReader.Close() }
func (s *slow) Write(p []byte) (int, error) {
	cmd := strings.TrimSuffix(string(p), "\r")
	s.mu.Lock()
	s.got = append(s.got, cmd)
	s.mu.Unlock()
	ans, ok := s.reply[cmd]
	if !ok {
		ans = "OK\r\n"
	}
	go func() {
		time.Sleep(s.delay[cmd])
		if ans != "" {
			s.w.Write([]byte("\r\n" + ans))
		}
	}()
	return len(p), nil
}

// The network decides how long these take: the maker's manual allows 90 s
// for "+CHUP" and "A", and 120 s for "+CMGS". Being slow is no failure of
// the port.
func TestSlowNetworkCommands(t *testing.T) {
	for _, c := range []struct {
		name, cmd string
		takes     time.Duration
		do        func(context.Context, *Modem) error
	}{
		{"hangup", "AT+CHUP", 8 * time.Second, func(ctx context.Context, m *Modem) error { return m.Hangup(ctx) }},
		{"answer", "ATA", 40 * time.Second, func(ctx context.Context, m *Modem) error { return m.Answer(ctx) }},
		{"text", "0001\x1a", 70 * time.Second, func(ctx context.Context, m *Modem) error { _, err := m.SendMessage(ctx, "0001", 22); return err }},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSlow()
				s.reply["AT+CMGS=22"], s.reply["0001\x1a"] = "> ", "+CMGS: 1\r\n\r\nOK\r\n"
				s.delay[c.cmd] = c.takes
				m, err := Open(t.Context(), s, Quectel, true, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()
				if err := c.do(t.Context(), m); err != nil {
					t.Errorf("%s answered after %v: %v", c.name, c.takes, err)
				}
				synctest.Wait()
				time.Sleep(2 * time.Minute)
			})
		})
	}
}

// Without a SIM the modem is opened anew every few seconds: nothing that
// is stored may be written each time.
func TestNothingStoredWithoutSIM(t *testing.T) {
	s := newScript(map[string]string{"AT+CGSN": "1\r\n\r\nOK", "AT+CPIN?": "+CME ERROR: 10"})
	if _, err := Open(context.Background(), s, Quectel, true, nil); err == nil {
		t.Fatal("opened")
	}
	if slices.Contains(s.commands(), `AT+CPMS="SM","SM","SM"`) || slices.Contains(s.commands(), "AT+QMIC=8192,8192") {
		t.Fatalf("stored settings written before the SIM was looked at: %q", s.commands())
	}
}

// Registered with "CSFB not preferred" is registered (3GPP TS 27.007
// section 7.2).
func TestRegisteredCSFBNotPreferred(t *testing.T) {
	for stat, roaming := range map[string]bool{"9": false, "10": true} {
		m, _ := open(t, map[string]string{"AT+CREG?": "+CREG: 0," + stat + "\r\n\r\nOK", "AT+COPS?": "+COPS: 0,0,\"A\",7\r\n\r\nOK", "AT+CSQ": "+CSQ: 20,99\r\n\r\nOK"})
		if s, err := m.Status(context.Background()); err != nil || !s.Registered || s.Roaming != roaming {
			t.Errorf("stat %s: %+v, %v", stat, s, err)
		}
	}
}

// A modem that stops answering at any command of the opening is one that
// does not answer.
func TestSilentAtEachStep(t *testing.T) {
	for _, cmd := range []string{"ATE0", "AT+CNMI=2,1,0,1,0", "AT+CGSN", "AT+CPIN?"} {
		synctest.Test(t, func(t *testing.T) {
			s := newSlow()
			s.reply[cmd] = ""
			if _, err := Open(t.Context(), s, Quectel, true, nil); !errors.Is(err, at.ErrTimeout) {
				t.Errorf("%s: %v is not known as a timeout", cmd, err)
			}
		})
	}
}

// The end of the service ends the wait for an HTTP request's outcome.
func TestHTTPStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlow()
		m, err := Open(t.Context(), s, Quectel, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		m.Get(ctx, "http://mmsc.example/m")
		took := time.Since(start)
		m.Close()
		if took > 10*time.Second {
			t.Fatalf("Get went on for %v after its context had ended", took-time.Second)
		}
	})
}
