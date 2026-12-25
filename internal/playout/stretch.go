package playout

import "math"

// Audio is shortened and lengthened by one pitch period at a time: a
// period is cut out of it, or put into it once more, where the periods
// before and after are alike, and the cut is cross-faded. What is heard
// keeps its pitch and loses or gains a few milliseconds.
const (
	// rate is the number of samples in a second.
	rate = 8000
	// stretchLen is how much audio one such change looks at: 30 ms.
	stretchLen = 240
	// The change is made around the middle of it.
	middle = stretchLen / 2
	// The pitch period is looked for from 2.5 to 15 ms, by matching 12.5 ms.
	minLag, maxLag = 20, 120
	matchLen       = 100
	// alike is how alike the periods before and after the middle have to
	// be for speech to be changed.
	alike = 0.9
	// speech is the mean power above which audio is taken for speech.
	// Below it, a change is not heard and is made in any case.
	speech = 8 * 75000
)

// period returns the pitch period of the audio around its middle, and
// whether a period may be taken out or put in there.
func period(in []int16) (lag int, ok bool) {
	best := math.Inf(-1)
	for l := minLag; l <= maxLag; l++ {
		var corr float64
		for i := middle; i < middle+matchLen; i++ {
			corr += float64(in[i]) * float64(in[i-l])
		}
		if corr > best || corr == 0 && best == 0 { // in silence the longest will do
			best, lag = corr, l
		}
	}
	var before, after, cross float64
	for i := range lag {
		a, b := float64(in[middle-lag+i]), float64(in[middle+i])
		before += a * a
		after += b * b
		cross += a * b
	}
	if (before+after)/float64(2*lag) <= speech {
		return lag, true
	}
	return lag, cross > alike*math.Sqrt(before*after)
}

// fade writes to out the samples of from fading out under those of to
// fading in.
func fade(out, from, to []int16) {
	n := len(out)
	for i := range out {
		w := float64(i+1) / float64(n+1)
		out[i] = int16(math.Round((1-w)*float64(from[i]) + w*float64(to[i])))
	}
}

// shorten returns 30 ms of audio without one pitch period, or as it is if
// none may be taken out.
func shorten(in []int16) []int16 {
	lag, ok := period(in)
	if !ok {
		return in
	}
	out := make([]int16, 0, stretchLen-lag)
	out = append(out, in[:middle]...)
	fade(out[middle-lag:], in[middle-lag:middle], in[middle:middle+lag])
	return append(out, in[middle+lag:]...)
}

// lengthen returns 30 ms of audio with one pitch period put in once more,
// or as it is if none may be put in.
func lengthen(in []int16) []int16 {
	lag, ok := period(in)
	if !ok {
		return in
	}
	out := make([]int16, 0, stretchLen+lag)
	out = append(out, in[:middle+lag]...)
	fade(out[middle:], in[middle:middle+lag], in[middle-lag:middle])
	return append(out, in[middle:]...)
}
