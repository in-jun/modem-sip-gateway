package at

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fake is a modem: it records what is written and plays back what the test
// feeds it.
type fake struct {
	in      *io.PipeReader
	feed    *io.PipeWriter
	mu      sync.Mutex
	written []string
	onWrite func(s string)
}

func newFake() *fake {
	r, w := io.Pipe()
	return &fake{in: r, feed: w}
}

func (f *fake) Read(p []byte) (int, error) { return f.in.Read(p) }
func (f *fake) Close() error               { f.feed.Close(); return f.in.Close() }
func (f *fake) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.written = append(f.written, string(p))
	on := f.onWrite
	f.mu.Unlock()
	if on != nil {
		go on(string(p))
	}
	return len(p), nil
}
func (f *fake) say(s string) { f.feed.Write([]byte(s)) }

func isURC(l string) bool {
	return l == "RING" || l == "NO CARRIER" || strings.HasPrefix(l, "+CMTI:") || strings.HasPrefix(l, "+CREG:")
}

func TestResponseAndInterleavedURC(t *testing.T) {
	f := newFake()
	urcs := make(chan string, 8)
	c := New(f, isURC, func(l string) { urcs <- l })
	c.Start()
	defer c.Close()
	f.onWrite = func(s string) {
		if s == "AT+CLCC\r" {
			f.say("AT+CLCC\r\r\n+CLCC: 1,1,0,1,0,\"\",128\r\nNO CARRIER\r\nRING\r\n+CLCC: 2,1,4,0,0,\"0101234\",129\r\n\r\nOK\r\n")
		}
		if s == "AT+CREG?\r" {
			f.say("\r\n+CREG: 2,1\r\n+CREG: 5\r\n\r\nOK\r\n")
		}
	}
	got, err := c.Query(context.Background(), "AT+CLCC", "+CLCC:")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{`1,1,0,1,0,"",128`, `2,1,4,0,0,"0101234",129`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %q", got)
	}
	// The call result code of a call that ended meanwhile does not end the
	// command.
	if l := <-urcs; l != "NO CARRIER" {
		t.Fatalf("urc = %q", l)
	}
	if l := <-urcs; l != "RING" {
		t.Fatalf("urc = %q", l)
	}
	// A line with the prefix the command expects is its response even though
	// the same prefix is also used unsolicited.
	got, err = c.Query(context.Background(), "AT+CREG?", "+CREG:")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %q, %v", got, err)
	}
	f.say("\r\n+CMTI: \"SM\",3\r\n")
	if l := <-urcs; l != `+CMTI: "SM",3` {
		t.Fatalf("urc = %q", l)
	}
}

func TestErrors(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	c.Start()
	f.onWrite = func(s string) {
		switch s {
		case "AT+X\r":
			f.say("\r\n+CME ERROR: 10\r\n")
		case "ATD123;\r":
			f.say("\r\nNO CARRIER\r\n")
		}
	}
	var e *Error
	if err := c.Run(context.Background(), "AT+X"); !errors.As(err, &e) || e.Result != "+CME ERROR: 10" {
		t.Fatalf("err = %v", err)
	}
	if err := c.Run(context.Background(), "ATD123;"); !errors.As(err, &e) || e.Result != "NO CARRIER" {
		t.Fatalf("err = %v", err)
	}
	// A command that times out leaves the port in an unknown state, so the
	// port is closed.
	if _, err := c.Do(context.Background(), Command{Text: "AT+SLOW", Timeout: 20 * time.Millisecond}); err != ErrTimeout {
		t.Fatalf("err = %v", err)
	}
	<-c.Closed()
	if err := c.Run(context.Background(), "AT"); err != ErrClosed {
		t.Fatalf("err = %v", err)
	}
}

