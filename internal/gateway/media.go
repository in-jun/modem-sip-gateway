package gateway

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/alsa"
	"github.com/in-jun/modem-sip-gateway/internal/dtmf"
	"github.com/in-jun/modem-sip-gateway/internal/g711"
	"github.com/in-jun/modem-sip-gateway/internal/playout"
	"github.com/in-jun/modem-sip-gateway/internal/rtp"
	"github.com/in-jun/modem-sip-gateway/internal/sdp"
	"github.com/in-jun/modem-sip-gateway/internal/srtp"
)

const (
	clockRate = 8000
	frame     = alsa.Period // samples in one packet: 20 ms

	// rtcpInterval is the fixed minimum of RFC 3550 section 6.2.
	rtcpInterval = 5 * time.Second
	// mediaTimeout ends a call whose peer has gone without a BYE: after
	// five report intervals it has left (RFC 3550 section 6.3.5).
	mediaTimeout = 5 * rtcpInterval
)

// Audio is the modem's voice channel: 16-bit mono samples at 8000 Hz.
type Audio interface {
	Read(frames []int16) error
	Write(frames []int16) error
	// Xruns returns how many times the device ran dry or over.
	Xruns() int
	// Stop makes a Read or Write that is waiting return with an error.
	Stop()
	Close() error
}

var codecs = []g711.Codec{g711.PCMU, g711.PCMA}

// media is the RTP session of one call.
type media struct {
	rtp, rtcp *net.UDPConn
	port      int
	key       []byte // the master key for what this side sends

	codec   g711.Codec
	eventPT uint8
	events  bool
	// remote and remoteRTCP are where the peer's media is: where it said,
	// until it is heard from elsewhere.
	remote     atomic.Pointer[net.UDPAddr]
	remoteRTCP atomic.Pointer[net.UDPAddr]
	// hears says the peer sends audio, and speaks that it takes it.
	hears, speaks bool
	// signalling is the address the peer's SIP messages come from.
	signalling  net.IP
	mux         bool
	out, in     *srtp.Context // nil without encryption
	ssrc        uint32
	cname       string
	sessionID   uint64
	sentPackets uint32
	sentOctets  uint32
	seq         uint16 // of the next packet
	ts          uint32

	mu       sync.Mutex
	receiver rtp.Receiver
	received uint64
	source   string
	lastSeen time.Time
	keysOut  int // the keys of the line that were sent as events
	keysIn   int // the events of the peer that were keys

	playout   *playout.Buffer // what was received and waits to be played
	tones     chan byte       // the digits the peer sent
	receivers sync.WaitGroup
}

// newMedia binds an even port for RTP and the next one for RTCP.
func newMedia() (*media, error) {
	for range 16 {
		a, err := net.ListenUDP("udp", nil)
		if err != nil {
			return nil, err
		}
		port := a.LocalAddr().(*net.UDPAddr).Port
		if port%2 != 0 {
			a.Close()
			continue
		}
		b, err := net.ListenUDP("udp", &net.UDPAddr{Port: port + 1})
		if err != nil {
			a.Close()
			continue
		}
		key, err := srtp.NewMaster()
		if err != nil {
			a.Close()
			b.Close()
			return nil, err
		}
		// The sequence starts in the lower half of its numbers, so that it does
		// not wrap before the peer has heard it (RFC 4568 section 6.4).
		var r [20]byte
		rand.Read(r[:])
		return &media{rtp: a, rtcp: b, port: port, key: key, playout: playout.New(), tones: make(chan byte, toneQueue),
			seq: binary.BigEndian.Uint16(r[16:]) & 0x7fff, ts: binary.BigEndian.Uint32(r[4:]),
			ssrc: binary.BigEndian.Uint32(r[0:]), sessionID: uint64(binary.BigEndian.Uint32(r[4:])),
			cname: hex.EncodeToString(r[8:16])}, nil
	}
	return nil, errors.New("gateway: no free pair of media ports")
}

func (m *media) close() {
	m.rtp.Close()
	m.rtcp.Close()
}

// describe builds this side's description of its audio stream.
func (m *media) describe(formats []sdp.Format, crypto *sdp.Crypto, mux bool) sdp.Media {
	md := sdp.Media{Type: "audio", Port: m.port, Proto: sdp.ProtoAVP, Formats: formats, Ptime: 20, RTCPMux: mux}
	if crypto != nil {
		md.Proto = sdp.ProtoSAVP
		md.Crypto = []sdp.Crypto{*crypto}
	}
	return md
}

