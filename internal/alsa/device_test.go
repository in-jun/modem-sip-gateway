package alsa

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// TestDevice exercises a real card, named by ALSA_TEST_CARD.
func TestDevice(t *testing.T) {
	card, err := strconv.Atoi(os.Getenv("ALSA_TEST_CARD"))
	if err != nil {
		t.Skip("ALSA_TEST_CARD is not set")
	}
	capture, err := Open(card, true, 8000)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	playback, err := Open(card, false, 8000)
	if err != nil {
		t.Fatal(err)
	}
	defer playback.Close()
	frames := make([]int16, Period)
	start := time.Now()
	for range 50 {
		if err := capture.Read(frames); err != nil {
			t.Fatal(err)
		}
		if err := playback.Write(frames); err != nil {
			t.Fatal(err)
		}
	}
	// 50 periods are one second of audio.
	if d := time.Since(start); d < 800*time.Millisecond || d > 1500*time.Millisecond {
		t.Errorf("50 periods took %v", d)
	}
	done := make(chan error, 1)
	go func() {
		for {
			if err := capture.Read(frames); err != nil {
				done <- err
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond)
	capture.Stop()
	select {
	case err := <-done:
		t.Logf("Read after Stop: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not end a waiting Read")
	}
}
