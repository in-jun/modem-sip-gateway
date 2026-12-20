// Package g711 converts between 16-bit linear PCM and the two ITU-T G.711
// companding laws.
package g711

const (
	ulawBias = 0x84
	ulawClip = 32635
)

var (
	ulawToLinear [256]int16
	alawToLinear [256]int16
)

func init() {
	for i := range ulawToLinear {
		ulawToLinear[i] = decodeUlaw(byte(i))
		alawToLinear[i] = decodeAlaw(byte(i))
	}
}

// EncodeUlaw compresses one sample to μ-law.
func EncodeUlaw(s int16) byte {
	v := int(s)
	var sign byte
	if v < 0 {
		v = -v
		sign = 0x80
	}
	if v > ulawClip {
		v = ulawClip
	}
	v += ulawBias
	exp := 7
	for mask := 0x4000; v&mask == 0 && exp > 0; mask >>= 1 {
		exp--
	}
	mant := byte(v>>(exp+3)) & 0x0f
	return ^(sign | byte(exp<<4) | mant)
}

// DecodeUlaw expands one μ-law byte.
func DecodeUlaw(b byte) int16 { return ulawToLinear[b] }

func decodeUlaw(b byte) int16 {
	b = ^b
	exp := int(b>>4) & 7
	mant := int(b & 0x0f)
	v := ((mant << 3) + ulawBias) << exp
	v -= ulawBias
	if b&0x80 != 0 {
		v = -v
	}
	return int16(v)
}

// EncodeAlaw compresses one sample to A-law.
func EncodeAlaw(s int16) byte {
	v := int(s) >> 3
	mask := byte(0xD5)
	if v < 0 {
		mask = 0x55
		v = -v - 1
	}
	seg := 0
	for end := 0x1F; seg < 8 && v > end; end = end<<1 | 1 {
		seg++
	}
	if seg >= 8 {
		return 0x7F ^ mask
	}
	a := byte(seg << 4)
	if seg < 2 {
		a |= byte(v>>1) & 0x0f
	} else {
		a |= byte(v>>seg) & 0x0f
	}
	return a ^ mask
}

// DecodeAlaw expands one A-law byte.
func DecodeAlaw(b byte) int16 { return alawToLinear[b] }

func decodeAlaw(b byte) int16 {
	b ^= 0x55
	t := int(b&0x0f) << 4
	seg := int(b&0x70) >> 4
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= seg - 1
	}
	if b&0x80 != 0 {
		return int16(t)
	}
	return int16(-t)
}

// Codec is one companding law.
type Codec struct {
	Name        string
	PayloadType uint8
	Encode      func(int16) byte
	Decode      func(byte) int16
}

// The static RTP payload types of RFC 3551.
var (
	PCMU = Codec{"PCMU", 0, EncodeUlaw, DecodeUlaw}
	PCMA = Codec{"PCMA", 8, EncodeAlaw, DecodeAlaw}
)
