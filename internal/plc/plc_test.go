package plc

import (
	"math"
	"testing"
)

// voice is a signal with a pitch: a fundamental and two harmonics.
func voice(hz float64, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		t := 2 * math.Pi * hz * float64(i) / 8000
		out[i] = int16(6000*math.Sin(t) + 2500*math.Sin(2*t+1) + 1200*math.Sin(3*t+2))
	}
	return out
}

// pass sends the signal through a concealer, without the frames that are
// lost, and returns what comes out, as late as it comes.
func pass(signal []int16, lost func(frame int) bool) []int16 {
	var c Concealer
	out := make([]int16, 0, len(signal))
	for i := 0; i+Frame <= len(signal); i += Frame {
		frame := make([]int16, Frame)
		if lost(i / Frame) {
			c.Lost(frame)
		} else {
			copy(frame, signal[i:])
			c.Good(frame)
		}
		out = append(out, frame...)
	}
	return out
}

func rms(a []int16) float64 {
	sum := 0.0
	for _, v := range a {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(a)))
}

// distance is the level of the difference between what came out and the
// signal as it would have come out with nothing lost, relative to the
// signal's.
func distance(out, signal []int16, from, to int) float64 {
	diff := make([]int16, to-from)
	for i := range diff {
		diff[i] = out[from+i] - signal[from+i-Delay]
	}
	return rms(diff) / rms(signal[from-Delay:to-Delay])
}

func TestNothingLost(t *testing.T) {
	signal := voice(110, 8000)
	out := pass(signal, func(int) bool { return false })
	for i := Delay; i < len(out); i++ {
		if out[i] != signal[i-Delay] {
			t.Fatalf("sample %d: %d, want %d", i, out[i], signal[i-Delay])
		}
	}
}

func TestPitch(t *testing.T) {
	for _, hz := range []float64{70, 100, 133.3, 160, 200} {
		var c Concealer
		signal := voice(hz, historyLen)
		for i := 0; i+Frame <= len(signal); i += Frame {
			c.Good(append([]int16(nil), signal[i:i+Frame]...))
		}
		c.Lost(make([]int16, Frame))
		if want := 8000 / hz; math.Abs(float64(c.pitch)-want) > 1 {
			t.Errorf("%v Hz: pitch %d, want %.1f", hz, c.pitch, want)
		}
	}
}

// A steady voice goes on through a short loss nearly as it was, where
// silence in its place would be all of the signal away from it.
func TestShortLoss(t *testing.T) {
	for _, hz := range []float64{80, 110, 150, 190} {
		signal := voice(hz, 8000)
		for _, frames := range []int{1, 2} {
			out := pass(signal, func(f int) bool { return f >= 50 && f < 50+frames })
			from := 50*Frame + Delay
			// The second lost frame fades by a tenth of the level on
			// average.
			if d := distance(out, signal, from, from+frames*Frame); d > 0.1*float64(frames) {
				t.Errorf("%v Hz, %d frames lost: %.2f of the signal's level away", hz, frames, d)
			}
			// What follows the loss is the signal again once the join is
			// over.
			if d := distance(out, signal, from+(frames+1)*Frame, from+(frames+3)*Frame); d != 0 {
				t.Errorf("%v Hz, %d frames lost: %.2f away after the loss", hz, frames, d)
			}
		}
	}
}

// Nothing jumps where the repetition starts, goes on and ends: no step
// between samples is much larger than the signal's own.
func TestJoins(t *testing.T) {
	signal := voice(110, 8000)
	step := func(a []int16) (most int) {
		for i := 1; i < len(a); i++ {
			most = max(most, int(math.Abs(float64(a[i])-float64(a[i-1]))))
		}
		return most
	}
	own := step(signal)
	for frames := 1; frames <= 8; frames++ {
		out := pass(signal, func(f int) bool { return f >= 50 && f < 50+frames })
		if most := step(out[49*Frame : (52+frames)*Frame]); most > own*3/2 {
			t.Errorf("%d frames lost: a step of %d, the signal's largest is %d", frames, most, own)
		}
	}
}

// A long loss fades: a fifth less with every frame after the first, and
// silence from the seventh frame on.
func TestFade(t *testing.T) {
	signal := voice(100, 16000)
	out := pass(signal, func(f int) bool { return f >= 50 && f < 70 })
	level := func(frame int) float64 {
		from := (50+frame)*Frame + Delay
		return rms(out[from:from+Frame]) / rms(signal)
	}
	for frame, want := range []float64{1, 0.9, 0.7, 0.5, 0.3, 0.1} {
		if got := level(frame); math.Abs(got-want) > 0.08 {
			t.Errorf("lost frame %d: level %.2f, want %.2f", frame, got, want)
		}
	}
	for frame := 6; frame < 19; frame++ {
		if got := level(frame); got != 0 {
			t.Errorf("lost frame %d: level %.2f, want silence", frame, got)
		}
	}
	// The signal comes back at its level.
	if got := level(21); math.Abs(got-1) > 0.05 {
		t.Errorf("after the loss: level %.2f", got)
	}
}

// A loss at the very start, and losses and arrivals in turn, are taken
// like any other.
func TestOddLosses(t *testing.T) {
	signal := voice(120, 4000)
	pass(signal, func(int) bool { return true })
	pass(signal, func(f int) bool { return f%2 == 0 })
	out := pass(signal, func(f int) bool { return f%5 == 3 })
	if d := distance(out, signal, 20*Frame, 45*Frame); d > 0.25 {
		t.Errorf("every fifth frame lost: %.2f of the signal's level away", d)
	}
}

func FuzzConcealer(f *testing.F) {
	f.Add([]byte{1, 2, 3, 250, 7, 9}, uint64(0b1011))
	f.Fuzz(func(t *testing.T, data []byte, losses uint64) {
		var c Concealer
		for i := 0; i < 64; i++ {
			frame := make([]int16, Frame)
			if losses>>i&1 == 1 {
				c.Lost(frame)
				continue
			}
			for j := range frame {
				if len(data) > 0 {
					b := data[(i*Frame+j)%len(data)]
					frame[j] = int16(b)<<8 | int16(data[(i+j)%len(data)])
				}
			}
			c.Good(frame)
		}
	})
}
