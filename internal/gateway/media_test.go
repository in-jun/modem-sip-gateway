package gateway

import (
	"errors"
	"math"
	"net"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/g711"
	"github.com/in-jun/modem-sip-gateway/internal/rtp"
	"github.com/in-jun/modem-sip-gateway/internal/sdp"
)

func TestVolume(t *testing.T) {
	for level, want := range map[float64]uint8{3: 0, 0: 0, -9.6: 10, -63: 63, -80: 63} {
		if got := volume(level); got != want {
			t.Errorf("%v dBm0: volume = %d, want %d", level, got, want)
		}
	}
}

// keyed is captured audio in which a key is down for some frames.
type keyed struct {
	down, after int // frames with the key down, and of silence after them
	clock       int
}

func (k *keyed) Read(frames []int16) error {
	if k.down+k.after == 0 {
		return errors.New("over")
	}
	for i := range frames {
		frames[i] = 0
		if k.down > 0 {
			t := float64(k.clock+i) / 8000
			frames[i] = int16(6000*math.Sin(2*math.Pi*770*t) + 6000*math.Sin(2*math.Pi*1336*t))
		}
	}
	k.clock += len(frames)
	if k.down > 0 {
		k.down--
	} else {
		k.after--
	}
	return nil
}
func (k *keyed) Write([]int16) error { return nil }
func (k *keyed) Xruns() int          { return 0 }
func (k *keyed) Stop()               {}
func (k *keyed) Close() error        { return nil }

// sentFor returns the packets that are sent for a key that is down for the
// given number of frames.
func sentFor(t *testing.T, down int) []rtp.Packet {
	t.Helper()
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetReadBuffer(4 << 20)
	m, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	to := peer.LocalAddr().(*net.UDPAddr)
	m.remote.Store(to)
	m.remoteRTCP.Store(&net.UDPAddr{IP: to.IP, Port: to.Port + 1})
	m.codec, m.events, m.eventPT, m.speaks = g711.PCMU, true, 101, true
	m.lastSeen = time.Now()
	const after = 20
	got := make(chan []rtp.Packet)
	go func() {
		var packets []rtp.Packet
		buf := make([]byte, 1500)
		for len(packets) < down+after {
			peer.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, err := peer.Read(buf)
			if err != nil {
				break
			}
			if p, err := rtp.Parse(append([]byte(nil), buf[:n]...)); err == nil {
				packets = append(packets, p)
			}
		}
		got <- packets
	}()
	m.send(&keyed{down: down, after: after})
	packets := <-got
	if len(packets) != down+after {
		t.Fatalf("%d packets for %d frames", len(packets), down+after)
	}
	for i, p := range packets[1:] {
		if p.Sequence != packets[i].Sequence+1 {
			t.Fatalf("sequence %d after %d", p.Sequence, packets[i].Sequence)
		}
	}
	return packets
}

// stalled is a device that loses 300 ms of audio before its third frame.
type stalled struct {
	keyed
	reads int
}

func (s *stalled) Read(frames []int16) error {
	if s.reads++; s.reads == 3 {
		time.Sleep(300 * time.Millisecond)
	}
	return s.keyed.Read(frames)
}

func (s *stalled) Xruns() int { return min(s.reads/3, 1) }

// Lost audio is not sent, and the time it took shows in the timestamps
// (RFC 3550 section 5.1).
func TestTimestampsAfterOverrun(t *testing.T) {
	m, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	m.remote.Store(m.rtcp.LocalAddr().(*net.UDPAddr))
	m.codec, m.lastSeen = g711.PCMU, time.Now()
	start := m.ts
	m.send(&stalled{keyed: keyed{after: 5}})
	if lost := (m.ts - start) / frame; lost < 5+13 || lost > 5+30 {
		t.Errorf("5 frames and 300 ms of loss are %d frames in the timestamps", lost)
	}
}

