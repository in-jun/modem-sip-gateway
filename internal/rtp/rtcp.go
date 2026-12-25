package rtp

import (
	"encoding/binary"
	"math"
	"time"
)

// RTCP packet types.
const (
	typeSR   = 200
	typeRR   = 201
	typeSDES = 202
	typeBYE  = 203
)

// SenderInfo is the sender part of a sender report.
type SenderInfo struct {
	Time      time.Time
	Timestamp uint32
	Packets   uint32
	Octets    uint32
}

// ReceptionReport is one report block.
type ReceptionReport struct {
	SSRC         uint32
	FractionLost uint8
	Lost         uint32
	HighestSeq   uint32
	Jitter       uint32
	LastSR       uint32
	Delay        uint32
}

func ntp(t time.Time) (sec, frac uint32) {
	const epoch = 2208988800 // seconds from 1900 to 1970
	ns := uint64(t.Nanosecond())
	return uint32(uint64(t.Unix()) + epoch), uint32(ns << 32 / 1e9)
}

// AppendReport appends a compound RTCP packet: a sender report when sender is
// not nil, else a receiver report, followed by an SDES packet with the CNAME.
func AppendReport(b []byte, ssrc uint32, sender *SenderInfo, report *ReceptionReport, cname string) []byte {
	start := len(b)
	rc := byte(0)
	if report != nil {
		rc = 1
	}
	pt := byte(typeRR)
	if sender != nil {
		pt = typeSR
	}
	b = append(b, 0x80|rc, pt, 0, 0)
	b = binary.BigEndian.AppendUint32(b, ssrc)
	if sender != nil {
		sec, frac := ntp(sender.Time)
		b = binary.BigEndian.AppendUint32(b, sec)
		b = binary.BigEndian.AppendUint32(b, frac)
		b = binary.BigEndian.AppendUint32(b, sender.Timestamp)
		b = binary.BigEndian.AppendUint32(b, sender.Packets)
		b = binary.BigEndian.AppendUint32(b, sender.Octets)
	}
	if report != nil {
		b = binary.BigEndian.AppendUint32(b, report.SSRC)
		b = binary.BigEndian.AppendUint32(b, uint32(report.FractionLost)<<24|report.Lost&0xffffff)
		b = binary.BigEndian.AppendUint32(b, report.HighestSeq)
		b = binary.BigEndian.AppendUint32(b, report.Jitter)
		b = binary.BigEndian.AppendUint32(b, report.LastSR)
		b = binary.BigEndian.AppendUint32(b, report.Delay)
	}
	setLength(b[start:])

	start = len(b)
	b = append(b, 0x81, typeSDES, 0, 0)
	b = binary.BigEndian.AppendUint32(b, ssrc)
	b = append(b, 1, byte(len(cname)))
	b = append(b, cname...)
	b = append(b, 0)
	for (len(b)-start)%4 != 0 {
		b = append(b, 0)
	}
	setLength(b[start:])
	return b
}

// AppendBye appends an RTCP BYE packet.
func AppendBye(b []byte, ssrc uint32) []byte {
	b = append(b, 0x81, typeBYE, 0, 1)
	return binary.BigEndian.AppendUint32(b, ssrc)
}

func setLength(p []byte) {
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)/4-1))
}

// SenderReportTime returns the middle 32 bits of the NTP timestamp of the
// first sender report in the compound packet b, as report blocks echo it.
func SenderReportTime(b []byte) (lsr uint32, ok bool) {
	for len(b) >= 8 {
		n := 4 * (int(binary.BigEndian.Uint16(b[2:])) + 1)
		if b[0]>>6 != 2 || n > len(b) {
			return 0, false
		}
		if b[1] == typeSR && n >= 28 {
			sec := binary.BigEndian.Uint32(b[8:])
			frac := binary.BigEndian.Uint32(b[12:])
			return sec<<16 | frac>>16, true
		}
		b = b[n:]
	}
	return 0, false
}

// IsRTCP reports whether a datagram received on a port shared by RTP and
// RTCP is RTCP (RFC 5761 section 4).
func IsRTCP(b []byte) bool {
	return len(b) >= 2 && b[1] >= 192 && b[1] <= 223
}

// Receiver keeps the reception statistics of one source (RFC 3550 appendix
// A.1, A.3 and A.8).
type Receiver struct {
	SSRC     uint32
	started  bool
	baseSeq  uint32
	maxSeq   uint16
	cycles   uint32
	received uint32
	jitter   float64
	transit  uint32

	expectedPrior uint32
	receivedPrior uint32

	lastSR     uint32
	lastSRTime time.Time
}

// maxMisorder is how far behind the newest a packet can be and still be of
// the same run of sequence numbers (RFC 3550 appendix A.1).
const maxMisorder = 100

// Update records one received packet. A packet that is not after all
// before it, a duplicate or a late one, counts as received and does not
// move the highest sequence number. clockRate is the RTP clock rate.
func (r *Receiver) Update(p *Packet, arrival time.Time, clockRate int) {
	d := p.Sequence - r.maxSeq
	switch {
	case !r.started || p.SSRC != r.SSRC || (d >= 0x8000 && d < 0x10000-maxMisorder):
		// A new source, or one that started its numbers again.
		*r = Receiver{SSRC: p.SSRC, started: true, baseSeq: uint32(p.Sequence), maxSeq: p.Sequence, lastSR: r.lastSR, lastSRTime: r.lastSRTime}
	case d != 0 && d < 0x8000:
		if p.Sequence < r.maxSeq {
			r.cycles += 1 << 16
		}
		r.maxSeq = p.Sequence
	}
	r.received++

	// In the width of the timestamp, which wraps.
	rate := int64(clockRate)
	transit := uint32(arrival.Unix()*rate+int64(arrival.Nanosecond())*rate/1e9) - p.Timestamp
	if r.received > 1 {
		d := math.Abs(float64(int32(transit - r.transit)))
		r.jitter += (d - r.jitter) / 16
	}
	r.transit = transit
}

// SenderReport records that a sender report arrived.
func (r *Receiver) SenderReport(lsr uint32, arrival time.Time) {
	r.lastSR, r.lastSRTime = lsr, arrival
}

// Report returns the report block for the interval since the last call, or
// nil when nothing has been received yet.
func (r *Receiver) Report(now time.Time) *ReceptionReport {
	if !r.started {
		return nil
	}
	highest := r.cycles | uint32(r.maxSeq)
	expected := highest - r.baseSeq + 1
	lost := int64(expected) - int64(r.received)
	if lost < 0 {
		lost = 0
	}
	expInt := expected - r.expectedPrior
	recInt := r.received - r.receivedPrior
	r.expectedPrior, r.receivedPrior = expected, r.received
	var fraction uint8
	if expInt > 0 && expInt > recInt {
		fraction = uint8((uint64(expInt-recInt) << 8) / uint64(expInt))
	}
	rep := &ReceptionReport{
		SSRC:         r.SSRC,
		FractionLost: fraction,
		Lost:         uint32(lost),
		HighestSeq:   highest,
		Jitter:       uint32(r.jitter),
		LastSR:       r.lastSR,
	}
	if !r.lastSRTime.IsZero() {
		rep.Delay = uint32(now.Sub(r.lastSRTime).Seconds() * 65536)
	}
	return rep
}
