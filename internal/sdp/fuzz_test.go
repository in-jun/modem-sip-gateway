package sdp

import "testing"

func FuzzParse(f *testing.F) {
	f.Add([]byte("v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=-\r\nc=IN IP4 192.0.2.1\r\nt=0 0\r\nm=audio 4000 RTP/SAVP 0 8 101\r\na=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-15\r\na=ptime:20\r\na=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:AAAA\r\na=rtcp-mux\r\na=sendrecv\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := Parse(data)
		if err != nil {
			return
		}
		if a := s.Audio(); a != nil {
			s.ConnAddr(a)
			a.Find("PCMU", 8000)
		}
		if _, err := Parse(s.Marshal()); err != nil {
			t.Fatalf("accepted description does not parse again: %v\n%q", err, s.Marshal())
		}
	})
}
