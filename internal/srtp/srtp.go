// Package srtp implements SRTP and SRTCP (RFC 3711) with the one transform
// that SDES offers by default: AES-128 in counter mode with HMAC-SHA1
// truncated to 80 bits. All cryptographic primitives come from the standard
// library.
package srtp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash"
	"strings"
	"sync"
)

const (
	// Suite is the SDES crypto-suite name of the transform (RFC 4568).
	Suite = "AES_CM_128_HMAC_SHA1_80"

	keyLen     = 16
	saltLen    = 14
	authKeyLen = 20
	tagLen     = 10
	// MasterLen is the length of the master key followed by the master salt.
	MasterLen = keyLen + saltLen

	replayWindow = 64
)

// Key derivation labels (RFC 3711 section 4.3.1).
const (
	labelRTPEncryption  = 0
	labelRTPAuth        = 1
	labelRTPSalt        = 2
	labelRTCPEncryption = 3
	labelRTCPAuth       = 4
	labelRTCPSalt       = 5
)

var (
	ErrAuth   = errors.New("srtp: authentication failed")
	ErrReplay = errors.New("srtp: replayed packet")
	ErrShort  = errors.New("srtp: packet too short")
)

// NewMaster returns a fresh random master key and salt.
func NewMaster() ([]byte, error) {
	m := make([]byte, MasterLen)
	_, err := rand.Read(m)
	return m, err
}

// EncodeInline returns the key-info of an SDES crypto attribute for master.
func EncodeInline(master []byte) string {
	return "inline:" + base64.StdEncoding.EncodeToString(master)
}

// DecodeInline parses the key-info of an SDES crypto attribute (RFC 4568
// section 9.2). A lifetime may follow the key. A key with an MKI is refused:
// each of its packets carries that identifier, which is not read here.
func DecodeInline(keyInfo string) ([]byte, error) {
	s, ok := strings.CutPrefix(keyInfo, "inline:")
	if !ok {
		return nil, errors.New("srtp: key method is not inline")
	}
	s, rest, _ := strings.Cut(s, "|")
	if strings.Contains(rest, ":") {
		return nil, errors.New("srtp: a key with an MKI is not supported")
	}
	m, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(m) != MasterLen {
		return nil, errors.New("srtp: master key and salt must be 30 bytes")
	}
	return m, nil
}

// derive runs the key derivation function with a key derivation rate of zero.
func derive(block cipher.Block, masterSalt []byte, label byte, n int) []byte {
	var iv [aes.BlockSize]byte
	copy(iv[:], masterSalt)
	iv[7] ^= label
	out := make([]byte, n)
	cipher.NewCTR(block, iv[:]).XORKeyStream(out, out)
	return out
}

// sessionKeys are the keys of one of the two protocols.
type sessionKeys struct {
	block cipher.Block
	salt  [saltLen]byte
	mac   hash.Hash
}

func newSessionKeys(master []byte, encLabel, authLabel, saltLabel byte) (*sessionKeys, error) {
	if len(master) != MasterLen {
		return nil, errors.New("srtp: master key and salt must be 30 bytes")
	}
	mb, err := aes.NewCipher(master[:keyLen])
	if err != nil {
		return nil, err
	}
	salt := master[keyLen:]
	k := &sessionKeys{}
	if k.block, err = aes.NewCipher(derive(mb, salt, encLabel, keyLen)); err != nil {
		return nil, err
	}
	copy(k.salt[:], derive(mb, salt, saltLabel, saltLen))
	k.mac = hmac.New(sha1.New, derive(mb, salt, authLabel, authKeyLen))
	return k, nil
}

