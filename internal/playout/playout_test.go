package playout

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/plc"
)

const (
	packet = 160 // samples in a packet: 20 ms
	// first is the timestamp of the first packet: the timestamps wrap
	// soon after.
	first = 1<<32 - 8000
)

// line is a call as the buffer sees it: packets of a voice sent every
// 20 ms that arrive when the network lets them, and a device that takes a
// tick of audio every 10 ms.
type line struct {
	b       *Buffer
	start   time.Time
	out     []int16
	delays  []time.Duration // how late what was heard was, at every tick
	ticks   int
	signal  []int16
	arrives func(n int) (after time.Duration, lost bool) // of packet n, after it was sent
	fast    float64                                      // how much faster than the device the sender's clock runs
}

func newLine(seconds int, arrives func(n int) (time.Duration, bool)) *line {
	return &line{b: New(), start: time.Unix(1000, 0), signal: voice(120, seconds*rate), arrives: arrives}
}

// run plays the call.
func (l *line) run() Stats {
	type due struct {
		at time.Duration
		n  int
	}
	var coming []due
	sent := func(n int) time.Duration {
		return time.Duration(float64(n) * 20 * float64(time.Millisecond) / (1 + l.fast))
	}
	for n := 0; (n+1)*packet <= len(l.signal); n++ {
		if after, lost := l.arrives(n); !lost {
			coming = append(coming, due{sent(n) + after, n})
		}
	}
	end := sent(len(l.signal) / packet)
	// The device asks for a period of 20 ms at a time.
	for now := time.Duration(0); now < end; now += 20 * time.Millisecond {
		for _, d := range coming {
			if d.at > now-20*time.Millisecond && d.at <= now {
				l.b.Put(1, uint32(d.n*packet)+first, l.signal[d.n*packet:(d.n+1)*packet], l.start.Add(d.at))
			}
		}
		frame := make([]int16, 2*Tick)
		l.b.Get(frame, l.start.Add(now))
		l.out = append(l.out, frame...)
		l.ticks += 2
		for range 2 {
			if !l.b.started {
				break
			}
			heard := l.b.next - int64(len(l.b.ready)+plc.Delay)
			l.delays = append(l.delays, now+ms(20)-time.Duration(float64(span(heard-first))/(1+l.fast)))
		}
	}
	return l.b.Stats()
}

// last returns the mean and the largest of the delays of the last seconds.
func (l *line) last(seconds int) (mean, most time.Duration) {
	d := l.delays[len(l.delays)-seconds*100:]
	for _, v := range d {
		mean += v
		most = max(most, v)
	}
	return mean / time.Duration(len(d)), most
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// A network that brings every packet as late as the one before: nothing is
// concealed, and the audio waits as little as it can.
func TestSteady(t *testing.T) {
	l := newLine(30, func(int) (time.Duration, bool) { return ms(50), false })
	s := l.run()
	mean, _ := l.last(5)
	if s.Concealed > 2 || s.Late != 0 || s.Wait != ms(20) {
		t.Errorf("%+v", s)
	}
	// The packets take 50 ms to come and wait 20 ms.
	if mean < ms(70) || mean > ms(100) {
		t.Errorf("the audio is heard %v after it could be", mean)
	}
}

// On such a network, what is played is what was sent, sample for sample.
func TestFaithful(t *testing.T) {
	l := newLine(10, func(int) (time.Duration, bool) { return ms(50), false })
	l.run()
	from := 5 * rate
	for shift := 0; shift < rate; shift++ {
		if l.out[from+shift] == l.signal[from] && same(l.out[from+shift:from+shift+3*rate], l.signal[from:from+3*rate]) {
			return
		}
	}
	t.Error("the audio that is played is not the audio that was sent")
}

func same(a, b []int16) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Packets that stop five times for 130 ms and then come together: the
// delay that leaves is gone within seconds.
func TestBursts(t *testing.T) {
	l := newLine(30, func(n int) (time.Duration, bool) {
		if n >= 250 && n < 280 {
			return ms(50) + time.Duration(5-(n-250)%6)*ms(20) + ms(30), false
		}
		return ms(50), false
	})
	s := l.run()
	during := time.Duration(0)
	for _, d := range l.delays[500:600] {
		during = max(during, d)
	}
	mean, most := l.last(10)
	if during < ms(150) {
		t.Errorf("the bursts delayed the audio by %v only: the test does not test", during)
	}
	if mean > ms(110) || most > ms(130) || s.Shortened == 0 {
		t.Errorf("ten seconds later the audio is heard %v after it could be, %v at most: %+v", mean, most, s)
	}
}

// A network whose packets come up to 60 ms late at random: the audio waits
// about that long, and little of it has to be concealed.
func TestJitter(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	l := newLine(60, func(int) (time.Duration, bool) { return ms(50) + time.Duration(r.IntN(60))*time.Millisecond, false })
	s := l.run()
	if s.Wait < ms(40) || s.Wait > ms(80) {
		t.Errorf("the wait is %v", s.Wait)
	}
	if s.Concealed > l.ticks/100 {
		t.Errorf("%d of %d ticks were concealed: %+v", s.Concealed, l.ticks, s)
	}
	// Once the jitter is over, the wait comes down again.
	calm := newLine(120, func(n int) (time.Duration, bool) {
		if n < 1500 {
			return ms(50) + time.Duration(r.IntN(60))*time.Millisecond, false
		}
		return ms(50), false
	})
	if s := calm.run(); s.Wait != ms(20) {
		t.Errorf("the wait stayed at %v", s.Wait)
	}
}

// Lost packets are concealed for as long as they would have lasted, and
// the audio after them is where it would have been.
func TestLoss(t *testing.T) {
	for _, percent := range []int{1, 5, 10} {
		r := rand.New(rand.NewPCG(5, uint64(percent)))
		lost := 0
		l := newLine(60, func(n int) (time.Duration, bool) {
			if n > 100 && r.IntN(100) < percent {
				lost++
				return 0, true
			}
			return ms(50), false
		})
		s := l.run()
		if s.Concealed < 2*lost || s.Concealed > 2*lost+lost/2+4 {
			t.Errorf("%d%%: %d packets lost, %d ticks concealed", percent, lost, s.Concealed)
		}
		if mean, _ := l.last(5); mean > ms(120) {
			t.Errorf("%d%%: the audio is heard %v after it could be", percent, mean)
		}
		// The level stays the voice's: concealment is not silence.
		if got, want := level(l.out[20*rate:]), level(l.signal); got < want*0.93 {
			t.Errorf("%d%%: the level is %.0f, the voice's is %.0f", percent, got, want)
		}
	}
}

func level(a []int16) float64 {
	sum := 0.0
	for _, v := range a {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(a)))
}

