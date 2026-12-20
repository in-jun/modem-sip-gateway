package modem

// Silence counts the times in a row that a modem was there and did not
// answer, and tells when to restart it: after every third time, by the
// next way each time. Once every way has been tried it starts over with
// twice as many times between two restarts, so that a modem nothing
// restarts is not reset for ever at the same pace.
type Silence struct {
	times int // since the last restart
	way   int // the way to try next
	round int // how often every way has been tried
}

const (
	silentTimes = 3
	maxRounds   = 7 // 3 << 7 times between two restarts at most
)

// Another counts one more time and reports whether the modem is to be
// restarted now.
func (s *Silence) Another() bool {
	if s.times++; s.times < silentTimes<<s.round {
		return false
	}
	s.times = 0
	return true
}

// Way returns the way to restart the modem by, which is the next one each
// time.
func (s *Silence) Way() int {
	s.way++
	return s.way - 1
}

// Over tells that the way Way gave is past the last.
func (s *Silence) Over() {
	s.way = 0
	if s.round < maxRounds {
		s.round++
	}
}
