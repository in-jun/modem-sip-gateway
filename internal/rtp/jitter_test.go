package rtp

import (
	"testing"
	"time"
)

// Packets that come exactly when they are due have no jitter, also where
// the timestamp wraps.
func TestJitterAtWrap(t *testing.T) {
	var r Receiver
	now := time.Unix(1700000000, 0)
	ts := ^uint32(0) - 800
	for n := range 20 {
		r.Update(&Packet{SSRC: 1, Sequence: uint16(n), Timestamp: ts}, now, 8000)
		ts, now = ts+160, now.Add(20*time.Millisecond)
	}
	if j := r.Report(now).Jitter; j > 1 {
		t.Errorf("jitter %d (%.0f s)", j, float64(j)/8000)
	}
}
