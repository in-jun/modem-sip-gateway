package pdu

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseDeliverDefaultAlphabet(t *testing.T) {
	// The widely published example: "hellohello" from 27838890001.
	d, err := ParseDeliver("07917283010010F5040BC87238880900F10000993092516195800AE8329BFD4697D9EC37")
	if err != nil {
		t.Fatal(err)
	}
	if d.From != "27838890001" || d.Text != "hellohello" {
		t.Fatalf("%+v", d)
	}
	want := time.Date(2099, 3, 29, 15, 16, 59, 0, time.FixedZone("", 2*3600))
	if !d.Time.Equal(want) {
		t.Fatalf("time = %v", d.Time)
	}
}

func TestSubmitKnownEncoding(t *testing.T) {
	// "hellohello" to 46708251358, as in the same published example without
	// its validity period.
	s, err := EncodeSubmit("+46708251358", "hellohello", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 1 || s[0].Hex != "0001000B916407281553F800000AE8329BFD4697D9EC37" || s[0].Length != 22 {
		t.Fatalf("%+v", s)
	}
}

// deliverFromSubmit rewrites a submit PDU as the deliver PDU the recipient
// would get, to read back what was encoded.
func deliverFromSubmit(t *testing.T, s Submit) *Deliver {
	t.Helper()
	h := s.Hex[2:] // no service centre
	first := h[0:2]
	addrLen := (int(unhex(h[4:6])) + 1) / 2
	addr := h[4 : 8+2*addrLen]
	rest := h[8+2*addrLen:]
	pidDCS, ud := rest[:4], rest[4:]
	deliverFirst := "04"
	if first == "41" {
		deliverFirst = "44"
	}
	d, err := ParseDeliver("00" + deliverFirst + addr + pidDCS + "42218151320063" + ud)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func unhex(s string) byte {
	var v byte
	for _, c := range s {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= byte(c - '0')
		default:
			v |= byte(c-'A') + 10
		}
	}
	return v
}

func TestRoundTrip(t *testing.T) {
	long7 := strings.Repeat("The quick brown fox {jumps} over the lazy dog €. ", 9)
	longU := strings.Repeat("안녕하세요, 긴 문자 시험입니다 😀. ", 12)
	for _, text := range []string{"", "a", "1234567", "12345678", "price: 5€ [ok] ~^|\\{}", "안녕하세요", "emoji 😀 end",
		strings.Repeat("x", 160), strings.Repeat("x", 161), strings.Repeat("가", 70), strings.Repeat("가", 71), long7, longU} {
		for _, to := range []string{"01012345678", "+821012345678", "114"} {
			subs, err := EncodeSubmit(to, text, 0x5a, false)
			if err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			var got strings.Builder
			for i, s := range subs {
				if s.Length != (len(s.Hex)-2)/2 || s.Length > 164 {
					t.Fatalf("length %d for %d hex digits", s.Length, len(s.Hex))
				}
				d := deliverFromSubmit(t, s)
				if d.From != to {
					t.Fatalf("number = %q, want %q", d.From, to)
				}
				if len(subs) > 1 && (d.Concat == nil || *d.Concat != Concat{Ref: 0x5a, Total: uint8(len(subs)), Seq: uint8(i + 1)}) {
					t.Fatalf("part %d: concat = %+v", i, d.Concat)
				}
				if len(subs) == 1 && d.Concat != nil {
					t.Fatal("single message has a concat header")
				}
				got.WriteString(d.Text)
			}
			if got.String() != text {
				t.Fatalf("round trip of %q gave %q", text, got.String())
			}
		}
	}
}

func TestParseDeliverData(t *testing.T) {
	// An 8-bit message to port 2948 (WAP push) in two parts' first.
	d, err := ParseDeliver("00440B918210214365F70004" + "42218151320063" + "0F" + "0B05040B8423F00003070201" + "AABBCC")
	if err != nil {
		t.Fatal(err)
	}
	if d.Text != "" || string(d.Data) != "\xaa\xbb\xcc" || d.Ports == nil || d.Ports.Dst != 2948 || d.Ports.Src != 9200 ||
		d.Concat == nil || *d.Concat != (Concat{Ref: 7, Total: 2, Seq: 1}) {
		t.Fatalf("%+v ports %+v concat %+v", d, d.Ports, d.Concat)
	}
}

func TestParseDeliverAlphanumericSender(t *testing.T) {
	// Sender "Design@Home" as an alphanumeric address (TS 23.040 annex).
	d, err := ParseDeliver("00" + "04" + "14D0" + "C4F23C7D760390EF7619" + "0000" + "42218151320063" + "00")
	if err != nil {
		t.Fatal(err)
	}
	if d.From != "Design@Home" {
		t.Fatalf("from = %q", d.From)
	}
}

// FuzzEncodeSubmit checks that what is built for a text reads back as that
// text: each part is turned into the message its receiver would get.
func FuzzEncodeSubmit(f *testing.F) {
	f.Add("+821012345678", "hello", uint8(1))
	f.Add("01012345678", "안녕하세요 😀", uint8(0xff))
	f.Add("*12#ABC", strings.Repeat("[euro € and more] ", 40), uint8(0))
	f.Add("114", strings.Repeat("가나다😀", 60), uint8(7))
	f.Fuzz(func(t *testing.T, to, text string, ref uint8) {
		subs, err := EncodeSubmit(to, text, ref, false)
		if err != nil {
			return
		}
		var got strings.Builder
		for i, s := range subs {
			raw, err := hex.DecodeString(s.Hex)
			if err != nil || len(raw) != 1+s.Length || s.Length > 164 {
				t.Fatalf("part %d: %q, length %d: %v", i, s.Hex, s.Length, err)
			}
			// An SMS-SUBMIT is its first octet, a reference, the address
			// and the rest; an SMS-DELIVER has no reference, and a time
			// stamp of seven octets after the two that follow the address.
			tpdu := raw[1:]
			addr := 2 + (int(tpdu[2])+1)/2
			deliver := append([]byte{0x00, tpdu[0] & 0x40}, tpdu[2:2+addr+2]...)
			deliver = append(deliver, 0x42, 0x21, 0x81, 0x51, 0x32, 0x00, 0x63)
			deliver = append(deliver, tpdu[2+addr+2:]...)
			d, err := ParseDeliver(hex.EncodeToString(deliver))
			if err != nil {
				t.Fatalf("part %d does not read: %v\n%s", i, err, s.Hex)
			}
			if !strings.EqualFold(d.From, to) {
				t.Fatalf("to %q read as %q", to, d.From)
			}
			if len(subs) > 1 && (d.Concat == nil || d.Concat.Ref != uint16(ref) || int(d.Concat.Total) != len(subs) || int(d.Concat.Seq) != i+1) {
				t.Fatalf("part %d of %d: %+v", i+1, len(subs), d.Concat)
			}
			got.WriteString(d.Text)
		}
		// Text that is not UTF-8 is sent with what cannot be read replaced.
		if want := string([]rune(text)); got.String() != want {
			t.Fatalf("%q read as %q", want, got.String())
		}
	})
}

func TestParseRejects(t *testing.T) {
	for _, h := range []string{"", "zz", "00", "0004", "07917283010010F5040BC87238880900F10000993092516195800AE8329B",
		"0001000B916407281553F800000AE8329BFD4697D9EC37", "000400810020" + "42218151320063" + "05AA"} {
		if _, err := ParseDeliver(h); err == nil {
			t.Errorf("%q was accepted", h)
		}
	}
}

func FuzzParseDeliver(f *testing.F) {
	f.Add("07917283010010F5040BC87238880900F10000993092516195800AE8329BFD4697D9EC37")
	f.Add("00440B918210214365F70004422181513200630F0B05040B8423F00003070201AABBCC")
	f.Fuzz(func(t *testing.T, s string) { ParseDeliver(s) })
}

// The digits beyond nine of an address (3GPP TS 23.040 section 9.1.2.3).
func TestNumberWithMoreThanDigits(t *testing.T) {
	s, err := EncodeSubmit("*12#ABC", "x", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	// First octet, reference, then the address: 7 digits, unknown type.
	if want := "0781" + "1A" + "B2" + "DC" + "FE"; !strings.HasPrefix(s[0].Hex[6:], want) {
		t.Fatalf("PDU = %s, want the address %s", s[0].Hex, want)
	}
}

func TestBadNumbers(t *testing.T) {
	for _, to := range []string{"", "+", "abc", "0101D", "?", "0101?", "010?1", "0101234567890123456789012"} {
		if _, err := EncodeSubmit(to, "x", 0, false); err == nil {
			t.Errorf("%q was accepted", to)
		}
	}
}

// Text in KS C 5601 is not in the default alphabet, though its coding is a
// reserved one: its octets are kept.
func TestTextInKSC5601(t *testing.T) {
	d, err := ParseDeliver("00040B818010325476F80084" + "62210251040163" + "04" + "B0A1B3AA")
	if err != nil || d.Text != "" || string(d.Data) != "\xb0\xa1\xb3\xaa" {
		t.Fatalf("%+v, %v", d, err)
	}
}

// A status report tells of the message with its reference: received,
// given up, or still tried. A text asks for one with one bit.
func TestStatusReport(t *testing.T) {
	report := func(status string) string {
		// To 01012345678, taken and reported on 2026-12-20 at 15:40:10 and
		// 15:40:12, +09:00.
		return "0791280102194105" + "06" + "2A" + "0B811010325476F8" + "62210251040163" + "62210251042163" + status
	}
	for status, want := range map[string]Status{"00": {Delivered: true}, "01": {}, "20": {}, "40": {Failed: true}, "46": {Failed: true}, "63": {Failed: true}} {
		got, err := ParseStatus(report(status))
		if err != nil {
			t.Fatalf("%s: %v", status, err)
		}
		want.Ref, want.To = 0x2a, "01012345678"
		want.Time = time.Date(2026, 12, 20, 15, 40, 12, 0, time.FixedZone("", 9*3600))
		if got.Ref != want.Ref || got.To != want.To || !got.Time.Equal(want.Time) || got.Delivered != want.Delivered || got.Failed != want.Failed {
			t.Errorf("%s: %+v", status, *got)
		}
	}
	whole := report("00")
	for i := 0; i < len(whole); i += 2 {
		if _, err := ParseStatus(whole[:i]); err == nil {
			t.Fatalf("truncated at %d accepted", i)
		}
	}
	plain, _ := EncodeSubmit("01012345678", "x", 0, false)
	asked, _ := EncodeSubmit("01012345678", "x", 0, true)
	if plain[0].Hex[2:4] != "01" || asked[0].Hex[2:4] != "21" || plain[0].Hex[4:] != asked[0].Hex[4:] {
		t.Fatalf("%s, %s", plain[0].Hex, asked[0].Hex)
	}
	if _, err := ParseStatus(plain[0].Hex); !errors.Is(err, ErrNotStatus) {
		t.Fatalf("err = %v", err)
	}
}
