// Package plc conceals lost audio sampled at 8 kHz by the algorithm of
// ITU-T G.711 Appendix I: the last pitch period heard is repeated in place
// of what is missing, joined to what came before and to what comes after by
// overlap-add, and faded out if the loss goes on. Audio passes through in
// frames of 10 ms and comes out 3.75 ms late: the end of a frame cannot be
// played before it is known whether it has to be joined to a repetition.
package plc

import "math"

const (
	// Frame is the number of samples in a frame: 10 ms.
	Frame = 80
	// Delay is the number of samples by which audio comes out late.
	Delay = overlapMax

	pitchMin   = 40  // the shortest pitch period: 200 Hz
	pitchMax   = 120 // the longest: 66 Hz
	overlapMax = pitchMax / 4
	historyLen = 3*pitchMax + overlapMax
	corrLen    = 160 // 20 ms are matched to find the pitch
	// minPower keeps the match of near silence from being divided by
	// nothing.
	minPower = 250
	// endOverlapStep is by how much the join to the audio after a loss
	// grows with every lost frame: 4 ms.
	endOverlapStep = 32
	// fade is how much of the level is lost with every frame after the
	// first, and silent is the number of lost frames after which nothing
	// is left of it.
	fade   = 0.2
	silent = 6
)

// Concealer follows one stream of audio. The zero value is ready for use.
type Concealer struct {
	history [historyLen]int16 // what came out, and the Delay samples yet to
	lost    int               // frames lost in a row

	// The state of a loss: the audio before it, of which the last
	// periods are repeated, where in them the repetition is, and the last
	// quarter period as it was.
	periods [historyLen]float64
	lastq   [overlapMax]float64
	pitch   int
	overlap int // a quarter of the pitch
	used    int // samples at the end of periods that are repeated
	offset  int // the next of them
}

// Good takes a frame that arrived and replaces it by what is to be played
// now. The first frame after a loss is joined to the repetition.
func (c *Concealer) Good(frame []int16) {
	if c.lost > 0 {
		n := min(c.overlap+(c.lost-1)*endOverlapStep, Frame)
		synthetic := make([]int16, n)
		c.repeat(synthetic)
		gain := max(1-float64(c.lost-1)*fade, 0)
		for i := range n {
			right := float64(i+1) / float64(n)
			frame[i] = clip((1-right)*gain*float64(synthetic[i]) + right*float64(frame[i]))
		}
		c.lost = 0
	}
	c.save(frame)
}

// Lost fills a frame that did not arrive with what is to be played now.
func (c *Concealer) Lost(frame []int16) {
	switch {
	case c.lost == 0:
		// One period is repeated, with its start joined to the audio
		// before it over a quarter period.
		for i, s := range c.history {
			c.periods[i] = float64(s)
		}
		c.pitch = c.findPitch()
		c.overlap = c.pitch / 4
		copy(c.lastq[:], c.periods[historyLen-c.overlap:])
		c.offset, c.used = 0, 0
		c.extend()
		// The end of the last frame that arrived has not come out yet:
		// it is that join.
		for i, s := range c.periods[historyLen-c.overlap:] {
			c.history[historyLen-c.overlap+i] = int16(s)
		}
		c.repeat(frame[:Frame])
	case c.lost == 1 || c.lost == 2:
		// One period more is repeated from now on, which sounds less like
		// a tone. The repetition goes on as it was for a quarter period
		// and is joined to the new one.
		var before [overlapMax]int16
		offset := c.offset
		c.repeat(before[:c.overlap])
		for c.offset = offset; c.offset > c.pitch; c.offset -= c.pitch {
		}
		c.extend()
		c.repeat(frame[:Frame])
		for i := range c.overlap {
			right := float64(i+1) / float64(c.overlap)
			frame[i] = clip((1-right)*float64(before[i]) + right*float64(frame[i]))
		}
		c.scale(frame[:Frame])
	case c.lost >= silent:
		clear(frame[:Frame])
	default:
		c.repeat(frame[:Frame])
		c.scale(frame[:Frame])
	}
	c.lost++
	c.save(frame)
}

// extend adds a period to those that are repeated and joins its start to
// the end of the last one, as that was before the loss.
func (c *Concealer) extend() {
	c.used += c.pitch
	start := historyLen - c.used
	for i := range c.overlap {
		right := float64(i+1) / float64(c.overlap)
		c.periods[historyLen-c.overlap+i] = (1-right)*c.lastq[i] + right*c.periods[start-c.overlap+i]
	}
}

// repeat fills out with the next samples of the repetition.
func (c *Concealer) repeat(out []int16) {
	start := historyLen - c.used
	for i := range out {
		out[i] = int16(c.periods[start+c.offset])
		if c.offset++; c.offset == c.used {
			c.offset = 0
		}
	}
}

// scale fades a frame of the repetition.
func (c *Concealer) scale(frame []int16) {
	gain := 1 - float64(c.lost-1)*fade
	for i := range frame {
		frame[i] = int16(float64(frame[i]) * gain)
		gain -= fade / Frame
	}
}

// save adds a frame to what came out and replaces it by the frame that is
// Delay samples older.
func (c *Concealer) save(frame []int16) {
	copy(c.history[:], c.history[Frame:])
	copy(c.history[historyLen-Frame:], frame[:Frame])
	copy(frame, c.history[historyLen-Frame-Delay:historyLen-Delay])
}

// findPitch returns the pitch period of the audio before the loss: the lag
// at which its last 20 ms are most like what came before them. Every other
// lag is tried on every other sample first, and then the lags next to the
// best of those on all samples.
func (c *Concealer) findPitch() int {
	last := c.periods[historyLen-corrLen:]
	lagged := c.periods[historyLen-corrLen-pitchMax:]
	match := func(at, step int) float64 {
		var corr, energy float64
		for i := 0; i < corrLen; i += step {
			corr += lagged[at+i] * last[i]
			energy += lagged[at+i] * lagged[at+i]
		}
		return corr / math.Sqrt(max(energy, minPower))
	}
	best, bestCorr := 0, match(0, 2)
	for at := 2; at <= pitchMax-pitchMin; at += 2 {
		if corr := match(at, 2); corr >= bestCorr {
			best, bestCorr = at, corr
		}
	}
	from, to := max(best-1, 0), min(best+1, pitchMax-pitchMin)
	best, bestCorr = from, match(from, 1)
	for at := from + 1; at <= to; at++ {
		if corr := match(at, 1); corr > bestCorr {
			best, bestCorr = at, corr
		}
	}
	return pitchMax - best
}

func clip(v float64) int16 {
	return int16(max(math.MinInt16, min(math.MaxInt16, v)))
}
