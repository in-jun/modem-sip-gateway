package modem

import (
	"bytes"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"
)

// The modem is restarted with a client of the device management service
// that sets the operating mode to offline and then to reset. What the
// device says besides the answers is passed over.
func TestQMIRestart(t *testing.T) {
	host, device := net.Pipe()
	defer host.Close()
	var got []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer device.Close()
		buf := make([]byte, 256)
		for _, step := range []struct{ want, noise, answer string }{
			// Allocate a client of service 2: client 7.
			{"01 0f00 00 00 00 00 01 2200 0400 01 0100 02", "01 0b00 80 00 00 02 00 2700 0000", "01 1700 80 00 00 01 01 2200 0c00 02 0400 0000 0000 01 0200 02 07"},
			// Offline, with an indication and another client's answer first.
			{"01 1000 00 02 07 00 0100 2e00 0400 01 0100 03", "01 0c00 80 02 08 02 0100 2e00 0700 02 0400 0100 0300", "01 1300 80 02 07 02 0100 2e00 0700 02 0400 0000 0000"},
			// Reset.
			{"01 1000 00 02 07 00 0200 2e00 0400 01 0100 04", "", "01 1300 80 02 07 02 0200 2e00 0700 02 0400 0000 0000"},
		} {
			n, err := device.Read(buf)
			if err != nil {
				return
			}
			got = append(got, hex.EncodeToString(buf[:n]))
			if want := strings.ReplaceAll(step.want, " ", ""); got[len(got)-1] != want {
				t.Errorf("request %d = %s, want %s", len(got), got[len(got)-1], want)
			}
			for _, frame := range []string{step.noise, step.answer} {
				if b, _ := hex.DecodeString(strings.ReplaceAll(frame, " ", "")); len(b) > 0 {
					device.Write(b)
				}
			}
		}
	}()
	if err := qmiRestart(host); err != nil {
		t.Fatal(err)
	}
	<-done
	if len(got) != 3 {
		t.Fatalf("%d requests", len(got))
	}
}

// A request the device refuses, and one it does not answer, fail.
func TestQMIRefused(t *testing.T) {
	old := qmiWait
	qmiWait = 50 * time.Millisecond
	defer func() { qmiWait = old }()
	host, device := net.Pipe()
	defer host.Close()
	go func() {
		buf := make([]byte, 256)
		device.Read(buf)
		b, _ := hex.DecodeString(strings.ReplaceAll("01 1700 80 00 00 01 01 2200 0c00 02 0400 0100 0500 01 0200 02 07", " ", ""))
		device.Write(b)
		device.Read(buf) // and says nothing
	}()
	if err := qmiRestart(host); err == nil || !bytes.Contains([]byte(err.Error()), []byte("failed")) {
		t.Fatalf("err = %v", err)
	}
	if err := qmiRestart(host); err == nil {
		t.Fatal("no answer was taken for one")
	}
	device.Close()
}
