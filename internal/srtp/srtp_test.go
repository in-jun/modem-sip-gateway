package srtp

import (
	"bytes"
	"crypto/aes"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 3711 appendix B.2: AES-CM keystream.
func TestKeystreamVector(t *testing.T) {
	block, _ := aes.NewCipher(unhex(t, "2B7E151628AED2A6ABF7158809CF4F3C"))
	k := &sessionKeys{block: block}
	copy(k.salt[:], unhex(t, "F0F1F2F3F4F5F6F7F8F9FAFBFCFD"))
	out := make([]byte, 48)
	k.crypt(0, 0, out)
	want := "E03EAD0935C95E80E166B16DD92B4EB4" + "D23513162B02D0F72A43A2FE4A5F97AB" + "41E95B3BB0A2E8DD477901E4FCA894C0"
	if got := hex.EncodeToString(out); got != hex.EncodeToString(unhex(t, want)) {
		t.Fatalf("keystream = %s", got)
	}
}

// RFC 3711 appendix B.3: key derivation.
func TestKeyDerivationVector(t *testing.T) {
	block, _ := aes.NewCipher(unhex(t, "E1F97A0D3E018BE0D64FA32C06DE4139"))
	salt := unhex(t, "0EC675AD498AFEEBB6960B3AABE6")
	cases := []struct {
		label byte
		want  string
	}{
		{labelRTPEncryption, "C61E7A93744F39EE10734AFE3FF7A087"},
		{labelRTPSalt, "30CBBC08863D8C85D49DB34A9AE1"},
		{labelRTPAuth, "CEBE321F6FF7716B6FD4AB49AF256A156D38BAA4"},
	}
	for _, c := range cases {
		want := unhex(t, c.want)
		if got := derive(block, salt, c.label, len(want)); !bytes.Equal(got, want) {
			t.Errorf("label %d = %x, want %x", c.label, got, want)
		}
	}
}

func rtpPacket(seq uint16, payload string) []byte {
	b := []byte{0x80, 0, 0, 0, 0, 0, 0, 0, 0xca, 0xfe, 0xba, 0xbe}
	binary.BigEndian.PutUint16(b[2:], seq)
	return append(b, payload...)
}

func pair(t *testing.T) (tx, rx *Context) {
	t.Helper()
	master, err := NewMaster()
	if err != nil {
		t.Fatal(err)
	}
	tx, _ = New(master)
	rx, _ = New(master)
	return
}

func TestRTPRoundTripAcrossRollover(t *testing.T) {
	tx, rx := pair(t)
	for i := 0; i < 70000; i += 7 {
		seq := uint16(65000 + i)
		plain := rtpPacket(seq, "hello, world")
		enc, err := tx.ProtectRTP(append([]byte(nil), plain...))
		if err != nil {
			t.Fatal(err)
		}
		if len(enc) != len(plain)+tagLen || bytes.Equal(enc[12:len(plain)], plain[12:]) {
			t.Fatalf("seq %d not protected", seq)
		}
		dec, err := rx.UnprotectRTP(enc)
		if err != nil {
			t.Fatalf("seq %d (step %d): %v", seq, i, err)
		}
		if !bytes.Equal(dec, plain) {
			t.Fatalf("seq %d: got %x", seq, dec)
		}
	}
	const ssrc = 0xcafebabe
	if tx.sources[ssrc].roc != 2 || rx.sources[ssrc].roc != 2 {
		t.Fatalf("roc tx=%d rx=%d, want 2", tx.sources[ssrc].roc, rx.sources[ssrc].roc)
	}
}

func TestRTPRejectsReplayAndTamper(t *testing.T) {
	tx, rx := pair(t)
	enc, _ := tx.ProtectRTP(rtpPacket(1, "payload"))
	if _, err := rx.UnprotectRTP(append([]byte(nil), enc...)); err != nil {
		t.Fatal(err)
	}
	if _, err := rx.UnprotectRTP(append([]byte(nil), enc...)); err != ErrReplay {
		t.Fatalf("replay: %v", err)
	}
	enc, _ = tx.ProtectRTP(rtpPacket(2, "payload"))
	enc[13] ^= 1
	if _, err := rx.UnprotectRTP(enc); err != ErrAuth {
		t.Fatalf("tamper: %v", err)
	}
}

func TestRTPReorderedWithinWindow(t *testing.T) {
	tx, rx := pair(t)
	var encs [][]byte
	for seq := uint16(10); seq < 15; seq++ {
		e, _ := tx.ProtectRTP(rtpPacket(seq, "x"))
		encs = append(encs, e)
	}
	for _, i := range []int{4, 0, 3, 1, 2} {
		if _, err := rx.UnprotectRTP(encs[i]); err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
	}
}

func TestRTCPRoundTrip(t *testing.T) {
	tx, rx := pair(t)
	plain := append([]byte{0x80, 201, 0, 1, 0xca, 0xfe, 0xba, 0xbe}, "report.."...)
	for i := 0; i < 3; i++ {
		enc, err := tx.ProtectRTCP(append([]byte(nil), plain...))
		if err != nil {
			t.Fatal(err)
		}
		if len(enc) != len(plain)+4+tagLen || !bytes.Equal(enc[:8], plain[:8]) || bytes.Equal(enc[8:len(plain)], plain[8:]) {
			t.Fatalf("not protected: %x", enc)
		}
		dup := append([]byte(nil), enc...)
		dec, err := rx.UnprotectRTCP(enc)
		if err != nil || !bytes.Equal(dec, plain) {
			t.Fatalf("got %x, %v", dec, err)
		}
		if _, err := rx.UnprotectRTCP(dup); err != ErrReplay {
			t.Fatalf("replay: %v", err)
		}
	}
}

func TestInline(t *testing.T) {
	master := unhex(t, "E1F97A0D3E018BE0D64FA32C06DE41390EC675AD498AFEEBB6960B3AABE6")
	s := EncodeInline(master)
	if s != "inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm" {
		t.Fatalf("inline = %s", s)
	}
	for _, in := range []string{s, s + "|2^20"} {
		got, err := DecodeInline(in)
		if err != nil || !bytes.Equal(got, master) {
			t.Fatalf("DecodeInline(%q) = %x, %v", in, got, err)
		}
	}
	if _, err := DecodeInline("inline:AAAA"); err == nil {
		t.Fatal("short key accepted")
	}
	// The packets of a key with an MKI carry it, which is not read.
	for _, in := range []string{s + "|2^20|1:4", s + "|1:4"} {
		if _, err := DecodeInline(in); err == nil {
			t.Fatalf("%q accepted", in)
		}
	}
}

// What arrives is unprotected by whoever reads it, at the same time: a
// packet anyone can send, with no key, takes nothing down.
func TestConcurrentUse(t *testing.T) {
	master, err := NewMaster()
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(master)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20000 {
				p := make([]byte, 12+160+10)
				p[0], p[2], p[3] = 0x80, byte(i>>8), byte(i)
				if g%2 == 0 {
					c.UnprotectRTP(p)
				} else {
					p[1] = 200
					c.UnprotectRTCP(p)
				}
			}
		}()
	}
	wg.Wait()
}

