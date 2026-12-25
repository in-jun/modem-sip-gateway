package sip

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math/big"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The keep-alive values of RFC 5626 section 4.4 and the retransmission
// timer of RFC 5389 section 7.2.1.
var (
	streamKeepInterval   = 120 * time.Second // the most between two pings over a stream
	datagramKeepInterval = 29 * time.Second  // the most between two Binding Requests
	datagramKeepSpread   = 5 * time.Second
	pongTimeout          = 10 * time.Second
	stunRTO              = 500 * time.Millisecond
)

var (
	ping = []byte("\r\n\r\n")
	pong = []byte("\r\n")

	errNoPong = errors.New("sip: no pong to a keep-alive")
)

// keeping is what the server told about keep-alives, in its answer to the
// last REGISTER or to the INVITE of a call.
type keeping struct {
	// answered: the server answers keep-alives, so a pong is expected over
	// a stream and Binding Requests may be sent over UDP.
	answered bool
	every    time.Duration // the interval the server recommends; 0 if none
}

func seconds(s string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// viaKeeping reads the "keep" parameter of the Via this side added to a
// request, as its response has it: a value tells that the server takes
// keep-alives, and how often (RFC 6223 sections 4.3 and 5).
func viaKeeping(resp *Message) keeping {
	if via, err := ParseVia(resp.Get("Via")); err == nil {
		if v := via.Param("keep"); v != "" {
			return keeping{true, seconds(v)}
		}
	}
	return keeping{}
}

// keepingOf reads what a successful REGISTER response tells: the "keep"
// parameter, the "outbound" option-tag in Require with the Flow-Timer
// header (RFC 5626 sections 4.2 and 4.4), or an "ob" parameter in Path (RFC
// 5626 section 8).
func keepingOf(resp *Message) keeping {
	k := viaKeeping(resp)
	if slices.ContainsFunc(resp.Values("Require"), func(v string) bool { return strings.EqualFold(v, "outbound") }) {
		k.answered = true
		if v := resp.Get("Flow-Timer"); v != "" {
			k.every = seconds(v)
		}
	}
	for _, p := range resp.Values("Path") {
		if a, err := ParseAddr(p); err == nil {
			if _, ok := a.URI.Param("ob"); ok {
				k.answered = true
			}
		}
	}
	return k
}

// wait returns the time to the next keep-alive: between 80% and 100% of
// what the server recommends, else of the default for the transport.
func (k keeping) wait(stream bool) time.Duration {
	most, spread := datagramKeepInterval, datagramKeepSpread
	if stream {
		most, spread = streamKeepInterval, streamKeepInterval/5
	}
	if k.every > 0 {
		most, spread = k.every, k.every/5
	}
	return most - upTo(spread)
}

// upTo returns a random time that is at most d.
func upTo(d time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d)+1))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

// and joins what two answers told: keep-alives are answered if either said
// so, and sent as often as the one that asks for more.
func (k keeping) and(o keeping) keeping {
	k.answered = k.answered || o.answered
	if o.every > 0 && (k.every == 0 || o.every < k.every) {
		k.every = o.every
	}
	return k
}

// keeping returns what holds now: what the registration told, and each
// call for as long as it lasts (RFC 6223 section 4.2).
func (ua *UA) keeping() keeping {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	k := ua.keep
	for _, d := range ua.dialogs {
		k = k.and(d.keep)
	}
	return k
}

// willing marks the response to an INVITE whose sender is willing to send
// keep-alives: they are taken, at the sender's discretion (RFC 6223
// section 4.4).
func willing(req, resp *Message) {
	via, err := ParseVia(req.Get("Via"))
	if err != nil {
		return
	}
	if v, ok := param(via.Params, "keep"); !ok || v != "" {
		return
	}
	vias := resp.Values("Via")
	resp.Del("Via")
	for i, v := range vias {
		if i == 0 {
			v = keepParam.ReplaceAllString(v, "${1}keep=0${2}")
		}
		resp.Add("Via", v)
	}
}

// keepParam finds a "keep" Via parameter that has no value.
var keepParam = regexp.MustCompile(`(?i)(;\s*)keep(\s*;|\s*$)`)

