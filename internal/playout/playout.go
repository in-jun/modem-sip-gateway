// Package playout decides what is played when: it takes the audio of RTP
// packets as they arrive, early, late, out of order or not at all, and
// gives audio out at the pace of the device that plays it. Audio waits no
// longer than how late packets are seen to come makes necessary; what
// waits too long or not long enough is brought back by shortening or
// lengthening the audio by a pitch period at a time, and what has not come
// when it is due is concealed (ITU-T G.711 Appendix I).
package playout

import (
	"sync"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/plc"
)

const (
	// Tick is the number of samples given out at a time: 10 ms.
	Tick = plc.Frame
	// margin is added to the wait and the largest recent lateness for the
	// delay above which audio is shortened.
	margin = 20 * time.Millisecond
	// rest is the number of ticks after a change of length before the
	// next: the length changes by a tenth at most.
	rest = 5
	// restart is how far a packet has to be from the others to be taken
	// for the start of another stream, and held is how many packets wait
	// at most.
	restart = 5 * rate
	held    = 100
	// quiet is after how many concealed samples nothing is heard any more.
	quiet = 6 * Tick
	// hush is the mean power up to which there is nothing to hear: 60 dB
	// below full scale.
	hush = 1 << 30 / 1e6
)

// Stats counts what a Buffer did.
type Stats struct {
	Concealed  int // ticks of audio that had not come when it was due
	Shortened  int // pitch periods taken out
	Lengthened int // pitch periods put in
	Late       int // packets that came after their audio was due
	Wait       time.Duration
}

// Buffer holds the audio of one stream between its arrival and the device.
type Buffer struct {
	mu      sync.Mutex
	late    *lateness
	packets map[int64][]int16 // by the time of their first sample
	started bool
	seen    bool
	source  uint32
	newest  int64   // the latest time of a packet: the sender's clock, not wrapping
	next    int64   // the time of the next sample to take from the packets
	ready   []int16 // the samples before it that are yet to be given out
	// concealed is how many samples were given out in place of ones that
	// had not come, since the last that had.
	concealed int
	resting   int
	given     [Tick]int16 // the samples given out last, before concealment
	plc       plc.Concealer
	stats     Stats
}

// New returns an empty Buffer.
func New() *Buffer {
	return &Buffer{late: newLateness(), packets: map[int64][]int16{}}
}

// Stats returns what the buffer did so far.
func (b *Buffer) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stats.Wait = b.late.wait
	return b.stats
}

// Put takes the audio of a packet that arrived at a time, with the source
// and the timestamp that RTP gives it.
func (b *Buffer) Put(source, timestamp uint32, samples []int16, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	stamp := int64(timestamp)
	if b.seen {
		stamp = b.newest + int64(int32(timestamp-uint32(b.newest)))
		if d := stamp - b.newest; source != b.source || d > restart || d < -restart {
			// Another stream: nothing of the one before is of use.
			b.late, b.packets, b.plc = newLateness(), map[int64][]int16{}, plc.Concealer{}
			b.started, b.seen, b.ready, b.concealed, b.resting = false, false, nil, 0, 0
			clear(b.given[:])
			stamp = int64(timestamp)
		}
	}
	if !b.seen || stamp > b.newest {
		b.seen, b.source, b.newest = true, source, stamp
	}
	b.late.arrived(stamp, at)
	if b.started && stamp < b.next {
		b.stats.Late++
		return
	}
	if len(b.packets) == held {
		oldest := stamp
		for s := range b.packets {
			oldest = min(oldest, s)
		}
		delete(b.packets, oldest)
	}
	b.packets[stamp] = append([]int16(nil), samples...)
}

// Get fills out, of a whole number of ticks, with what is to be played
// from a time on.
func (b *Buffer) Get(out []int16, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ; len(out) >= Tick; out, at = out[Tick:], at.Add(span(Tick)) {
		b.tick(out[:Tick], at)
	}
}

