package modem

import (
	"context"
	"errors"
	"github.com/in-jun/modem-sip-gateway/internal/at"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// script is a modem that answers each command from a table.
type script struct {
	r       *io.PipeReader
	w       *io.PipeWriter
	mu      sync.Mutex
	answers map[string]string
	got     []string
}

func newScript(answers map[string]string) *script {
	r, w := io.Pipe()
	return &script{r: r, w: w, answers: answers}
}

func (s *script) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *script) Close() error               { s.w.Close(); return s.r.Close() }
func (s *script) Write(p []byte) (int, error) {
	cmd := strings.TrimRight(string(p), "\r")
	s.mu.Lock()
	s.got = append(s.got, cmd)
	ans, ok := s.answers[cmd]
	s.mu.Unlock()
	if !ok {
		ans = "OK"
	}
	if ans == "> " {
		go s.w.Write([]byte("\r\n> ")) // the data prompt has no line end
		return len(p), nil
	}
	if ans == "" {
		return len(p), nil
	}
	go s.w.Write([]byte("\r\n" + ans + "\r\n"))
	return len(p), nil
}
func (s *script) say(line string) { s.w.Write([]byte("\r\n" + line + "\r\n")) }
func (s *script) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

func open(t *testing.T, answers map[string]string) (*Modem, *script) {
	t.Helper()
	if answers == nil {
		answers = map[string]string{}
	}
	if _, ok := answers["AT+CGSN"]; !ok {
		answers["AT+CGSN"] = "490154203237518\r\n\r\nOK"
	}
	if _, ok := answers["AT+CPIN?"]; !ok {
		answers["AT+CPIN?"] = "+CPIN: READY\r\n\r\nOK"
	}
	s := newScript(answers)
	m, err := Open(context.Background(), s, Quectel, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, s
}

func TestInit(t *testing.T) {
	m, s := open(t, nil)
	if m.IMEI != "490154203237518" {
		t.Fatalf("IMEI = %q", m.IMEI)
	}
	want := []string{"ATE0", "AT+CMEE=1", "AT+CGSN", "AT+CPIN?", "AT+CMGF=0", `AT+CPMS="SM","SM","SM"`, "AT+CNMI=2,1,0,1,0", "AT^DSCI=1", "AT+QMIC=8192,8192", "AT+QRXGAIN=8192"}
	if got := s.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q", got)
	}
}

func TestInitFailsWithoutSIM(t *testing.T) {
	s := newScript(map[string]string{"AT+CGSN": "1\r\n\r\nOK", "AT+CPIN?": "+CME ERROR: 10"})
	if _, err := Open(context.Background(), s, Quectel, true, nil); err == nil {
		t.Fatal("opened without a SIM")
	}
}