// setKeeping takes what the registration told, and returns what it had told
// before.
func (ua *UA) setKeeping(k keeping) (before keeping) {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	before, ua.keep = ua.keep, k
	return before
}

// blank takes an empty line read between messages. It is the pong when a
// ping waits for one; else two of them are a ping, which is answered.
func (c *conn) blank() {
	if c.pinged.CompareAndSwap(true, false) {
		c.blanks = 0
		c.ua.kept.Store(true)
		select {
		case c.pong <- struct{}{}:
		default:
		}
		return
	}
	if c.blanks++; c.blanks%2 == 0 {
		c.write(pong)
	}
}

// keepStream sends pings over the connection to the server until it ends.
// A ping may always be sent (RFC 3261 section 7.5); a pong is expected only
// from a server that has told it answers (RFC 5626 section 4.4.1).
func (ua *UA) keepStream(c *conn) {
	defer ua.wg.Done()
	for {
		select {
		case <-c.done:
			return
		case <-c.told:
			continue // the wait is another now
		case <-time.After(ua.keeping().wait(true)):
		}
		expect := ua.keeping().answered
		if expect {
			select {
			case <-c.pong:
			default:
			}
			c.pinged.Store(true)
		}
		if err := c.write(ping); err != nil {
			ua.drop(c, err)
			return
		}
		if !expect {
			continue
		}
		select {
		case <-c.pong:
		case <-c.done:
			return
		case <-time.After(pongTimeout):
			ua.drop(c, errNoPong)
			return
		}
	}
}

// keepDatagram sends Binding Requests to the server over the SIP socket
// while the server has told that it answers them (RFC 5626 section 8).
func (ua *UA) keepDatagram() {
	defer ua.wg.Done()
	for {
		select {
		case <-ua.closed:
			return
		case <-time.After(ua.keeping().wait(false)):
		}
		if !ua.keeping().answered {
			ua.setMapped("")
			continue
		}
		if err := ua.bind(); err != nil {
			select {
			case <-ua.closed:
				return
			default:
			}
			ua.log.Info("flow failed", "reason", err.Error())
			ua.setKeeping(keeping{})
			ua.setMapped("")
			ua.signalFlowLost()
		}
	}
}

func (ua *UA) setMapped(addr string) {
	ua.stunMu.Lock()
	ua.mapped = addr
	ua.stunMu.Unlock()
}

// The STUN messages of the keep-alive usage (RFC 5389 section 6).
const (
	stunBindingRequest  = 0x0001
	stunBindingSuccess  = 0x0101
	stunBindingError    = 0x0111
	stunXorMappedAddr   = 0x0020
	stunMagicCookie     = 0x2112A442
	stunHeaderLen       = 20
	stunRequests        = 7  // Rc
	stunLastWaitFactor  = 16 // Rm
	stunFamilyIPv4      = 1
	stunFamilyIPv6      = 2
	stunTransactionSize = 12
)

// stunAnswer is a Binding response: the address the server saw, or failed.
type stunAnswer struct {
	mapped string
	failed bool
}

// bind does one Binding transaction with the server. It fails when the
// server answers with an error or not at all, or when the address it sees
// this side at has changed (RFC 5626 section 4.4.2).
func (ua *UA) bind() error {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	c, err := ua.flow(ctx)
	cancel()
	if err != nil {
		return err
	}
	req := make([]byte, stunHeaderLen)
	binary.BigEndian.PutUint16(req, stunBindingRequest)
	binary.BigEndian.PutUint32(req[4:], stunMagicCookie)
	rand.Read(req[8:])
	answers := make(chan stunAnswer, 1)
	ua.stunMu.Lock()
	ua.stunID, ua.stunFrom, ua.stunAnswers = [stunTransactionSize]byte(req[8:]), c.raddr, answers
	ua.stunMu.Unlock()
	defer func() {
		ua.stunMu.Lock()
		ua.stunAnswers = nil
		ua.stunMu.Unlock()
	}()
	wait := stunRTO
	for sent := 1; ; sent++ {
		if err := c.write(req); err != nil {
			return err
		}
		if sent == stunRequests {
			wait = stunLastWaitFactor * stunRTO
		}
		select {
		case <-ua.closed:
			return errors.New("sip: closed")
		case a := <-answers:
			if a.failed {
				return errors.New("sip: the server refused a Binding Request")
			}
			ua.stunMu.Lock()
			before := ua.mapped
			ua.mapped = a.mapped
			ua.stunMu.Unlock()
			if before != "" && before != a.mapped {
				return errors.New("sip: the address the server sees has changed")
			}
			ua.kept.Store(true)
			return nil
		case <-time.After(wait):
		}
		if sent == stunRequests {
			return errors.New("sip: no answer to a Binding Request")
		}
		wait *= 2
	}
}

