// Package at talks to a modem over its AT command port: one command at a
// time, with unsolicited result codes delivered apart from responses.
package at

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// DefaultTimeout bounds a command that has no timeout of its own.
const DefaultTimeout = 5 * time.Second

var (
	// ErrTimeout means the modem did not finish a response in time. The
	// port is closed when that happens.
	ErrTimeout = errors.New("at: command timed out")
	// ErrClosed means the port failed or was closed.
	ErrClosed = errors.New("at: port closed")
)

// Error is a final result code that refuses a command.
type Error struct {
	Command string
	Result  string // "ERROR", "+CME ERROR: 10", "NO CARRIER", ...
}

func (e *Error) Error() string { return fmt.Sprintf("at: %s: %s", e.Command, e.Result) }

// Command is one request.
type Command struct {
	Text string
	// Prefix is what the information lines of the response start with, such
	// as "+CLCC:". A line with a different known unsolicited prefix that
	// arrives meanwhile is not taken as part of the response.
	Prefix string
	// Data, if set, is sent after the modem asks for it with the prompt
	// "> " or the line "CONNECT".
	Data []byte
	// Binary is how many octets of data follow the line "CONNECT" in the
	// response.
	Binary  int
	Timeout time.Duration
	// Private keeps what the command sets, the text after "=", out of the
	// trace and out of errors.
	Private bool
}

type pending struct {
	cmd    Command
	lines  []string
	blob   []byte
	done   chan error
	prompt bool // the request for data was answered
}

// Conn is a connection to an AT command port.
type Conn struct {
	rw      io.ReadWriteCloser
	onURC   func(line string)
	isURC   func(line string) bool
	turn    chan struct{} // held by the command in flight: one at a time
	mu      sync.Mutex
	current *pending
	closed  chan struct{}
	once    sync.Once

	// Trace, if set before the first command, is called with every line
	// sent and received.
	Trace func(sent bool, line string)
}

// New returns a connection over rw; Start makes it read. Lines for which isURC is true are passed to
// onURC unless they match the prefix the command in flight expects; so is
// every line that arrives while no command is in flight.
func New(rw io.ReadWriteCloser, isURC func(string) bool, onURC func(string)) *Conn {
	return &Conn{rw: rw, onURC: onURC, isURC: isURC, turn: make(chan struct{}, 1), closed: make(chan struct{})}
}

// Start begins reading from the port.
func (c *Conn) Start() { go c.read() }

// Close closes the port.
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		err = c.rw.Close()
	})
	return err
}

// Closed is closed when the port has failed or was closed.
func (c *Conn) Closed() <-chan struct{} { return c.closed }

func (c *Conn) read() {
	defer c.Close()
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	raw := 0 // octets of binary data still to come
	for {
		n, err := c.rw.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for len(buf) > 0 {
			if raw > 0 {
				k := min(raw, len(buf))
				c.binary(buf[:k])
				buf, raw = buf[k:], raw-k
				continue
			}
			// The data prompt has no line end, and a line may follow it.
			if s := bytes.TrimLeft(buf, "\r\n"); bytes.HasPrefix(s, []byte("> ")) && c.sendData() {
				buf = s[2:]
				continue
			}
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			line := strings.TrimRight(string(buf[:i]), "\r")
			buf = buf[i+1:]
			if line == "CONNECT" {
				raw = c.connected()
			} else if line != "" {
				c.line(line)
			}
		}
		if s := strings.TrimLeft(string(buf), "\r\n"); s == ">" { // the space may be left out
			if c.sendData() {
				buf = buf[:0]
			}
		}
		if len(buf) > 64<<10 {
			buf = buf[:0]
		}
		if err != nil {
			return
		}
	}
}

// connected handles the line "CONNECT": the command's data is sent, and
// the number of octets of binary data to read is returned.
func (c *Conn) connected() int {
	if c.Trace != nil {
		c.Trace(false, "CONNECT")
	}
	c.sendData()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil {
		return 0
	}
	return c.current.cmd.Binary
}

func (c *Conn) binary(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil {
		c.current.blob = append(c.current.blob, b...)
	}
}

func (c *Conn) sendData() bool {
	c.mu.Lock()
	p := c.current
	if p == nil || p.cmd.Data == nil || p.prompt {
		c.mu.Unlock()
		return false
	}
	p.prompt = true
	c.mu.Unlock()
	c.rw.Write(p.cmd.Data)
	return true
}

