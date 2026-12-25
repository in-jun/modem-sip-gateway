package at

import (
	"context"
	"testing"
	"time"
)

// An unsolicited line that reaches the reader together with the prompt must
// not hide the prompt.
func TestPromptWithLineBehindIt(t *testing.T) {
	f := newFake()
	c := New(f, isURC, func(string) {})
	c.Start()
	defer c.Close()
	f.onWrite = func(s string) {
		switch s {
		case "AT+CMGS=12\r":
			f.say("\r\n> \r\nRING\r\n")
		case "0011\x1a":
			f.say("\r\n+CMGS: 7\r\n\r\nOK\r\n")
		}
	}
	if _, err := c.Do(context.Background(), Command{Text: "AT+CMGS=12", Prefix: "+CMGS:", Data: []byte("0011\x1a"), Timeout: time.Second}); err != nil {
		t.Fatalf("the data was not sent: %v", err)
	}
}