// crypt applies the AES-CM keystream for (ssrc, index) to data.
func (k *sessionKeys) crypt(ssrc uint32, index uint64, data []byte) {
	var iv [aes.BlockSize]byte
	copy(iv[:], k.salt[:])
	var s [4]byte
	binary.BigEndian.PutUint32(s[:], ssrc)
	for i := range s {
		iv[4+i] ^= s[i]
	}
	var x [8]byte
	binary.BigEndian.PutUint64(x[:], index<<16)
	for i := 0; i < 6; i++ {
		iv[8+i] ^= x[i]
	}
	cipher.NewCTR(k.block, iv[:]).XORKeyStream(data, data)
}

// tag appends the authentication tag over the given parts.
func (k *sessionKeys) tag(dst []byte, parts ...[]byte) []byte {
	k.mac.Reset()
	for _, p := range parts {
		k.mac.Write(p)
	}
	var sum [sha1.Size]byte
	return append(dst, k.mac.Sum(sum[:0])[:tagLen]...)
}

// replay is a sliding window over packet indices.
type replay struct {
	started bool
	top     uint64
	mask    uint64
}

func (r *replay) seen(index uint64) bool {
	if !r.started || index > r.top {
		return false
	}
	d := r.top - index
	return d >= replayWindow || r.mask&(1<<d) != 0
}

func (r *replay) mark(index uint64) {
	switch {
	case !r.started:
		r.started, r.top, r.mask = true, index, 1
	case index > r.top:
		if d := index - r.top; d >= replayWindow {
			r.mask = 1
		} else {
			r.mask = r.mask<<d | 1
		}
		r.top = index
	default:
		r.mask |= 1 << (r.top - index)
	}
}

// Context protects or unprotects the packets of one direction, of whatever
// sources. It may be used by several goroutines at once.
type Context struct {
	mu        sync.Mutex // one packet at a time: the keys keep their state
	rtp, rtcp *sessionKeys

	// Each source has its own state (RFC 3711 section 3.2.3). A source
	// that is received has one once a packet of it is found authentic.
	sources map[uint32]*source
}

// source is the state of one synchronisation source.
type source struct {
	// RTP: the rollover counter and highest sequence number.
	started bool
	roc     uint32
	seq     uint16
	window  replay

	rtcpIndex  uint32
	rtcpWindow replay
}

// source returns the state of ssrc, which is new if it has none.
func (c *Context) source(ssrc uint32) (s *source, known bool) {
	if s, known = c.sources[ssrc]; !known {
		s = &source{}
	}
	return s, known
}

// New returns a context for the given master key and salt.
func New(master []byte) (*Context, error) {
	c := &Context{sources: make(map[uint32]*source)}
	var err error
	if c.rtp, err = newSessionKeys(master, labelRTPEncryption, labelRTPAuth, labelRTPSalt); err != nil {
		return nil, err
	}
	if c.rtcp, err = newSessionKeys(master, labelRTCPEncryption, labelRTCPAuth, labelRTCPSalt); err != nil {
		return nil, err
	}
	return c, nil
}

// payloadStart returns the offset of the RTP payload, which is where
// encryption starts.
func payloadStart(b []byte) (int, error) {
	if len(b) < 12 {
		return 0, ErrShort
	}
	n := 12 + 4*int(b[0]&0x0f)
	if b[0]&0x10 != 0 {
		if len(b) < n+4 {
			return 0, ErrShort
		}
		n += 4 + 4*int(binary.BigEndian.Uint16(b[n+2:]))
	}
	if len(b) < n {
		return 0, ErrShort
	}
	return n, nil
}

// ProtectRTP encrypts the RTP packet in place and returns it with the
// authentication tag appended. Packets must be passed in sending order.
func (c *Context) ProtectRTP(packet []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	off, err := payloadStart(packet)
	if err != nil {
		return nil, err
	}
	seq := binary.BigEndian.Uint16(packet[2:])
	ssrc := binary.BigEndian.Uint32(packet[8:])
	src, _ := c.source(ssrc)
	c.sources[ssrc] = src
	if src.started && seq < src.seq {
		src.roc++
	}
	src.started, src.seq = true, seq
	c.rtp.crypt(ssrc, uint64(src.roc)<<16|uint64(seq), packet[off:])
	var roc [4]byte
	binary.BigEndian.PutUint32(roc[:], src.roc)
	return c.rtp.tag(packet, packet, roc[:]), nil
}

