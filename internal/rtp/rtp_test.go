package rtp

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"
)

func TestPacketRoundTrip(t *testing.T) {
	p := Packet{Marker: true, PayloadType: 101, Sequence: 0xfffe, Timestamp: 0x01020304, SSRC: 0xdeadbeef, Payload: []byte{1, 2, 3}}
	b := p.Append(nil)
	want, _ := hex.DecodeString("80e5fffe01020304deadbeef010203")
	if !bytes.Equal(b, want) {
		t.Fatalf("wire = %x, want %x", b, want)
	}
	q, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if q.Marker != p.Marker || q.PayloadType != p.PayloadType || q.Sequence != p.Sequence ||
		q.Timestamp != p.Timestamp || q.SSRC != p.SSRC || !bytes.Equal(q.Payload, p.Payload) {
		t.Fatalf("got %+v", q)
	}
}

func TestParseSkipsCSRCExtensionPadding(t *testing.T) {
	// V=2 P=1 X=1 CC=1, one CSRC, one extension word, payload "ab", 2 padding bytes.
	b, _ := hex.DecodeString("b1000001000000020000000311111111" + "abcd0001" + "22222222" + "6162" + "0002")
	p, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(p.Payload) != "ab" {
		t.Fatalf("payload = %q", p.Payload)
	}
	if _, err := Parse(b[:11]); err == nil {
		t.Fatal("short packet accepted")
	}
}

func TestEvent(t *testing.T) {
	code, ok := EventCode('#')
	if !ok || code != 11 {
		t.Fatalf("EventCode('#') = %d, %v", code, ok)
	}
	if _, ok := EventCode('x'); ok {
		t.Fatal("EventCode('x') accepted")
	}
	e := Event{Code: 5, End: true, Volume: 10, Duration: 800}
	b := e.Append(nil)
	if hex.EncodeToString(b) != "058a0320" {
		t.Fatalf("wire = %x", b)
	}
	got, err := ParseEvent(b)
	if err != nil || got != e || got.Digit() != '5' {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestReportLayout(t *testing.T) {
	b := AppendReport(nil, 1, &SenderInfo{Time: time.Unix(0, 0), Timestamp: 160, Packets: 1, Octets: 160},
		&ReceptionReport{SSRC: 2, FractionLost: 64, Lost: 3, HighestSeq: 9}, "a@b")
	if len(b)%4 != 0 {
		t.Fatalf("length %d is not a multiple of 4", len(b))
	}
	// SR with one report block is 52 bytes: length field 12.
	if b[0] != 0x81 || b[1] != 200 || b[3] != 12 {
		t.Fatalf("SR header = %x", b[:4])
	}
	if hex.EncodeToString(b[8:12]) != "83aa7e80" {
		t.Fatalf("NTP seconds = %x", b[8:12])
	}
	sdes := b[52:]
	if sdes[1] != 202 || int(sdes[3]+1)*4 != len(sdes) || sdes[8] != 1 || sdes[9] != 3 {
		t.Fatalf("SDES = %x", sdes)
	}
	lsr, ok := SenderReportTime(b)
	if !ok || lsr != 0x7e800000 {
		t.Fatalf("LSR = %#x, %v", lsr, ok)
	}
	if !IsRTCP(b) || IsRTCP([]byte{0x80, 0}) || IsRTCP([]byte{0x80, 0x80 | 101}) {
		t.Fatal("IsRTCP is wrong")
	}
}

func TestReceiverCountsLossAcrossWrap(t *testing.T) {
	var r Receiver
	now := time.Unix(100, 0)
	for _, seq := range []uint16{65534, 65535, 1, 2} { // 0 is lost
		r.Update(&Packet{Sequence: seq, SSRC: 7, Timestamp: uint32(seq) * 160}, now, 8000)
	}
	rep := r.Report(now)
	if rep.Lost != 1 || rep.HighestSeq != 1<<16|2 || rep.FractionLost != 51 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestReceiverOrder(t *testing.T) {
	var r Receiver
	at := time.Unix(0, 0)
	for _, c := range []struct {
		seq     uint16
		highest uint32 // the highest sequence number after it, with the wraps before it
	}{
		{65534, 65534}, {65535, 65535}, {65535, 65535}, // a duplicate
		{1, 1<<16 + 1}, // over the wrap, one lost
		{0, 1<<16 + 1}, // the lost one, late
		{2, 1<<16 + 2},
		{65500, 1<<16 + 2},     // late by less than the misorder limit
		{30000, 1<<16 + 30000}, // a jump ahead
		{30001, 1<<16 + 30001},
		{100, 100}, // behind by more than the misorder limit: the source started again
	} {
		r.Update(&Packet{SSRC: 1, Sequence: c.seq}, at, 8000)
		if got := r.cycles + uint32(r.maxSeq); got != c.highest {
			t.Fatalf("sequence %d: highest = %d", c.seq, got)
		}
	}
	if r.Update(&Packet{SSRC: 2, Sequence: 5}, at, 8000); r.SSRC != 2 || r.maxSeq != 5 || r.received != 1 {
		t.Fatalf("another source: %+v", r)
	}
}