// session builds this side's session description with the given streams.
func (m *media) session(addr string, streams []sdp.Media) []byte {
	s := sdp.Session{User: "-", ID: m.sessionID, Version: m.sessionID, Origin: addr, Addr: addr, Media: streams}
	return s.Marshal()
}

func eventFormat(pt uint8) sdp.Format {
	return sdp.Format{PayloadType: pt, Name: "telephone-event", ClockRate: clockRate, Params: "0-15"}
}

// offer returns a session description that offers every codec.
func (m *media) offer(addr string, secure bool) []byte {
	var formats []sdp.Format
	for _, c := range codecs {
		formats = append(formats, sdp.Format{PayloadType: c.PayloadType, Name: c.Name, ClockRate: clockRate})
	}
	formats = append(formats, eventFormat(101))
	var crypto *sdp.Crypto
	if secure {
		crypto = &sdp.Crypto{Tag: 1, Suite: srtp.Suite, KeyInfo: srtp.EncodeInline(m.key)}
	}
	return m.session(addr, []sdp.Media{m.describe(formats, crypto, true)})
}

// setRemote takes from the peer's description what does not depend on who
// offered: where to send, the codec, the event payload type and the key.
func (m *media) setRemote(s *sdp.Session, secure bool) (*sdp.Media, *sdp.Crypto, error) {
	a := s.Audio()
	if a == nil || a.Port == 0 {
		return nil, nil, errors.New("gateway: the peer has no audio stream")
	}
	// What the peer does not send is not played, and it is sent nothing it
	// does not take (RFC 3264 sections 5.1 and 6.1).
	dir := s.Dir(a)
	m.hears, m.speaks = dir == "sendrecv" || dir == "sendonly", dir == "sendrecv" || dir == "recvonly"
	ip := net.ParseIP(s.ConnAddr(a))
	if ip == nil {
		return nil, nil, fmt.Errorf("gateway: bad media address %q", s.ConnAddr(a))
	}
	m.remote.Store(&net.UDPAddr{IP: ip, Port: a.Port})
	m.remoteRTCP.Store(&net.UDPAddr{IP: ip, Port: a.Port + 1})
	found := false
	for _, f := range a.Formats {
		for _, c := range codecs {
			// The static payload types need no rtpmap (RFC 3551 section 6).
			if !found && f.PayloadType == c.PayloadType {
				m.codec, found = c, true
			}
		}
	}
	if !found {
		return nil, nil, errors.New("gateway: no codec in common")
	}
	if f := a.Find("telephone-event", clockRate); f != nil {
		m.eventPT, m.events = f.PayloadType, true
	}
	var crypto *sdp.Crypto
	if a.Proto == sdp.ProtoSAVP {
		// The first of the peer's that can be used (RFC 4568 section 7.1.2).
		var key []byte
		err := errors.New("gateway: no SRTP crypto suite in common")
		for i := range a.Crypto {
			if a.Crypto[i].Suite != srtp.Suite {
				continue
			}
			if key, err = srtp.DecodeInline(a.Crypto[i].KeyInfo); err == nil {
				crypto = &a.Crypto[i]
				break
			}
		}
		if crypto == nil {
			return nil, nil, err
		}
		if m.in, err = srtp.New(key); err != nil {
			return nil, nil, err
		}
		if m.out, err = srtp.New(m.key); err != nil {
			return nil, nil, err
		}
	} else if a.Proto != sdp.ProtoAVP {
		return nil, nil, fmt.Errorf("gateway: unsupported media transport %q", a.Proto)
	}
	if secure && crypto == nil {
		return nil, nil, errors.New("gateway: the peer does not encrypt media")
	}
	return a, crypto, nil
}

// apply takes the peer's answer to offer.
func (m *media) apply(answer []byte, secure bool) error {
	s, err := sdp.Parse(answer)
	if err != nil {
		return err
	}
	a, _, err := m.setRemote(s, secure)
	if err != nil {
		return err
	}
	m.mux = a.RTCPMux
	return nil
}

