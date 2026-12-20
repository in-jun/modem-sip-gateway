package g711

import "testing"

func TestKnownValues(t *testing.T) {
	cases := []struct {
		in         int16
		ulaw, alaw byte
	}{
		{0, 0xFF, 0xD5},
		{32767, 0x80, 0xAA},
		{-32768, 0x00, 0x2A},
		{1000, 0xCE, 0xFA},
		{-1000, 0x4E, 0x7A},
	}
	for _, c := range cases {
		if got := EncodeUlaw(c.in); got != c.ulaw {
			t.Errorf("EncodeUlaw(%d) = %#02x, want %#02x", c.in, got, c.ulaw)
		}
		if got := EncodeAlaw(c.in); got != c.alaw {
			t.Errorf("EncodeAlaw(%d) = %#02x, want %#02x", c.in, got, c.alaw)
		}
	}
	if DecodeUlaw(0xFF) != 0 {
		t.Errorf("DecodeUlaw(0xFF) = %d", DecodeUlaw(0xFF))
	}
	if DecodeAlaw(0xD5) != 8 {
		t.Errorf("DecodeAlaw(0xD5) = %d", DecodeAlaw(0xD5))
	}
}

// Encoding a decoded code word must give the same code word back, for every
// code word except μ-law's negative zero.
func TestRoundTrip(t *testing.T) {
	for i := 0; i < 256; i++ {
		b := byte(i)
		if got := EncodeAlaw(DecodeAlaw(b)); got != b {
			t.Errorf("alaw %#02x -> %d -> %#02x", b, DecodeAlaw(b), got)
		}
		if b == 0x7F {
			continue
		}
		if got := EncodeUlaw(DecodeUlaw(b)); got != b {
			t.Errorf("ulaw %#02x -> %d -> %#02x", b, DecodeUlaw(b), got)
		}
	}
}

func TestMonotonic(t *testing.T) {
	prevU, prevA := DecodeUlaw(EncodeUlaw(-32768)), DecodeAlaw(EncodeAlaw(-32768))
	for s := -32768; s <= 32767; s += 7 {
		u, a := DecodeUlaw(EncodeUlaw(int16(s))), DecodeAlaw(EncodeAlaw(int16(s)))
		if u < prevU || a < prevA {
			t.Fatalf("not monotonic at %d", s)
		}
		prevU, prevA = u, a
	}
}
