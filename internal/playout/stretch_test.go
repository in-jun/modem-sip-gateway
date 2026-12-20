package playout

import (
	"math"
	"math/rand/v2"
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

func noise(level float64, n int) []int16 {
	r := rand.New(rand.NewPCG(1, 2))
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(level * (2*r.Float64() - 1))
	}
	return out
}

// step returns the largest difference between samples next to each other.
func step(a []int16) (most int) {
	for i := 1; i < len(a); i++ {
		most = max(most, int(math.Abs(float64(a[i])-float64(a[i-1]))))
	}
	return most
}

// strongest returns the frequency that carries most of the signal, to 1 Hz.
func strongest(a []int16) (hz float64) {
	best := 0.0
	for f := 50.0; f <= 1000; f++ {
		var re, im float64
		for i, v := range a {
			t := 2 * math.Pi * f * float64(i) / 8000
			re += float64(v) * math.Cos(t)
			im += float64(v) * math.Sin(t)
		}
		if p := re*re + im*im; p > best {
			best, hz = p, f
		}
	}
	return hz
}

// A voice loses or gains a whole number of its periods, keeps its pitch,
// and has no jump where it was changed.
func TestStretchVoice(t *testing.T) {
	for _, hz := range []float64{80, 100, 125, 160, 200, 250, 320} {
		in := voice(hz, stretchLen)
		for name, change := range map[string]func([]int16) []int16{"shorten": shorten, "lengthen": lengthen} {
			out := change(in)
			periods := math.Abs(float64(len(out)-len(in))) / (8000 / hz)
			if periods < 0.5 || math.Abs(periods-math.Round(periods)) > 0.05 {
				t.Errorf("%s %v Hz: %d samples became %d, %.2f periods", name, hz, len(in), len(out), periods)
			}
			// As measured on the same number of samples of the signal
			// itself: few samples do not tell a frequency exactly.
			if got, want := strongest(out), strongest(voice(hz, len(out))); math.Abs(got-want) > 2 {
				t.Errorf("%s %v Hz: the pitch is measured as %v Hz, the signal's as %v Hz", name, hz, got, want)
			}
			if most, own := step(out), step(in); most > own*11/10 {
				t.Errorf("%s %v Hz: a step of %d, the signal's largest is %d", name, hz, most, own)
			}
		}
	}
}

// Audio that is neither quiet nor alike before and after its middle, such
// as a loud noise or the start of a word, is left as it is.
func TestStretchRefused(t *testing.T) {
	loud := noise(8000, stretchLen)
	onset := append(make([]int16, middle), voice(150, middle)...)
	for name, in := range map[string][]int16{"noise": loud, "onset": onset} {
		if out := shorten(in); len(out) != len(in) {
			t.Errorf("%s was shortened by %d", name, len(in)-len(out))
		}
		if out := lengthen(in); len(out) != len(in) {
			t.Errorf("%s was lengthened by %d", name, len(out)-len(in))
		}
	}
}

// Quiet audio is changed whatever it is like: nothing of it is heard.
func TestStretchQuiet(t *testing.T) {
	for name, in := range map[string][]int16{"silence": make([]int16, stretchLen), "noise": noise(300, stretchLen)} {
		if out := shorten(in); len(in)-len(out) < minLag || len(in)-len(out) > maxLag {
			t.Errorf("%s was shortened by %d", name, len(in)-len(out))
		}
		if out := lengthen(in); len(out)-len(in) < minLag || len(out)-len(in) > maxLag {
			t.Errorf("%s was lengthened by %d", name, len(out)-len(in))
		}
	}
}

func FuzzStretch(f *testing.F) {
	f.Add([]byte{1, 200, 3, 90})
	f.Fuzz(func(t *testing.T, data []byte) {
		in := make([]int16, stretchLen)
		for i := range in {
			if len(data) > 1 {
				in[i] = int16(data[i%len(data)])<<8 | int16(data[(i+1)%len(data)])
			}
		}
		if n := len(shorten(in)); n > stretchLen || n < stretchLen-maxLag {
			t.Fatalf("shortened to %d", n)
		}
		if n := len(lengthen(in)); n < stretchLen || n > stretchLen+maxLag {
			t.Fatalf("lengthened to %d", n)
		}
	})
}
