// Package dtmf detects the tones of telephone keys in audio sampled at
// 8 kHz, by the conditions of ITU-T Q.24: two frequencies, one of each
// group and each within 1.5 % of its place, that carry most of the signal
// at similar levels for 40 ms.
package dtmf

import (
	"math"
	"strings"
)

const (
	// window is how many samples one measurement takes: 16 ms, which tells
	// the frequencies of a group apart and still follows a short tone.
	window = 128
	hop    = window / 2
	// needed is how many measurements in a row make a tone. They span
	// 32 ms, so that a tone of 40 ms, which Q.24 asks to be taken, holds
	// them wherever it starts, and one of 23 ms, which it asks not to be
	// taken, never does.
	needed = 3
	// span is the samples that the needed measurements cover, which is
	// long enough to tell where a frequency is.
	span = window + (needed-1)*hop
	// A frequency is looked for at steps of a quarter of a percent up to
	// 3.5 % from its place, and is the key's if it is found within 1.5 %,
	// which is what Q.24 asks to be taken.
	places  = 29
	inPlace = 6
	// lost is how many measurements without the tone end it: a break of
	// less than 20 ms does not, which ETSI ES 201 235-3 clause 4.2.2 asks
	// for, and a pause of 40 ms does.
	lost = 5

	// minPower is the mean square of the weakest signal that is looked at,
	// 40 dB below full scale.
	minPower = 32768 * 32768 / 1e4
	// minShare is how much of the signal's energy the two frequencies must
	// carry. Speech, which spreads its energy, stays below it.
	minShare = 0.8
	// maxTwist is how much stronger one frequency may be than the other:
	// 8 dB.
	maxTwist = 6.3
	// minLead is how much stronger a frequency must be than the others of
	// its group: 6 dB.
	minLead = 4
)

var (
	rows = [4]float64{697, 770, 852, 941}
	cols = [4]float64{1209, 1336, 1477, 1633}
	keys = [4]string{"123A", "456B", "789C", "*0#D"}

	// coeff holds 2cos(2πf/8000) for the rows, then the columns: for each
	// its frequency and the ends of the 1.5 % by which a sender may be off.
	// around holds the same for the places a frequency is looked for.
	coeff  [8][3]float64
	around [8][places]float64
)

func init() {
	for i, f := range append(rows[:], cols[:]...) {
		for j, k := range [3]float64{0.985, 1, 1.015} {
			coeff[i][j] = 2 * math.Cos(2*math.Pi*f*k/8000)
		}
		for j := range places {
			k := 1 + 0.0025*float64(j-places/2)
			around[i][j] = 2 * math.Cos(2*math.Pi*f*k/8000)
		}
	}
}

// power returns the power of the samples at the frequency of a coefficient,
// by the Goertzel algorithm.
func power(samples []int16, c float64) float64 {
	var s1, s2 float64
	for _, s := range samples {
		s1, s2 = float64(s)+c*s1-s2, s1
	}
	return s1*s1 + s2*s2 - c*s1*s2
}

// Detector follows one stream of audio.
type Detector struct {
	buf   [span]int16 // the last samples; the measurement takes the newest
	n     int         // samples in buf not measured yet, with those before them
	seen  byte        // the key of the last measurements
	run   int         // how many measurements in a row gave seen
	key   byte        // the key that is down, 0 if none
	other int         // how many measurements in a row did not give key
	level float64     // the mean square of the tone, at the measurement that made it the key
}

// Write takes the next samples and returns the key that is down after
// them, or 0.
func (d *Detector) Write(pcm []int16) byte {
	for len(pcm) > 0 {
		c := copy(d.buf[span-window+d.n:], pcm)
		d.n += c
		pcm = pcm[c:]
		if d.n < window {
			break
		}
		d.step(measure(d.buf[span-window:]))
		copy(d.buf[:], d.buf[hop:])
		d.n = window - hop
	}
	return d.key
}

// zeroLevel is the mean square of a sine at 0 dBm0: 3.17 dB below the
// largest sine there is room for (ITU-T G.711, the μ-law).
var zeroLevel = 32768 * 32768 / 2 / math.Pow(10, 0.317)

// Level returns the power of the tone of the key that is down, in dBm0.
func (d *Detector) Level() float64 { return 10 * math.Log10(d.level/zeroLevel) }

func (d *Detector) step(k byte, level float64) {
	if k != 0 && k == d.seen {
		d.run++
	} else {
		d.seen, d.run = k, 1
	}
	if d.key != 0 {
		if k == d.key {
			d.other = 0
		} else if d.other++; d.other >= lost {
			d.key = 0
		}
	}
	if d.key == 0 && d.seen != 0 && d.run >= needed && d.placed(d.seen) {
		d.key, d.other, d.level = d.seen, 0, level
	}
}

// placed reports whether the two frequencies of the key, over the samples
// of the needed measurements, are where the key's are. A voice has two
// such frequencies now and then, a pitch and its double, but the double of
// a row's frequency is 4 % from the nearest column's.
func (d *Detector) placed(key byte) bool {
	for row, k := range keys {
		col := strings.IndexByte(k, key)
		if col < 0 {
			continue
		}
		for _, i := range [2]int{row, 4 + col} {
			best, most := 0, 0.0
			for j, c := range around[i] {
				if p := power(d.buf[:], c); p > most {
					best, most = j, p
				}
			}
			if best < places/2-inPlace || best > places/2+inPlace {
				return false
			}
		}
	}
	return true
}

// measure returns the key whose tone fills the window, or 0, and the mean
// square of what the tone's two frequencies carry.
func measure(buf []int16) (byte, float64) {
	var energy float64
	for _, s := range buf {
		energy += float64(s) * float64(s)
	}
	if energy < minPower*window {
		return 0, 0
	}
	// The Goertzel algorithm gives the power at a frequency; as a share of
	// the energy, a pure tone gives 1.
	var share [8]float64
	for i, tuned := range coeff {
		for _, c := range tuned {
			share[i] = max(share[i], 2*power(buf, c)/(window*energy))
		}
	}
	row, okRow := strongest(share[:4])
	col, okCol := strongest(share[4:])
	if !okRow || !okCol {
		return 0, 0
	}
	low, high := share[row], share[4+col]
	if low+high < minShare || low > high*maxTwist || high > low*maxTwist {
		return 0, 0
	}
	return keys[row][col], (low + high) * energy / window
}

// strongest returns the index of the largest value and whether it leads
// the others clearly.
func strongest(v []float64) (int, bool) {
	best := 0
	for i := range v {
		if v[i] > v[best] {
			best = i
		}
	}
	for i := range v {
		if i != best && v[i]*minLead > v[best] {
			return best, false
		}
	}
	return best, true
}