// accept takes the peer's offer and returns the answer to it.
func (m *media) accept(offer []byte, addr string, secure bool) ([]byte, error) {
	s, err := sdp.Parse(offer)
	if err != nil {
		return nil, err
	}
	a, crypto, err := m.setRemote(s, secure)
	if err != nil {
		return nil, err
	}
	m.mux = a.RTCPMux
	formats := []sdp.Format{{PayloadType: m.codec.PayloadType, Name: m.codec.Name, ClockRate: clockRate}}
	if m.events {
		formats = append(formats, eventFormat(m.eventPT))
	}
	if crypto != nil {
		crypto = &sdp.Crypto{Tag: crypto.Tag, Suite: srtp.Suite, KeyInfo: srtp.EncodeInline(m.key)}
	}
	// The answer has a stream for each of the offer, in its order: the
	// audio stream that is taken, and the others refused (RFC 3264 section
	// 6).
	streams := make([]sdp.Media, len(s.Media))
	for i := range s.Media {
		if o := &s.Media[i]; o != a {
			streams[i] = sdp.Media{Type: o.Type, Proto: o.Proto, Fmt: o.Fmt}
			continue
		}
		streams[i] = m.describe(formats, crypto, m.mux)
		switch {
		case m.hears && !m.speaks:
			streams[i].Direction = "recvonly"
		case m.speaks && !m.hears:
			streams[i].Direction = "sendonly"
		case !m.hears:
			streams[i].Direction = "inactive"
		}
	}
	return m.session(addr, streams), nil
}

// stats describes what was received and how it was played, and how many
// keys went each way, for the log.
func (m *media) stats() (packets uint64, source string, played playout.Stats, keysOut, keysIn int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.received, m.source, m.playout.Stats(), m.keysOut, m.keysIn
}

// from reports whether a packet from the given address belongs to the
// session, and has what is sent go to where it came from: a peer behind an
// address translator sends from another address than the one it knows and
// names. A packet belongs if it comes from where the media is taken to be.
// From elsewhere, one that proved the session's key does, and without keys
// one from the host the peer's SIP messages come from (RFC 7362 section 5).
func (m *media) from(addr *net.UDPAddr, remote *atomic.Pointer[net.UDPAddr]) bool {
	if now := remote.Load(); addr.Port == now.Port && addr.IP.Equal(now.IP) {
		return true
	}
	if m.in == nil && !addr.IP.Equal(m.signalling) {
		return false
	}
	remote.Store(addr)
	return true
}

// forget drops the audio that has come so far.
func (m *media) forget() error {
	raw, err := m.rtp.SyscallConn()
	if err != nil {
		return err
	}
	var b [1]byte
	return raw.Read(func(fd uintptr) bool {
		for {
			if _, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_DONTWAIT); err != nil && err != syscall.EINTR {
				return true
			}
		}
	})
}

// listen has what the peer sends taken in from now on, until the session is
// closed. What comes before run plays it waits, with the time it came at.
func (m *media) listen() {
	for _, conn := range []*net.UDPConn{m.rtp, m.rtcp} {
		m.receivers.Add(1)
		go func() {
			defer m.receivers.Done()
			m.receive(conn)
		}()
	}
}

// run carries audio between the modem and the peer, which is listened to,
// until ctx is done or a side fails. Key tones in the captured audio are
// sent to the peer as RFC 4733 events.
func (m *media) run(ctx context.Context, capture, playback Audio) error {
	m.mu.Lock()
	m.lastSeen = time.Now()
	m.mu.Unlock()
	errs := make(chan error, 2)
	stop := make(chan struct{})
	var senders, players sync.WaitGroup
	start := func(wg *sync.WaitGroup, f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- f()
		}()
	}
	start(&senders, func() error { return m.send(capture) })
	// The device sets the pace: a write waits until there is room for it.
	start(&players, func() error {
		frames := make([]int16, playout.Tick)
		for {
			select {
			case <-stop:
				return nil
			default:
			}
			m.playout.Get(frames, time.Now())
			if err := playback.Write(frames); err != nil {
				if isClosed(stop) {
					return nil
				}
				return fmt.Errorf("gateway: audio playback: %w", err)
			}
		}
	})
	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	capture.Stop()
	senders.Wait() // the sender owns the outgoing packet state
	m.sendRTCP(true)
	m.close()
	m.receivers.Wait()
	playback.Stop()
	close(stop)
	players.Wait()
	return err
}