func (b *Buffer) tick(out []int16, at time.Time) {
	if !b.started {
		if len(b.packets) == 0 {
			clear(out)
			return
		}
		b.started, b.next = true, b.first()
		b.skip(at)
	}
	b.take()
	if len(b.ready) < Tick {
		// The packet that is due has not come. If one after it has, and
		// as much as lies between has been concealed, the one that is due
		// is lost and the audio goes on after it. So it does after a second
		// if there is far to go or no more packets can wait: the sender's
		// clock went ahead, and packets that wait until it is caught up with
		// are dropped for later ones. And in a pause nothing is gained by
		// letting the audio after it wait longer than any other.
		if after, ok := b.following(); ok && (after-b.next <= int64(b.concealed) ||
			b.concealed >= quiet && b.late.soonest().behind(after-plc.Delay, at) >= b.late.wait ||
			b.concealed >= rate && (len(b.packets) == held || after-b.next-int64(b.concealed) > rate/2)) {
			b.next, b.ready = after, b.ready[:0]
			b.take()
		}
	}
	if len(b.ready) < Tick {
		b.plc.Lost(out)
		b.concealed += Tick
		b.stats.Concealed++
		return
	}
	if b.resting > 0 {
		b.resting--
	} else if b.concealed == 0 {
		b.adjust(at)
	}
	copy(out, b.ready[:Tick])
	b.ready = b.ready[Tick:]
	copy(b.given[:], out)
	b.plc.Good(out)
	b.concealed = 0
}

// skip leaves out the silence at the start of audio that has waited for
// longer than it has to: the time before somebody speaks is the time to
// make up a delay (RFC 3551 section 4.1).
func (b *Buffer) skip(at time.Time) {
	soonest := b.late.soonest()
	for {
		p, ok := b.packets[b.next]
		after := b.next + int64(len(p))
		if !ok || !silent(p) || soonest.behind(after-plc.Delay, at) < b.late.wait {
			return
		}
		delete(b.packets, b.next)
		b.next = after
	}
}

func silent(samples []int16) bool {
	sum := 0.0
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return sum <= hush*float64(len(samples))
}

// first returns the earliest time of a packet.
func (b *Buffer) first() int64 {
	first, any := int64(0), false
	for s := range b.packets {
		if !any || s < first {
			first, any = s, true
		}
	}
	return first
}

// following returns the earliest time of a packet after the one that is
// due.
func (b *Buffer) following() (after int64, ok bool) {
	for s := range b.packets {
		if s > b.next && (!ok || s < after) {
			after, ok = s, true
		}
	}
	return after, ok
}

// take moves the packets that are due to the samples to be given out,
// until there are enough of those to change their length.
func (b *Buffer) take() {
	for len(b.ready) < stretchLen {
		p, ok := b.packets[b.next]
		if !ok {
			return
		}
		delete(b.packets, b.next)
		b.ready = append(b.ready, p...)
		b.next += int64(len(p))
	}
}

// adjust shortens the audio if what is given out now is later than it
// needs to be, and lengthens it if it is sooner than is safe.
func (b *Buffer) adjust(at time.Time) {
	soonest := b.late.soonest()
	behind := soonest.behind(b.next-int64(len(b.ready)+plc.Delay), at)
	low := b.late.wait
	high := low + b.late.largest(soonest) + margin
	switch {
	case behind >= high && len(b.ready) >= stretchLen:
		if changed := shorten(b.ready[:stretchLen]); len(changed) < stretchLen {
			b.ready = append(changed, b.ready[stretchLen:]...)
			b.resting = rest
			b.stats.Shortened++
		}
	case behind < low && len(b.ready) >= stretchLen-Tick:
		// Too little waits for there to be 30 ms of it: the tick given
		// out last stands before what is there. A period is put in after
		// the middle, which leaves that tick as it was.
		in := append(b.given[:Tick:Tick], b.ready[:stretchLen-Tick]...)
		if changed := lengthen(in); len(changed) > stretchLen {
			b.ready = append(changed[Tick:], b.ready[stretchLen-Tick:]...)
			b.resting = rest
			b.stats.Lengthened++
		}
	}
}
