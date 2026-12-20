package rtp

import (
	"testing"
	"time"
)

func FuzzParse(f *testing.F) {
	f.Add([]byte{0x80, 0x00, 0x00, 0x01, 0, 0, 0, 160, 1, 2, 3, 4, 0xff, 0xff})
	f.Add([]byte{0xb1, 0xe5, 0x00, 0x01, 0, 0, 0, 160, 1, 2, 3, 4, 0, 0, 0, 1, 0xbe, 0xde, 0, 1, 1, 2, 3, 4, 5, 2})
	f.Add([]byte{0x80, 200, 0, 6, 1, 2, 3, 4, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4, 0, 0, 0, 5})
	f.Fuzz(func(t *testing.T, data []byte) {
		PayloadOffset(data)
		if p, err := Parse(data); err == nil {
			ParseEvent(p.Payload)
			var r Receiver
			r.Update(&p, time.Unix(0, 0), 8000)
			r.Report(time.Unix(1, 0))
		}
		if IsRTCP(data) {
			SenderReportTime(data)
		}
	})
}
