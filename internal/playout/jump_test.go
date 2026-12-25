package playout

import (
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/plc"
)

// pkt is one packet of a scenario: its arrival, its time on the sender's
// clock and its place in the signal, in samples.
type pkt struct {
	at    time.Duration
	stamp uint32
	from  int
	n     int
}

type tickState struct {
	silent, concealed bool
	wait              time.Duration
}

// play runs the packets through a Buffer with a device that takes 10 ms at a
// time, and returns for each tick whether real audio was heard and how much
// audio waited.
func play(pkts []pkt, signal []int16, start, end time.Duration) (*Buffer, []tickState) {
	b := New()
	t0 := time.Unix(1000, 0)
	var out []tickState
	i := 0
	for now := start; now < end; now += 10 * time.Millisecond {
		for i < len(pkts) && pkts[i].at <= now {
			p := pkts[i]
			at := max(p.at, start)
			b.Put(1, p.stamp, signal[p.from:p.from+p.n], t0.Add(at))
			i++
		}
		before := b.stats.Concealed
		f := make([]int16, Tick)
		b.Get(f, t0.Add(now))
		waiting := time.Duration(0)
		if b.started {
			waiting = span(b.newest + 160 - b.next + int64(len(b.ready)+plc.Delay))
		}
		out = append(out, tickState{level(f) == 0, b.stats.Concealed > before || !b.started, waiting})
	}
	return b, out
}

// steady returns packets of 20 ms sent in real time, changed by f.
func steady(n int, f func(n int, p *pkt)) []pkt {
	out := make([]pkt, n)
	for i := range out {
		out[i] = pkt{time.Duration(i) * 20 * time.Millisecond, uint32(i * 160), i * 160, 160}
		f(i, &out[i])
	}
	return out
}

// A sender whose timestamps go ahead by three seconds at once, or that sends
// three seconds of audio ahead, is heard again at the latest once that time
// has passed.
func TestTimestampJump(t *testing.T) {
	sig := voice(120, 40*rate)
	for _, c := range []struct {
		name string
		pkts []pkt
	}{
		{"timestamps 3 s ahead", steady(1400, func(n int, p *pkt) {
			if n >= 250 {
				p.stamp += 3 * rate
			}
		})},
		{"audio sent 3 s ahead", steady(1400, func(n int, p *pkt) {
			if n >= 250 {
				p.at = max(5*time.Second, p.at-3*time.Second)
			}
		})},
		{"timestamps 1.2 s ahead, in packets of 10 ms", steady(2800, func(n int, p *pkt) {
			*p = pkt{time.Duration(n) * 10 * time.Millisecond, uint32(n * 80), n * 80, 80}
			if n >= 500 {
				p.stamp += rate * 6 / 5
			}
		})},
	} {
		_, s := play(c.pkts, sig, 0, 25*time.Second)
		silent := 0
		for _, v := range s[1000:] {
			if v.silent {
				silent++
			}
		}
		if silent > 0 {
			t.Errorf("%s: %d of %d ticks are silent from 5 s after on, though packets go on coming", c.name, silent, len(s)-1000)
		}
	}
}

// Two seconds of a delay go in digital silence at the least as fast as in
// a voice.
func TestDelayInSilence(t *testing.T) {
	left := func(sig []int16) time.Duration {
		_, s := play(steady(1400, func(int, *pkt) {}), sig, ms(1500), 14*time.Second)
		return s[len(s)-1].wait
	}
	if v, q := left(voice(120, 40*rate)), left(make([]int16, 40*rate)); q > v+ms(50) {
		t.Errorf("12.5 s after a delay of 1.5 s, %v of it are left in a voice and %v in silence", v, q)
	}
}

// What a burst left waiting is given up in a pause, in which nothing is sent,
// and does not make the audio after the pause late.
func TestPauseEndsDelay(t *testing.T) {
	sig := voice(120, 10*rate)
	pkts := steady(400, func(int, *pkt) {})
	pkts = append(pkts[:150:150], pkts[300:]...) // nothing from 3 s to 6 s
	_, s := play(pkts, sig, 500*time.Millisecond, 8*time.Second)
	for i, v := range s {
		if at := 500*time.Millisecond + time.Duration(i)*10*time.Millisecond; at >= 6*time.Second && !v.concealed {
			if at > 6050*time.Millisecond {
				t.Errorf("the audio sent at 6 s is played at %v", at)
			}
			return
		}
	}
	t.Error("nothing is played after the pause")
}

// Audio that waited for the device to open is played from where somebody
// speaks: the silence before it goes at once, and nothing of the speech.
func TestSilenceBeforeTheStart(t *testing.T) {
	for _, silence := range []int{0, 6, 50} { // packets
		sig := append(make([]int16, silence*160), voice(120, 2*rate)...)
		b, t0 := New(), time.Unix(1000, 0)
		const opened = 13 // packets come before the device is open
		var out []int16
		for i := range 100 {
			at := t0.Add(time.Duration(i) * 20 * time.Millisecond)
			b.Put(1, uint32(i*160), sig[i*160:(i+1)*160], at)
			if i >= opened {
				f := make([]int16, 2*Tick)
				b.Get(f, at.Add(time.Millisecond))
				out = append(out, f...)
			}
		}
		if n := b.Stats().Shortened; n > 0 && silence > opened {
			t.Errorf("with %d packets of silence first, audio is shortened %d times", silence, n)
		}
		start := 0
		for start < len(out) && out[start] == 0 {
			start++
		}
		first := silence * 160
		if n := 40; !same(out[start:start+n], sig[first:first+n]) {
			t.Errorf("with %d packets of silence first, the voice does not start as it was sent", silence)
		}
	}
}