func TestDataPrompt(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	c.Start()
	defer c.Close()
	f.onWrite = func(s string) {
		switch s {
		case "AT+CMGS=12\r":
			f.say("\r\n> ")
		case "0011\x1a":
			f.say("\r\n+CMGS: 7\r\n\r\nOK\r\n")
		}
	}
	lines, err := c.Do(context.Background(), Command{Text: "AT+CMGS=12", Prefix: "+CMGS:", Data: []byte("0011\x1a")})
	if err != nil || len(lines) != 1 || lines[0] != "+CMGS: 7" {
		t.Fatalf("lines = %q, %v", lines, err)
	}
}

func TestFields(t *testing.T) {
	got := Fields(`1,1,4,0,0,"+82,10",145,""`)
	want := []string{"1", "1", "4", "0", "0", "+82,10", "145", ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields = %q", got)
	}
}

func TestConnectData(t *testing.T) {
	f := newFake()
	urcs := make(chan string, 4)
	c := New(f, func(l string) bool { return strings.HasPrefix(l, "+QHTTPGET:") }, func(l string) { urcs <- l })
	c.Start()
	defer c.Close()
	blob := "line one\r\nOK\r\n\x00\xff> binary"
	f.onWrite = func(s string) {
		switch s {
		case "AT+QHTTPURL=10,30\r":
			f.say("\r\nCONNECT\r\n")
		case "http://a/b":
			f.say("\r\nOK\r\n")
		case "AT+QHTTPREAD=60\r":
			// The data arrives in pieces, and looks like a response itself.
			f.say("\r\nCONNECT\r\n" + blob[:5])
			f.say(blob[5:] + "\r\nOK\r\n\r\n+QHTTPREAD: 0\r\n")
		}
	}
	ctx := context.Background()
	if _, err := c.Do(ctx, Command{Text: "AT+QHTTPURL=10,30", Data: []byte("http://a/b")}); err != nil {
		t.Fatal(err)
	}
	lines, got, err := c.DoBinary(ctx, Command{Text: "AT+QHTTPREAD=60", Binary: len(blob)})
	if err != nil || string(got) != blob || len(lines) != 0 {
		t.Fatalf("lines %q, data %q, %v", lines, got, err)
	}
	if l := <-urcs; l != "+QHTTPREAD: 0" {
		t.Fatalf("urc = %q", l)
	}
}

func TestCancelledBeforeSending(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	c.Start()
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Run(ctx, "AT"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(f.written) != 0 {
		t.Fatalf("written %q", f.written)
	}
}

// A command that waits for the one before it gives up when its time is
// over, and is not sent.
func TestCancelledWhileWaiting(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	c.Start()
	defer c.Close()
	long := make(chan error, 1)
	go func() {
		_, err := c.Do(context.Background(), Command{Text: "AT+LONG", Timeout: 5 * time.Second})
		long <- err
	}()
	for wrote := false; !wrote; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		wrote = len(f.written) == 1
		f.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.Run(ctx, "AT"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	f.say("\r\nOK\r\n")
	if err := <-long; err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.written) != 1 {
		t.Fatalf("written %q", f.written)
	}
}

// What a private command sets appears neither in the trace nor in errors,
// whether the modem echoes the command or not.
func TestPrivateCommand(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	var mu sync.Mutex
	var trace []string
	c.Trace = func(_ bool, line string) {
		mu.Lock()
		trace = append(trace, line)
		mu.Unlock()
	}
	c.Start()
	f.onWrite = func(s string) {
		switch s {
		case "AT+VTS=7\r":
			f.say("AT+VTS=7\r\r\nOK\r\n")
		case "AT+VTS=8\r":
			f.say("\r\nERROR\r\n")
		}
	}
	if _, err := c.Do(context.Background(), Command{Text: "AT+VTS=7", Private: true}); err != nil {
		t.Fatal(err)
	}
	_, err := c.Do(context.Background(), Command{Text: "AT+VTS=8", Private: true})
	if err == nil || strings.Contains(err.Error(), "8") {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(trace, "|")
	if strings.ContainsAny(all, "78") || !strings.Contains(all, "AT+VTS=…") {
		t.Fatalf("trace = %q", all)
	}
}
