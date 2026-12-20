package dtmf

import (
	"math"
	"math/rand/v2"
	"testing"
)

// tone returns ms milliseconds of two frequencies with the given
// amplitudes.
func tone(low, high, ampLow, ampHigh float64, ms int) []int16 {
	out := make([]int16, ms*8)
	for i := range out {
		t := float64(i) / 8000
		out[i] = int16(ampLow*math.Sin(2*math.Pi*low*t) + ampHigh*math.Sin(2*math.Pi*high*t))
	}
	return out
}

func silence(ms int) []int16 { return make([]int16, ms*8) }

// keysIn feeds audio in frames of 20 ms and returns each key that went
// down.
func keysIn(d *Detector, audio []int16) string {
	var out []byte
	var last byte
	for len(audio) >= 160 {
		k := d.Write(audio[:160])
		if k != 0 && k != last {
			out = append(out, k)
		}
		last = k
		audio = audio[160:]
	}
	return string(out)
}

func TestEveryKey(t *testing.T) {
	for r, low := range rows {
		for c, high := range cols {
			want := string(keys[r][c])
			for _, v := range []struct {
				name              string
				lowF, highF, a, b float64
				ms                int
			}{
				{"plain", low, high, 8000, 8000, 100},
				{"short", low, high, 8000, 8000, 50},
				{"quiet", low, high, 400, 400, 100},
				{"loud", low, high, 16000, 16000, 100},
				{"high frequencies", low * 1.015, high * 1.015, 8000, 8000, 100},
				{"low frequencies", low * 0.985, high * 0.985, 8000, 8000, 100},
				{"weak high group", low, high, 8000, 4000, 100},
				{"weak low group", low, high, 4000, 8000, 100},
			} {
				var d Detector
				audio := append(append(silence(33), tone(v.lowF, v.highF, v.a, v.b, v.ms)...), silence(60)...)
				if got := keysIn(&d, audio); got != want {
					t.Errorf("%s, %s: got %q", want, v.name, got)
				}
				if d.Write(silence(20)) != 0 {
					t.Errorf("%s, %s: the key stays down", want, v.name)
				}
			}
		}
	}
}

func TestSequence(t *testing.T) {
	var d Detector
	var audio []int16
	for _, k := range "15#15" {
		for r := range keys {
			for c := range keys[r] {
				if rune(keys[r][c]) == k {
					audio = append(audio, tone(rows[r], cols[c], 6000, 6000, 70)...)
					audio = append(audio, silence(50)...)
				}
			}
		}
	}
	if got := keysIn(&d, audio); got != "15#15" {
		t.Fatalf("got %q", got)
	}
}

// A key held down is one key, however long.
func TestHeld(t *testing.T) {
	var d Detector
	if got := keysIn(&d, append(tone(770, 1336, 8000, 8000, 3000), silence(60)...)); got != "5" {
		t.Fatalf("got %q", got)
	}
}