// Each source has its own rollover counter and replay window: one that
// starts anew, low in its sequence, is not taken for a replay of another.
func TestSourcesAreApart(t *testing.T) {
	tx, rx := pair(t)
	from := func(ssrc uint32, seq uint16) []byte {
		p := rtpPacket(seq, "payload")
		binary.BigEndian.PutUint32(p[8:], ssrc)
		return p
	}
	through := func(tx *Context, p []byte) error {
		t.Helper()
		sent, err := tx.ProtectRTP(p)
		if err != nil {
			t.Fatal(err)
		}
		_, err = rx.UnprotectRTP(sent)
		return err
	}
	// The first source goes past the end of its sequence numbers.
	for _, seq := range []uint16{65000, 65535, 0, 500} {
		if err := through(tx, from(1, seq)); err != nil {
			t.Fatalf("first source, %d: %v", seq, err)
		}
	}
	// Another begins, with the numbers the first has had.
	for _, seq := range []uint16{65000, 65001, 500} {
		if err := through(tx, from(2, seq)); err != nil {
			t.Fatalf("second source, %d: %v", seq, err)
		}
	}
	// A packet that is not authentic leaves no state behind.
	forged := append(from(3, 1), make([]byte, tagLen)...)
	if _, err := rx.UnprotectRTP(forged); err != ErrAuth {
		t.Fatalf("forged: %v", err)
	}
	if _, known := rx.sources[3]; known || len(rx.sources) != 2 {
		t.Fatalf("%d sources", len(rx.sources))
	}
}