func (m *media) write(packet []byte, control bool) {
	var err error
	if m.out != nil {
		if control {
			packet, err = m.out.ProtectRTCP(packet)
		} else {
			packet, err = m.out.ProtectRTP(packet)
		}
		if err != nil {
			return
		}
	}
	if control && !m.mux {
		m.rtcp.WriteToUDP(packet, m.remoteRTCP.Load())
		return
	}
	m.rtp.WriteToUDP(packet, m.remote.Load())
}

// volume returns what an event tells of the power of its tone: the level
// from 0 to -63 dBm0 without its sign (RFC 4733 section 2.3.2).
func volume(level float64) uint8 { return uint8(min(max(math.Round(-level), 0), 63)) }

// send packetizes captured audio. The capture device's clock paces it.
func (m *media) send(capture Audio) error {
	pcm := make([]int16, frame)
	payload := make([]byte, frame)
	buf := make([]byte, 0, 256)
	var keys dtmf.Detector
	var event struct {
		key   byte // the key that is down, 0 if none
		code  uint8
		level uint8 // how far below 0 dBm0 the tone is, in dB
		start uint32
		sent  bool      // its first packet went
		last  rtp.Event // the packet that ends it, or a part of it
		again int       // how often that packet is still to be sent
	}
	nextReport := time.Now().Add(rtcpInterval)
	first := true
	lost, read := capture.Xruns(), time.Now()
	for {
		if err := capture.Read(pcm); err != nil {
			return fmt.Errorf("gateway: audio capture: %w", err)
		}
		// Audio the device had to drop took its time all the same: the
		// timestamps go on with the clock (RFC 3550 section 5.1).
		now := time.Now()
		if n := capture.Xruns(); n != lost {
			lost = n
			m.ts += uint32(max(now.Sub(read)/(20*time.Millisecond)-1, 0)) * frame
		}
		read = now
		var key byte
		if m.events {
			key = keys.Write(pcm)
		}
		if event.key == 0 && event.again == 0 && key != 0 {
			if code, ok := rtp.EventCode(key); ok {
				event.key, event.code, event.start, event.sent = key, code, m.ts, false
				event.level = volume(keys.Level())
				m.mu.Lock()
				m.keysOut++
				m.mu.Unlock()
			}
		}
		p := rtp.Packet{Sequence: m.seq, Timestamp: m.ts, SSRC: m.ssrc}
		switch {
		case event.again > 0:
			// The last packet of an event, or of a part of one, is sent
			// three times in all, one each time a packet is due (RFC 4733
			// section 2.5.1.4).
			event.again--
			p.PayloadType, p.Timestamp, p.Payload = m.eventPT, event.start, event.last.Append(payload[:0])
			if event.again == 0 && !event.last.End {
				event.start += math.MaxUint16 // the next part begins where this one ended
			}
		case event.key != 0:
			// RFC 4733 section 2.5.1: the event takes the place of the audio
			// while the key is down; the timestamp stays at its start and
			// the duration grows. An event too long for the duration there
			// is room for goes on in a part of its own (section 2.5.1.3).
			e := rtp.Event{Code: event.code, Volume: event.level, End: key != event.key}
			duration := m.ts + frame - event.start
			p.PayloadType, p.Timestamp, p.Marker = m.eventPT, event.start, !event.sent
			event.sent = true
			switch {
			case e.End:
				event.key, event.last, event.again = 0, e, 2
			case duration >= math.MaxUint16:
				duration = math.MaxUint16
				event.last, event.again = e, 2
			}
			e.Duration = uint16(duration)
			if event.again > 0 {
				event.last.Duration = e.Duration
			}
			p.Payload = e.Append(payload[:0])
		default:
			for i, s := range pcm {
				payload[i] = m.codec.Encode(s)
			}
			p.PayloadType, p.Marker, p.Payload = m.codec.PayloadType, first, payload
			first = false
		}
		if m.speaks {
			m.seq++
			m.write(p.Append(buf[:0]), false)
			m.sentPackets++
			m.sentOctets += uint32(len(p.Payload))
		}
		m.ts += frame
		if now.After(nextReport) {
			nextReport = now.Add(rtcpInterval)
			m.mu.Lock()
			idle := now.Sub(m.lastSeen)
			m.mu.Unlock()
			if idle > mediaTimeout {
				return errors.New("gateway: nothing received from the peer")
			}
			m.sendRTCP(false)
		}
	}
}

