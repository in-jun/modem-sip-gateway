package modem

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// What a message says stays out of the trace, as digits that are keyed in
// do.
func TestTraceHoldsNoMessage(t *testing.T) {
	const pdu = "0004038101F100006221522100006305E8329BFD06"
	s := newScript(map[string]string{"AT+CGSN": "490154203237518\r\n\r\nOK", "AT+CPIN?": "+CPIN: READY\r\n\r\nOK", "AT+CMGL=4": "+CMGL: 1,0,,20\r\n" + pdu + "\r\nOK"})
	var mu sync.Mutex
	var trace strings.Builder
	m, err := Open(context.Background(), s, Quectel, true, func(_ bool, line string) {
		mu.Lock()
		defer mu.Unlock()
		trace.WriteString(line + "\n")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if msgs, err := m.Messages(context.Background()); err != nil || len(msgs) != 1 {
		t.Fatalf("%v, %v", msgs, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(trace.String(), pdu) {
		t.Fatal("the message is in the trace")
	}
}
