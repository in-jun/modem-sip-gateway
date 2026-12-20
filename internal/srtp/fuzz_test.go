package srtp

import "testing"

func FuzzUnprotect(f *testing.F) {
	master := make([]byte, MasterLen)
	out, _ := New(master)
	rtp, _ := out.ProtectRTP([]byte{0x80, 0, 0, 1, 0, 0, 0, 160, 1, 2, 3, 4, 9, 9, 9})
	rtcp, _ := out.ProtectRTCP([]byte{0x80, 200, 0, 1, 1, 2, 3, 4})
	f.Add(rtp)
	f.Add(rtcp)
	f.Fuzz(func(t *testing.T, data []byte) {
		in, _ := New(master)
		in.UnprotectRTP(append([]byte(nil), data...))
		in.UnprotectRTCP(append([]byte(nil), data...))
		DecodeInline(string(data))
	})
}