func TestCalls(t *testing.T) {
	m, _ := open(t, map[string]string{
		// A data bearer, an incoming national call, a held international one.
		"AT+CLCC": "+CLCC: 1,1,0,1,0,\"\",128\r\n+CLCC: 2,1,4,0,0,\"01012345678\",129\r\n+CLCC: 3,0,1,0,0,\"821012345678\",145\r\n\r\nOK",
	})
	calls, err := m.Calls(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Call{
		{Index: 2, State: Incoming, Number: "01012345678"},
		{Index: 3, Outgoing: true, State: Held, Number: "+821012345678"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestCause(t *testing.T) {
	// As a modem answered: after a far end that refused the call, after a
	// call ended on this side, and for a data connection.
	for answer, want := range map[string]int{
		"+CEER: 1,16\r\n\r\nOK": 16, "+CEER: 1,17\r\n\r\nOK": 17, "+CEER: 0,29\r\n\r\nOK": 0, "+CEER: 5,36\r\n\r\nOK": 0,
		"+CEER: 1,0\r\n\r\nOK": 0, "+CEER: 1,128\r\n\r\nOK": 0, "+CEER: 1,x\r\n\r\nOK": 0, "+CEER: User busy\r\n\r\nOK": 0, "+CEER: 1\r\n\r\nOK": 0, "OK": 0,
	} {
		m, _ := open(t, map[string]string{"AT+CEER": answer})
		if got, err := m.Cause(context.Background()); err != nil || got != want {
			t.Errorf("%q: %d, %v", answer, got, err)
		}
	}
	m, _ := open(t, map[string]string{"AT+CEER": "+CME ERROR: 3"})
	if _, err := m.Cause(context.Background()); err == nil {
		t.Error("an error of the modem was not reported")
	}
}

func TestStatus(t *testing.T) {
	for name, c := range map[string]struct {
		answers map[string]string
		want    Status
	}{
		// As a modem on LTE answered.
		"registered": {map[string]string{"AT+CREG?": "+CREG: 0,1\r\n\r\nOK", "AT+COPS?": "+COPS: 0,0,\"Operator\",7\r\n\r\nOK", "AT+CSQ": "+CSQ: 25,99\r\n\r\nOK"},
			Status{Registered: true, Operator: "Operator", Technology: "E-UTRAN", Signal: -63}},
		"roaming": {map[string]string{"AT+CREG?": "+CREG: 2,5,\"1A2B\",\"0C3D\"\r\n\r\nOK", "AT+COPS?": "+COPS: 0,0,\"Other\",2\r\n\r\nOK", "AT+CSQ": "+CSQ: 0,99\r\n\r\nOK"},
			Status{Registered: true, Roaming: true, Operator: "Other", Technology: "UTRAN", Signal: -113}},
		"searching": {map[string]string{"AT+CREG?": "+CREG: 0,2\r\n\r\nOK", "AT+COPS?": "+COPS: 0\r\n\r\nOK", "AT+CSQ": "+CSQ: 99,99\r\n\r\nOK"}, Status{}},
		"nothing":   {map[string]string{"AT+CSQ": "+CSQ: x\r\n\r\nOK", "AT+COPS?": "+COPS: 0,0,\"A\",99\r\n\r\nOK"}, Status{Operator: "A"}},
	} {
		m, _ := open(t, c.answers)
		if got, err := m.Status(context.Background()); err != nil || got != c.want {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	m, _ := open(t, map[string]string{"AT+COPS?": "+CME ERROR: 30"})
	if _, err := m.Status(context.Background()); err == nil {
		t.Error("an error of the modem was not reported")
	}
}

func TestEvents(t *testing.T) {
	m, s := open(t, nil)
	next := func(what string, want Event) {
		t.Helper()
		select {
		case got := <-m.Events():
			if got != want {
				t.Fatalf("after %s: %+v, want %+v", what, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no event after %s", what)
		}
	}
	s.say("RING")
	next("RING", Event{Kind: CallsChanged})
	s.say("^DSCI: 1,1,4,0,01012345678,129,0")
	next("the call's state", Event{Kind: CallsChanged})
	s.say(`+CMTI: "SM",7`)
	next("a stored message", Event{Kind: MessageStored})
	s.say("+CREG: 1") // of no interest
	// A status report is the line after its announcement, whatever that
	// line looks like.
	s.say("+CDS: 26")
	s.say("0006D30B811010325476F8622102510401636221025104216300")
	next("a status report", Event{Kind: StatusReported, PDU: "0006D30B811010325476F8622102510401636221025104216300"})
	// What happened several times before it was read is told once, and no
	// report is left out.
	for range 100 {
		s.say("RING")
		s.say(`+CMTI: "SM",7`)
	}
	s.say("+CDS: 2")
	s.say("00")
	s.say("+CDS: 2")
	s.say("01")
	s.say("NO CARRIER")
	var kinds []EventKind
	reports := ""
	for reports != "0001" {
		select {
		case e := <-m.Events():
			kinds = append(kinds, e.Kind)
			reports += e.PDU
		case <-time.After(2 * time.Second):
			t.Fatalf("events %v, reports %q", kinds, reports)
		}
	}
	if len(kinds) > 8 {
		t.Fatalf("%d events", len(kinds))
	}
}

func TestCallCommands(t *testing.T) {
	m, s := open(t, map[string]string{"ATD+821012345678;": "OK", "ATD999;": "NO CARRIER"})
	ctx := context.Background()
	before := len(s.commands())
	if err := m.Answer(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Dial(ctx, "+821012345678"); err != nil {
		t.Fatal(err)
	}
	if err := m.Dial(ctx, "999"); err == nil {
		t.Fatal("refused dial succeeded")
	}
	if err := m.Dial(ctx, "12;D34"); err == nil {
		t.Fatal("dialed a number with a command separator")
	}
	if err := m.SendTone(ctx, '#'); err != nil {
		t.Fatal(err)
	}
	if err := m.SendTone(ctx, ';'); err == nil {
		t.Fatal("sent an invalid tone")
	}
	if err := m.Hangup(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"AT+QPCMV=1,2", "ATA", "AT+QPCMV=1,2", "ATD+821012345678;",
		"AT+QPCMV=1,2", "ATD999;", "AT+VTS=#", "AT+CHUP"}
	if got := s.commands()[before:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q", got)
	}
}

func TestLocate(t *testing.T) {
	root := t.TempDir()
	mk := func(path, content string) {
		t.Helper()
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(to, path string) {
		t.Helper()
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.Symlink(filepath.Join(root, to), full); err != nil {
			t.Fatal(err)
		}
	}
	mk("dev/ttyUSB2", "")
	mk("dev/ttyS0", "")
	link("dev/ttyUSB2", "dev/serial/by-id/modem")
	mk("sys/devices/usb3/devnum", "1")
	mk("sys/devices/usb3/3-1/busnum", "3")
	mk("sys/devices/usb3/3-1/devnum", "33")
	mk("sys/devices/usb3/3-1/3-1:1.2/ttyUSB2/dev", "188:2")
	mk("sys/devices/usb3/3-1/3-1:1.4/usbmisc/cdc-wdm0/dev", "180:0")
	mk("sys/devices/usb3/3-1/3-1:1.5/sound/card2/id", "modem")
	mk("sys/devices/usb3/3-2/3-2:1.0/sound/card3/id", "another")
	mk("sys/devices/serial0/type", "4")
	link("sys/devices/usb3/3-1/3-1:1.2/ttyUSB2", "sys/class/tty/ttyUSB2/device")
	link("sys/devices/serial0", "sys/class/tty/ttyS0/device")
	sys, dev := filepath.Join(root, "sys"), filepath.Join(root, "dev")
	for port, want := range map[string]Device{
		"serial/by-id/modem": {TTY: filepath.Join(dev, "ttyUSB2"), Card: 2, Control: "/dev/cdc-wdm0", USB: "/dev/bus/usb/003/033"},
		"ttyS0":              {TTY: filepath.Join(dev, "ttyS0"), Card: -1},
	} {
		if got, err := Locate(sys, filepath.Join(dev, port)); err != nil || got != want {
			t.Errorf("%s: %+v, %v", port, got, err)
		}
	}
	if _, err := Locate(sys, filepath.Join(dev, "ttyUSB9")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a port that is not there: %v", err)
	}
}

func TestMessages(t *testing.T) {
	m, s := open(t, map[string]string{
		"AT+CMGL=4":  "+CMGL: 0,1,,24\r\n07AA\r\n+CMGL: 1,3,,24\r\n07CC\r\n+CMGL: 2,2,,24\r\n07DD\r\n+CMGL: 3,0,,30\r\n07BB\r\n\r\nOK",
		"AT+CMGS=22": "> ",
		"0001\x1a":   "+CMGS: 41\r\n\r\nOK",
	})
	ctx := context.Background()
	got, err := m.Messages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The received ones: what is stored as sent or to send is passed over.
	if want := []Message{{0, "07AA"}, {3, "07BB"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("messages = %+v", got)
	}
	if err := m.DeleteMessage(ctx, 3); err != nil {
		t.Fatal(err)
	}
	ref, err := m.SendMessage(ctx, "0001", 22)
	if err != nil || ref != 41 {
		t.Fatalf("ref = %d, %v", ref, err)
	}
	cmds := s.commands()
	if cmds[len(cmds)-3] != "AT+CMGD=3" {
		t.Fatalf("commands = %q", cmds)
	}
}

func TestHTTP(t *testing.T) {
	url := "http://mmsc.example:9083/m/1"
	post := "POST /ack HTTP/1.1\r\nHost: mmsc.example\r\nContent-Type: application/x\r\nContent-Length: 3\r\n\r\nabc"
	m, s := open(t, map[string]string{
		"AT+QIACT?":               "OK", // the data connection is down
		"AT+QIDEACT=1":            "OK",
		"AT+QHTTPURL=28,80":       "CONNECT",
		url:                       "OK",
		"AT+QHTTPGET=80":          "OK\r\n\r\n+QHTTPGET: 0,200,10",
		"AT+QHTTPREAD=80":         "CONNECT\r\n0123\r\nOK\r\n\r\nOK\r\n\r\n+QHTTPREAD: 0",
		"AT+QHTTPURL=23,80":       "CONNECT",
		"http://mmsc.example/ack": "OK",
		"AT+QHTTPPOST=" + strconv.Itoa(len(post)) + ",80,80": "CONNECT",
		post: "OK\r\n\r\n+QHTTPPOST: 0,200,0",
	})
	old := dataLinger
	dataLinger = 100 * time.Millisecond
	defer func() { dataLinger = old }()
	ctx := context.Background()
	before := len(s.commands())
	got, err := m.Get(ctx, url)
	if err != nil || string(got) != "0123\r\nOK\r\n" {
		t.Fatalf("body %q, %v", got, err)
	}
	want := []string{"AT+QIACT?", "AT+QIACT=1", `AT+QHTTPCFG="contextid",1`, `AT+QHTTPCFG="responseheader",0`, `AT+QHTTPCFG="requestheader",0`,
		"AT+QHTTPURL=28,80", url, "AT+QHTTPGET=80", "AT+QHTTPREAD=80"}
	if cmds := s.commands()[before:]; !reflect.DeepEqual(cmds, want) {
		t.Fatalf("commands = %q", cmds)
	}
	if got, err := m.Post(ctx, "http://mmsc.example/ack", "application/x", []byte("abc")); err != nil || got != nil {
		t.Fatalf("body %q, %v", got, err)
	}
	s.mu.Lock()
	s.answers["AT+QHTTPGET=80"] = "OK\r\n\r\n+QHTTPGET: 0,404"
	s.mu.Unlock()
	if _, err := m.Get(ctx, url); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v", err)
	}
	if _, err := m.Get(ctx, "not a url"); err == nil {
		t.Fatal("bad URL accepted")
	}
	// The data connection is up for the requests only: it stayed up
	// between them, and is taken down once after the last.
	down := func() (n int) {
		for _, c := range s.commands() {
			if c == "AT+QIDEACT=1" {
				n++
			}
		}
		return n
	}
	if n := down(); n != 0 {
		t.Fatalf("taken down %d times between the requests", n)
	}
	time.Sleep(3 * dataLinger)
	if n := down(); n != 1 {
		t.Fatalf("taken down %d times", n)
	}
}

func TestValidNumber(t *testing.T) {
	for s, want := range map[string]bool{"01012345678": true, "+821012345678": true, "114": true,
		"**21*01012345678#": true, "##002#": true, "*#06#": true, "0101ABC": true,
		"": false, "+": false, "alice": false, "010-1234": false, "0101D": false, "0101a": false, "0101I": false, "0101>": false,
		"0101;": false, "0101,2": false, strings.Repeat("1", 33): false} {
		if ValidNumber(s) != want {
			t.Errorf("ValidNumber(%q) = %v", s, !want)
		}
	}
}

// FuzzLines checks that no line a modem gives makes its readers panic, and
// that a call read from one is a voice call in a state there is.
func FuzzLines(f *testing.F) {
	for _, s := range []string{`1,0,0,0,0,"01012345678",129`, `2,1,4,0,0,"821012345678",145`, `1,1,5,0,0`, `1,0,2,1,0,"1",129`, `"a,b",,"c`, ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		at.Fields(s)
		if c, ok := parseCLCC(s); ok && (c.State < Active || c.State > Waiting) {
			t.Fatalf("%q read as %+v", s, c)
		}
		ValidNumber(s)
	})
}

// What the profile names as the model's way to say that it cannot tell its
// calls is told apart from any other refusal.
func TestCallsUnknown(t *testing.T) {
	m, _ := open(t, map[string]string{"AT+CLCC": "+CME ERROR: 100"})
	if _, err := m.Calls(context.Background()); !errors.Is(err, ErrCallsUnknown) {
		t.Fatalf("err = %v", err)
	}
	m, _ = open(t, map[string]string{"AT+CLCC": "+CME ERROR: 10"})
	if _, err := m.Calls(context.Background()); err == nil || errors.Is(err, ErrCallsUnknown) {
		t.Fatalf("err = %v", err)
	}
}
