package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/g711"
	"github.com/in-jun/modem-sip-gateway/internal/rtp"
)

// peerOf returns a session without encryption and the socket of its peer.
func peerOf(t *testing.T) (*media, *net.UDPConn) {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	m, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close(); m.close() })
	to := peer.LocalAddr().(*net.UDPAddr)
	m.remote.Store(to)
	m.remoteRTCP.Store(to)
	m.mux = true
	m.codec, m.events, m.eventPT, m.speaks, m.hears = g711.PCMU, true, 101, true, true
	return m, peer
}

func (m *media) addr() *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: m.port}
}

// hear has the session receive the packets and returns the digits.
func hear(m *media, from *net.UDPConn, packets []rtp.Packet) string {
	var digits []byte
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); m.receive(m.rtp, func(d byte) { digits = append(digits, d) }) }()
	for _, p := range packets {
		from.WriteToUDP(p.Append(nil), m.addr())
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	m.close()
	wg.Wait()
	return string(digits)
}

func event(seq uint16, ts uint32, code uint8, end bool, duration uint16) rtp.Packet {
	return rtp.Packet{PayloadType: 101, Sequence: seq, Timestamp: ts, SSRC: 7,
		Payload: rtp.Event{Code: code, End: end, Volume: 10, Duration: duration}.Append(nil)}
}

// RFC 4568 section 6.4: with SDES the first sequence number is below 2^15,
// or a peer that misses the first packets never finds the rollover counter.
func TestInitialSequence(t *testing.T) {
	high := 0
	for range 100 {
		m, err := newMedia()
		if err != nil {
			t.Fatal(err)
		}
		if m.seq >= 1<<15 {
			high++
		}
		m.close()
	}
	if high > 0 {
		t.Errorf("%d of 100 sessions start at a sequence number of 2^15 or more", high)
	}
}

// RFC 4733 section 2.5.2.3: a segment that begins where the last one ended
// goes on with the same event.
func TestLongEventIsOneDigit(t *testing.T) {
	m, peer := peerOf(t)
	if d := hear(m, peer, []rtp.Packet{
		event(1, 1000, 5, false, 160), event(2, 1000, 5, false, 0xffff), event(3, 1000, 5, false, 0xffff),
		event(4, 1000+0xffff, 5, false, 160), event(5, 1000+0xffff, 5, true, 320),
	}); d != "5" {
		t.Errorf("one key held for 8.3 s is the digits %q", d)
	}
}

// A packet of an event that comes after the next event began is late, not
// another key.
func TestLateEventPacket(t *testing.T) {
	m, peer := peerOf(t)
	if d := hear(m, peer, []rtp.Packet{
		event(1, 1000, 1, false, 160), event(2, 1000, 1, true, 320), event(3, 1000, 1, true, 320),
		event(5, 2000, 2, false, 160), event(4, 1000, 1, true, 320), event(6, 2000, 2, false, 320), event(7, 2000, 2, true, 480),
	}); d != "12" {
		t.Errorf("the keys 1 and 2 are the digits %q", d)
	}
}

// RFC 3550 section 6.4.1: the RTP timestamp of a sender report is that of
// its NTP time.
func TestLastReport(t *testing.T) {
	m, peer := peerOf(t)
	c := &paced{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m.run(ctx, c, &paced{}, func(byte) {})
	buf := make([]byte, 1500)
	last := uint32(0)
	for {
		peer.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := peer.Read(buf)
		if err != nil {
			t.Fatal("no report")
		}
		if !rtp.IsRTCP(buf[:n]) {
			last = binary.BigEndian.Uint32(buf[4:])
			continue
		}
		if ts := binary.BigEndian.Uint32(buf[16:]); int32(last-ts) > 1600 || int32(last-ts) < -1600 {
			t.Errorf("the report has the timestamp %d, the last packet %d", ts, last)
		}
		return
	}
}

// paced is a device that takes and gives audio in real time and keeps what
// was played.
type paced struct {
	mu      sync.Mutex
	next    time.Time
	stopped bool
	played  []int16
}

func (p *paced) wait(n int) error {
	if p.next.IsZero() {
		p.next = time.Now()
	}
	p.next = p.next.Add(time.Duration(n) * time.Second / 8000)
	time.Sleep(time.Until(p.next))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return errors.New("stopped")
	}
	return nil
}
func (p *paced) Read(f []int16) error { clear(f); return p.wait(len(f)) }
func (p *paced) Write(f []int16) error {
	p.played = append(p.played, f...)
	return p.wait(len(f))
}
func (p *paced) Xruns() int   { return 0 }
func (p *paced) Stop()        { p.mu.Lock(); p.stopped = true; p.mu.Unlock() }
func (p *paced) Close() error { return nil }

// RFC 4568 section 7.1.2: a key whose mandatory session parameter is not
// supported is not accepted.
func TestSessionParameters(t *testing.T) {
	m, err := newMedia()
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	offer := "v=0\r\no=- 1 1 IN IP4 192.0.2.1\r\ns=-\r\nc=IN IP4 192.0.2.1\r\nt=0 0\r\nm=audio 4000 RTP/SAVP 0\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:4fl6DT4Bi+DWT6MsBt5BOQ7Gda1Jiv7rtpYLOqvm UNENCRYPTED_SRTP\r\n"
	if _, err := m.accept([]byte(offer), "192.0.2.2", true); err == nil {
		t.Error("the offer to send without encryption is accepted")
	}
}