// A sender whose clock runs fast or slow by one part in a hundred: the
// delay stays where it is, by taking periods out or putting them in.
func TestClocks(t *testing.T) {
	for _, fast := range []float64{0.01, -0.01} {
		l := newLine(120, func(int) (time.Duration, bool) { return ms(50), false })
		l.fast = fast
		s := l.run()
		_, most := l.last(60)
		if most > ms(160) || s.Concealed > l.ticks/200 {
			t.Errorf("clock %+.2f: heard up to %v late, %+v", fast, most, s)
		}
		if fast > 0 && s.Shortened < 50 || fast < 0 && s.Lengthened < 50 {
			t.Errorf("clock %+.2f: %+v", fast, s)
		}
	}
}

// Packets out of order are played in order if they come in time, and a
// packet that comes after its time is left out.
func TestOrder(t *testing.T) {
	l := newLine(20, func(n int) (time.Duration, bool) {
		switch {
		case n > 200 && n%10 == 3:
			return ms(50 + 30), false // after the next one
		case n == 700:
			return ms(50 + 400), false
		}
		return ms(50), false
	})
	s := l.run()
	if s.Late != 1 {
		t.Errorf("%+v", s)
	}
	if s.Concealed > 12 {
		t.Errorf("%d ticks concealed", s.Concealed)
	}
}

// Another stream on the same port starts the buffer over.
func TestRestart(t *testing.T) {
	b := New()
	now := time.Unix(0, 0)
	frame := make([]int16, Tick)
	for n := range 50 {
		b.Put(1, uint32(n*packet), voice(100, packet), now)
		b.Get(frame, now)
		b.Get(frame, now)
		now = now.Add(ms(20))
	}
	for n := range 50 {
		b.Put(1, 3000000000+uint32(n*packet), voice(100, packet), now)
		b.Get(frame, now)
		b.Get(frame, now)
		now = now.Add(ms(20))
	}
	if s := b.Stats(); s.Late != 0 || s.Concealed > 12 {
		t.Errorf("%+v", s)
	}
	if level(frame) == 0 {
		t.Error("the new stream is not played")
	}
}

func FuzzBuffer(f *testing.F) {
	f.Add([]byte{1, 0, 0, 2, 0, 1, 9, 200, 3})
	f.Fuzz(func(t *testing.T, data []byte) {
		b := New()
		now := time.Unix(0, 0)
		frame := make([]int16, Tick)
		for i := 0; i+3 <= len(data); i += 3 {
			switch data[i] % 3 {
			case 0:
				b.Put(uint32(data[i+2])>>7, uint32(data[i+1])*packet+uint32(data[i+2])<<24, make([]int16, int(data[i+2])%200), now)
			default:
				b.Get(frame, now)
			}
			now = now.Add(time.Duration(data[i+2]) * time.Millisecond)
			if len(b.packets) > held || len(b.ready) > stretchLen+2*maxLag+1000 {
				t.Fatalf("%d packets and %d samples wait", len(b.packets), len(b.ready))
			}
		}
	})
}