func TestNotKeys(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	noise := make([]int16, 8000*20)
	for i := range noise {
		noise[i] = int16(rng.IntN(16000) - 8000)
	}
	// A voice-like sound: the harmonics of a pitch that moves, loudest
	// where a vowel has them.
	voice := make([]int16, 8000*20)
	phase := 0.0
	for i := range voice {
		t := float64(i) / 8000
		pitch := 110 + 40*math.Sin(2*math.Pi*0.7*t)
		phase += 2 * math.Pi * pitch / 8000
		formant1, formant2 := 700+200*math.Sin(2*math.Pi*0.31*t), 1300+300*math.Sin(2*math.Pi*0.23*t)
		var s float64
		for h := 1.0; h*pitch < 3400; h++ {
			f := h * pitch
			gain := math.Exp(-math.Pow((f-formant1)/120, 2)) + math.Exp(-math.Pow((f-formant2)/150, 2)) + 0.05
			s += gain * math.Sin(h*phase)
		}
		voice[i] = int16(5000 * s)
	}
	noisy := tone(770, 1336, 3000, 3000, 2000)
	for i := range noisy {
		noisy[i] += int16(rng.IntN(24000) - 12000)
	}
	for name, audio := range map[string][]int16{
		"silence":           silence(2000),
		"noise":             noise,
		"voice":             voice,
		"one frequency":     tone(770, 0, 8000, 0, 2000),
		"two of one group":  tone(697, 852, 8000, 8000, 2000),
		"dial tone":         tone(350, 440, 8000, 8000, 2000),
		"ringing tone":      tone(440, 480, 8000, 8000, 2000),
		"too short":         append(tone(770, 1336, 8000, 8000, 25), silence(100)...),
		"far off frequency": tone(770*1.06, 1336*1.06, 8000, 8000, 2000),
		"one much weaker":   tone(770, 1336, 8000, 500, 2000),
		"buried in noise":   noisy,
		"below the minimum": tone(770, 1336, 100, 100, 2000),
	} {
		var d Detector
		if got := keysIn(&d, audio); got != "" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// A tone with a break of 10 ms is one key.
func TestShortGap(t *testing.T) {
	var d Detector
	audio := append(tone(770, 1336, 8000, 8000, 80), silence(10)...)
	audio = append(audio, tone(770, 1336, 8000, 8000, 80)...)
	if got := keysIn(&d, append(audio, silence(60)...)); got != "5" {
		t.Fatalf("got %q", got)
	}
}

// Every key is heard at the ends of the frequencies Q.24 asks to be taken,
// with noise 20 dB below it, each time.
func TestKeysInNoise(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for r, low := range rows {
		for c, high := range cols {
			for _, off := range []float64{0.985, 1, 1.015} {
				for range 20 {
					audio := append(append(silence(33), tone(low*off, high*off, 6000, 6000, 60)...), silence(60)...)
					for i := range audio {
						// Uniform noise of this width has a tenth of the
						// tone's amplitude as its deviation.
						audio[i] += int16(rng.IntN(2940) - 1470)
					}
					var d Detector
					if got := keysIn(&d, audio); got != string(keys[r][c]) {
						t.Fatalf("%c at %.3f: got %q", keys[r][c], off, got)
					}
				}
			}
		}
	}
}

// A tone 3.5 % off its place is no key, which Q.24 asks for, and neither is
// a voice whose pitch has two harmonics near a key's frequencies for a
// moment while it falls.
func TestOutOfPlace(t *testing.T) {
	for r, low := range rows {
		for c, high := range cols {
			for _, off := range []float64{0.965, 1.035} {
				for _, audio := range [][]int16{tone(low*off, high, 8000, 8000, 2000), tone(low, high*off, 8000, 8000, 2000)} {
					var d Detector
					if got := keysIn(&d, audio); got != "" {
						t.Errorf("%c with one frequency at %.3f: got %q", keys[r][c], off, got)
					}
				}
			}
		}
	}
	voice := make([]int16, 8000)
	phase := 0.0
	for i := range voice {
		pitch := 196 - 12*float64(i)/8000 // the fourth harmonic passes 770 Hz, the eighth 1500 Hz
		phase += 2 * math.Pi * pitch / 8000
		voice[i] = int16(6000*math.Sin(4*phase) + 3500*math.Sin(8*phase) + 600*math.Sin(phase) + 600*math.Sin(2*phase))
	}
	var d Detector
	if got := keysIn(&d, voice); got != "" {
		t.Errorf("voice: got %q", got)
	}
}

// The level is the power of the two frequencies together, in dBm0.
func TestLevel(t *testing.T) {
	for _, want := range []float64{-3, -10, -25} {
		// Each frequency carries half of the power.
		amp := math.Sqrt(zeroLevel * math.Pow(10, want/10))
		var d Detector
		if k := d.Write(tone(770, 1336, amp, amp, 60)); k != '5' {
			t.Fatalf("%v dBm0: key = %q", want, k)
		}
		if got := d.Level(); math.Abs(got-want) > 0.5 {
			t.Errorf("level = %.2f dBm0, want %v", got, want)
		}
	}
}