// sendRTCP sends a sender report, with BYE when the session ends.
func (m *media) sendRTCP(bye bool) {
	if m.remote.Load() == nil {
		return
	}
	now := time.Now()
	m.mu.Lock()
	report := m.receiver.Report(now)
	m.mu.Unlock()
	sender := &rtp.SenderInfo{Time: now, Timestamp: m.ts, Packets: m.sentPackets, Octets: m.sentOctets}
	b := rtp.AppendReport(nil, m.ssrc, sender, report, m.cname)
	if bye {
		b = rtp.AppendBye(b, m.ssrc)
	}
	m.write(b, true)
}

// events tells the events of a stream apart. Every packet of one event has
// the timestamp of its start.
type events struct {
	any         bool
	ssrc, start uint32
	last        rtp.Event
}

// lateEvent is how far before the last event one is late; one before that is
// of a sender that started its timestamps again.
const lateEvent = 5 * clockRate

// next returns the digit of an event that begins with the packet, or 0.
func (v *events) next(p *rtp.Packet) byte {
	e, err := rtp.ParseEvent(p.Payload)
	same := v.any && p.SSRC == v.ssrc
	if back := int32(v.start - p.Timestamp); err != nil || same && back > 0 && back < lateEvent {
		return 0 // of an event before the last
	}
	begins := !same || p.Timestamp != v.start
	// An event too long for the duration there is room for goes on in a part
	// that begins where the one before ended (RFC 4733 section 2.5.1.3).
	goesOn := same && !v.last.End && e.Code == v.last.Code && p.Timestamp-v.start == math.MaxUint16
	v.any, v.ssrc, v.start, v.last = true, p.SSRC, p.Timestamp, e
	if !begins || goesOn {
		return 0
	}
	return e.Digit()
}

// receive handles what arrives on one socket.
func (m *media) receive(conn *net.UDPConn) {
	buf := make([]byte, 2048) // 200 ms of audio (RFC 3551 section 4.2), encrypted
	var keys events
	remote := &m.remote
	if conn == m.rtcp {
		remote = &m.remoteRTCP
	}
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return // closed
		}
		packet := buf[:n]
		now := time.Now()
		// Each socket takes what it is for: control packets come to the
		// other one unless both go through one (RFC 5761).
		if control := rtp.IsRTCP(packet); control != (conn == m.rtcp) && !(control && m.mux) {
			continue
		}
		if rtp.IsRTCP(packet) {
			if m.in != nil {
				if packet, err = m.in.UnprotectRTCP(packet); err != nil {
					continue
				}
			}
			if !m.from(from, remote) {
				continue
			}
			m.mu.Lock()
			m.lastSeen = now
			if lsr, ok := rtp.SenderReportTime(packet); ok {
				m.receiver.SenderReport(lsr, now)
			}
			m.mu.Unlock()
			continue
		}
		if m.in != nil {
			if packet, err = m.in.UnprotectRTP(packet); err != nil {
				continue
			}
		}
		p, err := rtp.Parse(packet)
		if err != nil || !m.hears || !m.from(from, remote) {
			continue
		}
		m.mu.Lock()
		m.lastSeen = now
		m.received++
		m.source = from.String()
		m.mu.Unlock()
		if m.events && p.PayloadType == m.eventPT {
			if d := keys.next(&p); d != 0 {
				m.mu.Lock()
				m.keysIn++
				m.mu.Unlock()
				select {
				case m.tones <- d:
				default:
				}
			}
			continue
		}
		var decode func(byte) int16
		for _, c := range codecs {
			if p.PayloadType == c.PayloadType {
				decode = c.Decode
			}
		}
		if decode == nil {
			continue
		}
		m.mu.Lock()
		m.receiver.Update(&p, now, clockRate)
		m.mu.Unlock()
		frames := make([]int16, len(p.Payload))
		for i, b := range p.Payload {
			frames[i] = decode(b)
		}
		m.playout.Put(p.SSRC, p.Timestamp, frames, now)
	}
}
