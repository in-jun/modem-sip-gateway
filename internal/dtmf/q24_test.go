package dtmf

import (
	"math"
	"testing"
)

// level returns the amplitude of a tone that many dB below full scale.
func level(db float64) float64 { return 32768 * math.Pow(10, -db/20) }

// pressed returns the keys heard in one tone between silences.
func pressed(low, high, ampLow, ampHigh float64, ms int) string {
	audio := append(silence(100), tone(low, high, ampLow, ampHigh, ms)...)
	return keysIn(&Detector{}, append(audio, silence(100)...))
}

// every calls f for each of the sixteen keys.
func every(f func(key byte, low, high float64)) {
	for r, low := range rows {
		for c, high := range cols {
			f(keys[r][c], low, high)
		}
	}
}

// The conditions under which ITU-T Q.24 (table A.1) has a receiver take a
// signal, and those under which it has it take none.
func TestQ24Frequency(t *testing.T) {
	every(func(key byte, low, high float64) {
		for _, off := range [][2]float64{{1, 1}, {-1, -1}, {1, -1}, {-1, 1}} {
			// Within 1.5 % a signal is taken, from 3.5 % on it is not.
			if got := pressed(low*(1+off[0]*0.015), high*(1+off[1]*0.015), level(12), level(12), 100); got != string(key) {
				t.Errorf("%c with frequencies 1.5 %% off: %q", key, got)
			}
			if got := pressed(low*(1+off[0]*0.035), high*(1+off[1]*0.035), level(12), level(12), 100); got != "" {
				t.Errorf("%c with frequencies 3.5 %% off: %q", key, got)
			}
		}
	})
}

func TestQ24Duration(t *testing.T) {
	every(func(key byte, low, high float64) {
		// A signal of 40 ms is taken, wherever it starts within the
		// measurements, and one of 23 ms is not.
		for shift := 0; shift < hop; shift += 7 {
			audio := append(make([]int16, 800+shift), tone(low, high, level(12), level(12), 40)...)
			if got := keysIn(&Detector{}, append(audio, silence(100)...)); got != string(key) {
				t.Errorf("%c for 40 ms, %d samples in: %q", key, shift, got)
			}
			audio = append(make([]int16, 800+shift), tone(low, high, level(12), level(12), 23)...)
			if got := keysIn(&Detector{}, append(audio, silence(100)...)); got != "" {
				t.Errorf("%c for 23 ms, %d samples in: %q", key, shift, got)
			}
		}
	})
}

func TestQ24Level(t *testing.T) {
	every(func(key byte, low, high float64) {
		// From the loudest two tones that fit, down to 25 dB below a
		// milliwatt (28 dB below full scale) a signal is taken; 55 dB
		// below a milliwatt it is not.
		for _, db := range []float64{6.1, 16, 28} {
			if got := pressed(low, high, level(db), level(db), 100); got != string(key) {
				t.Errorf("%c at -%v dB: %q", key, db, got)
			}
		}
		if got := pressed(low, high, level(58), level(58), 100); got != "" {
			t.Errorf("%c at -58 dB: %q", key, got)
		}
	})
}

func TestQ24Twist(t *testing.T) {
	every(func(key byte, low, high float64) {
		// One frequency 6 dB stronger than the other, either way, is
		// taken: the administrations in the table ask for 4 to 8 dB.
		if got := pressed(low, high, level(18), level(12), 100); got != string(key) {
			t.Errorf("%c with the high frequency 6 dB stronger: %q", key, got)
		}
		if got := pressed(low, high, level(12), level(18), 100); got != string(key) {
			t.Errorf("%c with the low frequency 6 dB stronger: %q", key, got)
		}
	})
}

func TestQ24Interruption(t *testing.T) {
	every(func(key byte, low, high float64) {
		part := tone(low, high, level(12), level(12), 80)
		// A break of 10 ms does not end a signal, nor does one just short
		// of 20 ms (ETSI ES 201 235-3 clause 4.2.2); a pause of 40 ms does.
		for gap, want := range map[int]string{10: string(key), 19: string(key), 40: string([]byte{key, key})} {
			audio := append(silence(100), part...)
			audio = append(audio, silence(gap)...)
			audio = append(audio, part...)
			if got := keysIn(&Detector{}, append(audio, silence(100)...)); got != want {
				t.Errorf("%c with a gap of %d ms: %q", key, gap, got)
			}
		}
	})
}