// final reports whether line ends the response to command. The call
// result codes end only the commands that set a call up; at any other time
// they are unsolicited.
func final(command, line string) (ok, isFinal bool) {
	switch {
	case line == "OK":
		return true, true
	case line == "ERROR", strings.HasPrefix(line, "+CME ERROR:"), strings.HasPrefix(line, "+CMS ERROR:"):
		return false, true
	case line == "NO CARRIER", line == "NO DIALTONE", line == "BUSY", line == "NO ANSWER":
		return false, strings.HasPrefix(command, "ATD") || strings.HasPrefix(command, "ATA")
	}
	return false, false
}

// ends reports whether line ends the response to command.
func ends(command, line string) bool {
	_, isFinal := final(command, line)
	return isFinal
}

// shown returns the command as the trace and errors show it.
func (cmd Command) shown() string {
	if name, _, set := strings.Cut(cmd.Text, "="); set && cmd.Private {
		return name + "=…"
	}
	return cmd.Text
}

func (c *Conn) line(line string) {
	c.mu.Lock()
	p := c.current
	if c.Trace != nil {
		if p != nil && line == p.cmd.Text { // the echo
			c.Trace(false, p.cmd.shown())
		} else if p != nil && p.cmd.Private && !ends(p.cmd.Text, line) && !c.isURC(line) {
			c.Trace(false, "…")
		} else {
			c.Trace(false, line)
		}
	}
	if p == nil {
		c.mu.Unlock()
		c.onURC(line)
		return
	}
	ok, isFinal := final(p.cmd.Text, line)
	expected := isFinal || (p.cmd.Prefix != "" && strings.HasPrefix(line, p.cmd.Prefix))
	if !expected && c.isURC(line) {
		c.mu.Unlock()
		c.onURC(line)
		return
	}
	if !isFinal {
		if line != p.cmd.Text { // not the echo
			p.lines = append(p.lines, line)
		}
		c.mu.Unlock()
		return
	}
	c.current = nil
	c.mu.Unlock()
	if ok {
		p.done <- nil
	} else {
		p.done <- &Error{p.cmd.shown(), line}
	}
}

// Do sends a command and returns the information lines of its response.
func (c *Conn) Do(ctx context.Context, cmd Command) ([]string, error) {
	lines, _, err := c.DoBinary(ctx, cmd)
	return lines, err
}

// DoBinary is Do for a command whose response carries binary data. ctx is
// looked at until the command is sent, which is once the one before it is
// over: a command that was sent is waited for, so that its response is not
// taken for the next one's.
func (c *Conn) DoBinary(ctx context.Context, cmd Command) ([]string, []byte, error) {
	select {
	case <-c.closed:
		return nil, nil, ErrClosed
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case c.turn <- struct{}{}:
	}
	defer func() { <-c.turn }()
	select {
	case <-c.closed:
		return nil, nil, ErrClosed
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	default:
	}
	timeout := cmd.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	p := &pending{cmd: cmd, done: make(chan error, 1)}
	c.mu.Lock()
	c.current = p
	c.mu.Unlock()
	if c.Trace != nil {
		c.Trace(true, cmd.shown())
	}
	if _, err := c.rw.Write([]byte(cmd.Text + "\r")); err != nil {
		c.Close()
		return nil, nil, ErrClosed
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-p.done:
		return p.lines, p.blob, err
	case <-timer.C:
		// What the modem is doing is unknown now; the port is given up.
		c.Close()
		return nil, nil, ErrTimeout
	case <-c.closed:
		return nil, nil, ErrClosed
	}
}

// Run sends a command that has no information lines to return.
func (c *Conn) Run(ctx context.Context, text string) error {
	_, err := c.Do(ctx, Command{Text: text})
	return err
}

// Query sends a command and returns its information lines with the prefix
// removed.
func (c *Conn) Query(ctx context.Context, text, prefix string) ([]string, error) {
	lines, err := c.Do(ctx, Command{Text: text, Prefix: prefix})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			out = append(out, strings.TrimSpace(rest))
		}
	}
	return out, nil
}

// Fields splits the comma-separated parameters of an information line.
// Quoted strings are unquoted and may contain commas.
func Fields(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}
