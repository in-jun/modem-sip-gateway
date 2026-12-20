package modem

import "testing"

func TestSilence(t *testing.T) {
	var s Silence
	var got []int
	next := func(times int) {
		for i := 1; i <= times; i++ {
			restart := s.Another()
			if restart != (i == times) {
				t.Fatalf("after %d of %d times: restart = %v", i, times, restart)
			}
			if restart {
				got = append(got, s.Way())
			}
		}
	}
	next(3)
	next(3)
	next(3)
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("ways = %v", got)
	}
	// Past the last way: the first again, at half the pace.
	s.Over()
	got = nil
	next(6)
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("ways = %v", got)
	}
	// The pace has a limit.
	for range 20 {
		s.Over()
	}
	next(3 << 7)
}
