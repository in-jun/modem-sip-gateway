package pdu

import (
	"strings"
	"testing"
	"time"
)

// A zone counts quarters of an hour, west of Greenwich with its sign bit
// set (TS 23.040 section 9.2.3.11).
func TestZones(t *testing.T) {
	for zone, want := range map[string]int{"63": 9 * 3600, "0A": -5 * 3600, "83": 9*3600 + 1800, "4B": -(8*3600 + 1800), "00": 0} {
		d, err := ParseDeliver("0004038101F10000622152210000" + zone + "0178")
		if err != nil {
			t.Fatal(err)
		}
		if _, got := d.Time.Zone(); got != want || !d.Time.Equal(time.Date(2026, 12, 25, 12, 0, 0, 0, time.FixedZone("", want))) {
			t.Errorf("zone %s: %v, want %d s", zone, d.Time, want)
		}
	}
}

// What a sender can put into one message: the extension table counts two,
// and a part never ends within a character.
func TestSegmentLimits(t *testing.T) {
	for _, c := range []struct {
		text string
		want int
	}{
		{strings.Repeat("a", 160), 1}, {strings.Repeat("a", 161), 2}, {strings.Repeat("a", 306), 2}, {strings.Repeat("a", 307), 3},
		{strings.Repeat("€", 80), 1}, {strings.Repeat("€", 81), 2}, {strings.Repeat("€", 153), 3},
		{strings.Repeat("가", 70), 1}, {strings.Repeat("가", 71), 2}, {strings.Repeat("가", 134), 2}, {strings.Repeat("가", 135), 3},
		{strings.Repeat("😀", 35), 1}, {strings.Repeat("😀", 36), 2}, {strings.Repeat("😀", 67), 3},
	} {
		subs, err := EncodeSubmit("0101", c.text, 1, false)
		if err != nil || len(subs) != c.want {
			t.Errorf("%d octets: %d parts, want %d (%v)", len(c.text), len(subs), c.want, err)
		}
		var joined string
		for _, s := range subs {
			joined += deliverFromSubmit(t, s).Text
		}
		if joined != c.text {
			t.Errorf("%d octets do not come back as they were", len(c.text))
		}
	}
}