// guessROC estimates the rollover counter of a received sequence number
// (RFC 3711 section 3.3.1).
func (c *source) guessROC(seq uint16) uint32 {
	if !c.started {
		return 0
	}
	switch {
	case c.seq < 0x8000 && int(seq)-int(c.seq) > 0x8000:
		return c.roc - 1
	case c.seq >= 0x8000 && int(c.seq)-int(seq) > 0x8000:
		return c.roc + 1
	}
	return c.roc
}

// UnprotectRTP verifies and decrypts the SRTP packet in place and returns
// the RTP packet.
func (c *Context) UnprotectRTP(packet []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(packet) < 12+tagLen {
		return nil, ErrShort
	}
	body, tag := packet[:len(packet)-tagLen], packet[len(packet)-tagLen:]
	off, err := payloadStart(body)
	if err != nil {
		return nil, err
	}
	seq := binary.BigEndian.Uint16(body[2:])
	ssrc := binary.BigEndian.Uint32(body[8:])
	src, known := c.source(ssrc)
	roc := src.guessROC(seq)
	index := uint64(roc)<<16 | uint64(seq)
	if src.window.seen(index) {
		return nil, ErrReplay
	}
	var rb [4]byte
	binary.BigEndian.PutUint32(rb[:], roc)
	var sum [tagLen]byte
	if subtle.ConstantTimeCompare(c.rtp.tag(sum[:0], body, rb[:]), tag) != 1 {
		return nil, ErrAuth
	}
	if !known {
		c.sources[ssrc] = src
	}
	c.rtp.crypt(ssrc, index, body[off:])
	src.window.mark(index)
	if !src.started || index > uint64(src.roc)<<16|uint64(src.seq) {
		src.started, src.roc, src.seq = true, roc, seq
	}
	return body, nil
}

// ProtectRTCP encrypts the compound RTCP packet in place and returns it with
// the SRTCP index and the authentication tag appended.
func (c *Context) ProtectRTCP(packet []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(packet) < 8 {
		return nil, ErrShort
	}
	// The index is zero for the first packet and one more for each after
	// it (RFC 3711 section 3.4).
	ssrc := binary.BigEndian.Uint32(packet[4:])
	src, _ := c.source(ssrc)
	c.sources[ssrc] = src
	index := src.rtcpIndex
	src.rtcpIndex = (index + 1) & 0x7fffffff
	c.rtcp.crypt(ssrc, uint64(index), packet[8:])
	packet = binary.BigEndian.AppendUint32(packet, 1<<31|index)
	return c.rtcp.tag(packet, packet), nil
}

// UnprotectRTCP verifies and decrypts the SRTCP packet in place and returns
// the RTCP packet.
func (c *Context) UnprotectRTCP(packet []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(packet) < 8+4+tagLen {
		return nil, ErrShort
	}
	signed, tag := packet[:len(packet)-tagLen], packet[len(packet)-tagLen:]
	var sum [tagLen]byte
	if subtle.ConstantTimeCompare(c.rtcp.tag(sum[:0], signed), tag) != 1 {
		return nil, ErrAuth
	}
	body := signed[:len(signed)-4]
	word := binary.BigEndian.Uint32(signed[len(signed)-4:])
	index := uint64(word & 0x7fffffff)
	ssrc := binary.BigEndian.Uint32(body[4:])
	src, known := c.source(ssrc)
	if src.rtcpWindow.seen(index) {
		return nil, ErrReplay
	}
	if !known {
		c.sources[ssrc] = src
	}
	if word>>31 == 1 {
		c.rtcp.crypt(ssrc, index, body[8:])
	}
	src.rtcpWindow.mark(index)
	return body, nil
}