// stun takes a datagram that begins like a STUN message (RFC 5626 section
// 8): a Binding Request, which is answered, or the answer to the one that
// is waiting.
func (ua *UA) stun(b []byte, from *net.UDPAddr) {
	if len(b) < stunHeaderLen || binary.BigEndian.Uint32(b[4:]) != stunMagicCookie ||
		int(binary.BigEndian.Uint16(b[2:])) != len(b)-stunHeaderLen {
		return
	}
	if binary.BigEndian.Uint16(b) == stunBindingRequest {
		ua.udp.WriteToUDP(bound(b, from), from)
		return
	}
	ua.stunMu.Lock()
	answers := ua.stunAnswers
	match := answers != nil && bytes.Equal(b[8:stunHeaderLen], ua.stunID[:]) &&
		from.IP.Equal(ua.stunFrom.IP) && from.Port == ua.stunFrom.Port
	ua.stunMu.Unlock()
	if !match {
		return
	}
	var a stunAnswer
	switch binary.BigEndian.Uint16(b) {
	case stunBindingSuccess:
		if a.mapped = xorMappedAddress(b); a.mapped == "" {
			return
		}
	case stunBindingError:
		a.failed = true
	default:
		return
	}
	select {
	case answers <- a:
	default:
	}
}

// xorMappedAddress returns the XOR-MAPPED-ADDRESS attribute of a STUN
// message (RFC 5389 section 15.2), or "".
func xorMappedAddress(b []byte) string {
	for attrs := b[stunHeaderLen:]; len(attrs) >= 4; {
		kind, n := binary.BigEndian.Uint16(attrs), int(binary.BigEndian.Uint16(attrs[2:]))
		if 4+n > len(attrs) {
			return ""
		}
		if v := attrs[4 : 4+n]; kind == stunXorMappedAddr && n >= 8 {
			port := binary.BigEndian.Uint16(v[2:]) ^ (stunMagicCookie >> 16)
			var size int
			switch v[1] {
			case stunFamilyIPv4:
				size = net.IPv4len
			case stunFamilyIPv6:
				size = net.IPv6len
			}
			if size == 0 || n != 4+size {
				return ""
			}
			ip := make(net.IP, size)
			for i := range ip {
				ip[i] = v[4+i] ^ b[4+i] // the cookie, then the transaction ID
			}
			return net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
		}
		attrs = attrs[min(len(attrs), 4+(n+3)&^3):]
	}
	return ""
}

// bound returns the success response to a Binding Request: the address the
// request came from, as XOR-MAPPED-ADDRESS.
func bound(req []byte, from *net.UDPAddr) []byte {
	ip, family := from.IP.To4(), byte(stunFamilyIPv4)
	if ip == nil {
		ip, family = from.IP.To16(), stunFamilyIPv6
	}
	resp := make([]byte, stunHeaderLen+8+len(ip))
	binary.BigEndian.PutUint16(resp, stunBindingSuccess)
	binary.BigEndian.PutUint16(resp[2:], uint16(8+len(ip)))
	copy(resp[4:], req[4:stunHeaderLen])
	attr := resp[stunHeaderLen:]
	binary.BigEndian.PutUint16(attr, stunXorMappedAddr)
	binary.BigEndian.PutUint16(attr[2:], uint16(4+len(ip)))
	attr[5] = family
	binary.BigEndian.PutUint16(attr[6:], uint16(from.Port)^(stunMagicCookie>>16))
	for i, b := range ip {
		attr[8+i] = b ^ resp[4+i]
	}
	return resp
}
