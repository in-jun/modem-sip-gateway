package pdu

// The GSM 7-bit default alphabet and its extension table (3GPP TS 23.038
// section 6.2.1).
var alphabet = [128]rune{
	'@', '£', '$', '¥', 'è', 'é', 'ù', 'ì', 'ò', 'Ç', '\n', 'Ø', 'ø', '\r', 'Å', 'å',
	'Δ', '_', 'Φ', 'Γ', 'Λ', 'Ω', 'Π', 'Ψ', 'Σ', 'Θ', 'Ξ', 0x1b, 'Æ', 'æ', 'ß', 'É',
	' ', '!', '"', '#', '¤', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', '/',
	'0', '1', '2', '3', '4', '5', '6', '7', '8', '9', ':', ';', '<', '=', '>', '?',
	'¡', 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'I', 'J', 'K', 'L', 'M', 'N', 'O',
	'P', 'Q', 'R', 'S', 'T', 'U', 'V', 'W', 'X', 'Y', 'Z', 'Ä', 'Ö', 'Ñ', 'Ü', '§',
	'¿', 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm', 'n', 'o',
	'p', 'q', 'r', 's', 't', 'u', 'v', 'w', 'x', 'y', 'z', 'ä', 'ö', 'ñ', 'ü', 'à',
}

const escape = 0x1b

var extension = map[byte]rune{
	0x0a: '\f', 0x14: '^', 0x28: '{', 0x29: '}', 0x2f: '\\', 0x3c: '[', 0x3d: '~', 0x3e: ']', 0x40: '|', 0x65: '€',
}

var (
	toSeptet    = map[rune]byte{}
	toExtension = map[rune]byte{}
)

func init() {
	for i, r := range alphabet {
		if i != escape {
			toSeptet[r] = byte(i)
		}
	}
	for b, r := range extension {
		toExtension[r] = b
	}
}

// septets encodes text in the default alphabet, one septet per element. ok
// is false if a character is not in the alphabet.
func septets(text string) (out []byte, ok bool) {
	for _, r := range text {
		if b, in := toSeptet[r]; in {
			out = append(out, b)
		} else if b, in := toExtension[r]; in {
			out = append(out, escape, b)
		} else {
			return nil, false
		}
	}
	return out, true
}

// fromSeptets decodes septets of the default alphabet.
func fromSeptets(s []byte) string {
	out := make([]rune, 0, len(s))
	for i := 0; i < len(s); i++ {
		b := s[i] & 0x7f
		if b == escape {
			if i+1 < len(s) {
				i++
				if r, ok := extension[s[i]&0x7f]; ok {
					out = append(out, r)
					continue
				}
				// An unknown extension shows as the character itself.
				out = append(out, alphabet[s[i]&0x7f])
			}
			continue
		}
		out = append(out, alphabet[b])
	}
	return string(out)
}

// pack packs septets into octets after fill bits of padding.
func pack(s []byte, fill int) []byte {
	out := make([]byte, (fill+7*len(s)+7)/8)
	bit := fill
	for _, v := range s {
		out[bit/8] |= v << (bit % 8)
		if bit%8 > 1 {
			out[bit/8+1] |= v >> (8 - bit%8)
		}
		bit += 7
	}
	return out
}

// unpack reads n septets from octets after fill bits of padding.
func unpack(b []byte, fill, n int) []byte {
	out := make([]byte, 0, n)
	bit := fill
	for range n {
		if bit/8 >= len(b) {
			break
		}
		v := b[bit/8] >> (bit % 8)
		if bit%8 > 1 && bit/8+1 < len(b) {
			v |= b[bit/8+1] << (8 - bit%8)
		}
		out = append(out, v&0x7f)
		bit += 7
	}
	return out
}
