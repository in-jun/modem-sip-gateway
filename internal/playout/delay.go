package playout

import "time"

// How long audio has to wait before it is played, so that packets that
// come late are there in time, is learned from how late packets come. A
// stream starts with the least wait: a longer one makes every stream on a
// calm network begin with audio that is lengthened and then shortened
// again, while a stream that starts with the least wait on a network that
// is not calm has some 10 ms more concealed until its lateness is counted.
const (
	// window is how far back packets are remembered.
	window = 2 * time.Second
	// The lateness of packets is counted in buckets of 20 ms. Twice a
	// second the largest lateness since the last time is added, and what
	// was counted before weighs less by the factor forget, which is
	// reached over the first additions.
	bucket      = 20 * time.Millisecond
	buckets     = 100
	sample      = 500 * time.Millisecond
	forget      = 0.983
	startWeight = 2
	// quantile is the share of that lateness the wait is to cover.
	quantile = 0.95
)

// arrival is a packet's time of arrival and the time of its first sample
// on the sender's clock.
type arrival struct {
	at    time.Time
	stamp int64 // in samples
}

// lateness measures how late packets come and how long audio should wait.
type lateness struct {
	recent []arrival // in order of stamp, within window of the newest
	share  [buckets]float64
	added  int
	since  time.Time
	most   time.Duration // the largest lateness since
	wait   time.Duration
}

func newLateness() *lateness {
	l := &lateness{wait: bucket}
	// Until lateness has been counted, short latenesses are taken for
	// likely: half of all in the first bucket, half of the rest in the
	// next, and so on.
	p := 1.0
	for i := range l.share {
		p /= 2
		l.share[i] = p
	}
	l.share[buckets-1] += p
	return l
}

func span(samples int64) time.Duration {
	return time.Duration(samples) * time.Second / rate
}

// soonest returns the recent packet that came soonest for its place in
// the stream: the others are late by comparison with it.
func (l *lateness) soonest() arrival {
	if len(l.recent) == 0 {
		return arrival{}
	}
	soonest := l.recent[0]
	for _, a := range l.recent[1:] {
		if a.at.Sub(soonest.at) < span(a.stamp-soonest.stamp) {
			soonest = a
		}
	}
	return soonest
}

// behind returns how much later a sample is at a time than it would be
// had it come like the packet.
func (a arrival) behind(stamp int64, at time.Time) time.Duration {
	if a.at.IsZero() {
		return 0
	}
	return max(at.Sub(a.at)-span(stamp-a.stamp), 0)
}

// largest returns the largest lateness of the recent packets.
func (l *lateness) largest(soonest arrival) (most time.Duration) {
	for _, a := range l.recent {
		most = max(most, soonest.behind(a.stamp, a.at))
	}
	return most
}

// arrived takes note of a packet.
func (l *lateness) arrived(stamp int64, at time.Time) {
	i := len(l.recent)
	for i > 0 && l.recent[i-1].stamp > stamp {
		i--
	}
	if i > 0 && l.recent[i-1].stamp == stamp {
		return
	}
	l.recent = append(l.recent, arrival{})
	copy(l.recent[i+1:], l.recent[i:])
	l.recent[i] = arrival{at: at, stamp: stamp}
	newest := l.recent[len(l.recent)-1].stamp
	for span(newest-l.recent[0].stamp) > window {
		l.recent = l.recent[1:]
	}
	if len(l.recent) < 2 {
		return
	}
	if l.since.IsZero() {
		l.since = at
	}
	l.most = max(l.most, l.soonest().behind(stamp, at))
	if at.Sub(l.since) <= sample {
		return
	}
	l.count(l.most)
	l.since, l.most = at, 0
}

// count adds a lateness to the buckets and sets the wait to the end of the
// bucket below which the quantile of them lies.
func (l *lateness) count(d time.Duration) {
	if i := int(d / bucket); i < buckets {
		weight := min(forget, max(0, 1-startWeight/float64(l.added+1)))
		for j := range l.share {
			l.share[j] *= weight
		}
		l.share[i] += 1 - weight
		l.added++
	}
	sum := 0.0
	for i, p := range l.share {
		if sum += p; sum >= quantile || i == buckets-1 {
			l.wait = time.Duration(i+1) * bucket
			return
		}
	}
}