// A key is told from its start to its end in packets with the timestamp of
// the start and a duration that grows; the last one is sent three times, a
// packet's time apart (RFC 4733 sections 2.5.1.1 to 2.5.1.4).
func TestKeyEvent(t *testing.T) {
	var events []rtp.Packet
	for _, p := range sentFor(t, 10) {
		if p.PayloadType == 101 {
			events = append(events, p)
		} else if len(events) > 0 && len(p.Payload) != 160 {
			t.Fatalf("audio of %d octets after the key", len(p.Payload))
		}
	}
	if len(events) < 6 {
		t.Fatalf("%d event packets", len(events))
	}
	var last rtp.Event
	for i, p := range events {
		e, err := rtp.ParseEvent(p.Payload)
		if err != nil || e.Code != 5 || p.Timestamp != events[0].Timestamp || p.Marker != (i == 0) {
			t.Fatalf("packet %d: %+v %+v, %v", i, p, e, err)
		}
		ending := i >= len(events)-3
		if e.End != ending || !ending && int(e.Duration) != 160*(i+1) || ending && i > len(events)-3 && e != last {
			t.Fatalf("packet %d of %d: %+v", i, len(events), e)
		}
		last = e
	}
}

// A key held for longer than a duration can tell goes on in a part of its
// own: the part that is full ends at the greatest duration, three times and
// without the end, and the next begins there (section 2.5.1.3).
func TestLongKeyEvent(t *testing.T) {
	var events []rtp.Packet
	for _, p := range sentFor(t, 450) {
		if p.PayloadType == 101 {
			events = append(events, p)
		}
	}
	start := events[0].Timestamp
	full, parts := 0, 0
	for i, p := range events {
		e, _ := rtp.ParseEvent(p.Payload)
		switch p.Timestamp {
		case start:
			if e.Duration == math.MaxUint16 {
				if full++; e.End {
					t.Fatalf("packet %d ends the event", i)
				}
			} else if full > 0 {
				t.Fatalf("packet %d goes on in the part that is full: %+v", i, e)
			}
		case start + math.MaxUint16:
			if parts++; full != 3 || p.Marker || e.Duration == 0 {
				t.Fatalf("packet %d: %+v %+v after %d full ones", i, p, e, full)
			}
		default:
			t.Fatalf("packet %d has the timestamp %d, the event began at %d", i, p.Timestamp, start)
		}
	}
	if e, _ := rtp.ParseEvent(events[len(events)-1].Payload); full != 3 || parts < 4 || !e.End {
		t.Fatalf("%d full, %d in the next part, last %+v", full, parts, e)
	}
}

// The answer has a stream for each of the offer, in its order: the audio
// stream that is taken, with the direction that fits the offer's, and the
// others refused. Of the keys offered the first that can be used is taken.
func TestAnswer(t *testing.T) {
	m, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	offer := "v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=-\r\nc=IN IP4 192.0.2.1\r\nt=0 0\r\n" +
		"m=video 4002 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\n" +
		"m=audio 4000 RTP/SAVP 8 0\r\na=sendonly\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm|2^20|1:4\r\n" +
		"a=crypto:2 AES_CM_128_HMAC_SHA1_80 inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm\r\n" +
		"m=image 4004 udptl t38\r\n"
	answer, err := m.accept([]byte(offer), "192.0.2.2", true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sdp.Parse(answer)
	if err != nil || len(s.Media) != 3 {
		t.Fatalf("%v\n%s", err, answer)
	}
	video, audio, image := s.Media[0], s.Media[1], s.Media[2]
	if video.Type != "video" || video.Port != 0 || image.Type != "image" || image.Port != 0 || image.Proto != "udptl" || len(image.Fmt) != 1 || image.Fmt[0] != "t38" {
		t.Fatalf("refused streams:\n%s", answer)
	}
	if audio.Port != m.port || audio.Direction != "recvonly" || len(audio.Crypto) != 1 || audio.Crypto[0].Tag != 2 {
		t.Fatalf("audio:\n%s", answer)
	}
	if !m.hears || m.speaks {
		t.Fatalf("hears %v, speaks %v", m.hears, m.speaks)
	}
}
