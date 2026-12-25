package sip

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The timer values of RFC 3261 section 17.
const (
	timerT1 = 500 * time.Millisecond
	timerT2 = 4 * time.Second

	dialTimeout = 10 * time.Second
	// otherTimeout is how long a connection to where a peer says it is may
	// take to open. A call waits for it, and the peer may be mistaken.
	otherTimeout = 4 * time.Second
)

// timerTimeout is how long a transaction waits for its end (timers B, F
// and H).
var timerTimeout = 64 * timerT1

// pingInterval is how often the peer is sent OPTIONS, which shows whether
// it is reachable and keeps the connection and address bindings on the way
// to it in use.
var pingInterval = 60 * time.Second

// conn is where a message came from and where its answer goes: a stream
// connection, or the UDP socket together with a remote address.
type conn struct {
	ua       *UA
	stream   net.Conn      // nil for UDP
	raddr    *net.UDPAddr  // UDP only
	outbound bool          // a stream this side opened to the server
	to       string        // where else this side opened the stream to
	done     chan struct{} // closed when a stream has ended
	wmu      sync.Mutex

	heard  atomic.Int64  // when a message last arrived, in nanoseconds
	pinged atomic.Bool   // a ping this side sent waits for its pong
	pong   chan struct{} // a pong arrived
	told   chan struct{} // the server told something else about keep-alives
	blanks int           // empty lines read that were not a pong
}

func (c *conn) write(b []byte) error {
	if c.stream == nil {
		_, err := c.ua.udp.WriteToUDP(b, c.raddr)
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.stream.SetWriteDeadline(time.Now().Add(dialTimeout))
	_, err := c.stream.Write(b)
	if err != nil {
		c.stream.Close() // a part may have gone: nothing can follow it
	}
	return err
}

func (c *conn) reliable() bool { return c.stream != nil }

// remote returns the address c's messages come from.
func (c *conn) remote() (net.IP, int) {
	if c.stream == nil {
		return c.raddr.IP, c.raddr.Port
	}
	if a, ok := c.stream.RemoteAddr().(*net.TCPAddr); ok {
		return a.IP, a.Port
	}
	return nil, 0
}

func (c *conn) remoteIP() net.IP {
	ip, _ := c.remote()
	return ip
}

// localAddr returns the address this side is reached at over c, for the Via
// and Contact headers.
func (c *conn) localAddr() (host string, port int) {
	if c.stream != nil {
		a := c.stream.LocalAddr().(*net.TCPAddr)
		// The connection may be gone when the peer has something to send. A
		// registered side is reached over the one it registered on.
		if c.ua.listenPort != 0 && (!c.outbound || !c.ua.cfg.Register) {
			return hostString(a.IP), c.ua.listenPort
		}
		return hostString(a.IP), a.Port
	}
	port = c.ua.udp.LocalAddr().(*net.UDPAddr).Port
	// The socket is bound to every address; ask the routing table which one
	// reaches the peer.
	if probe, err := net.DialUDP("udp", nil, c.raddr); err == nil {
		defer probe.Close()
		return hostString(probe.LocalAddr().(*net.UDPAddr).IP), port
	}
	return "0.0.0.0", port
}

func hostString(ip net.IP) string {
	if ip.To4() == nil {
		return "[" + ip.String() + "]"
	}
	return ip.String()
}

// lookupSRV finds the SRV records of a service, in the order to try them.
var lookupSRV = net.DefaultResolver.LookupSRV

// resolve finds the addresses of the server, in the order to try them.
func (ua *UA) resolve(ctx context.Context) []string { return ua.lookup(ctx, ua.cfg.Server) }

// lookup finds the addresses of a host, in the order to try them: the port
// that is given with it, else those of the SRV records, else the default
// port (RFC 3263 section 4.2).
func (ua *UA) lookup(ctx context.Context, host string) []string {
	if host, port, err := net.SplitHostPort(host); err == nil {
		return []string{net.JoinHostPort(host, port)}
	}
	host = strings.Trim(host, "[]")
	if net.ParseIP(host) == nil {
		service, proto := "sip", "tcp"
		switch ua.cfg.Transport {
		case "udp":
			proto = "udp"
		case "tls":
			service = "sips"
		}
		if _, srvs, err := lookupSRV(ctx, service, proto, host); err == nil && len(srvs) > 0 {
			addrs := make([]string, len(srvs))
			for i, srv := range srvs {
				addrs[i] = net.JoinHostPort(strings.TrimSuffix(srv.Target, "."), strconv.Itoa(int(srv.Port)))
			}
			return addrs
		}
	}
	port := "5060"
	if ua.cfg.Transport == "tls" {
		port = "5061"
	}
	return []string{net.JoinHostPort(host, port)}
}

func (ua *UA) serverHost() string {
	if host, _, err := net.SplitHostPort(ua.cfg.Server); err == nil {
		return host
	}
	return ua.cfg.Server
}

// flow returns the connection that requests to the server are sent over,
// opening it if there is none.
func (ua *UA) flow(ctx context.Context) (*conn, error) {
	ua.flowMu.Lock()
	defer ua.flowMu.Unlock()
	if ua.out != nil {
		return ua.out, nil
	}
	addrs := ua.resolve(ctx)
	if ua.cfg.Transport == "udp" {
		// The address after the ones that went without an answer (RFC 3263
		// section 4.3). Not cached: a later call resolves again, so an
		// address change is picked up.
		raddr, err := net.ResolveUDPAddr("udp", addrs[int(ua.unanswered.Load()%uint32(len(addrs)))])
		if err != nil {
			return nil, err
		}
		return &conn{ua: ua, raddr: raddr}, nil
	}
	// The first address that takes the connection (RFC 3263 section 4.3).
	var stream net.Conn
	var addr string
	var err error
	for _, addr = range addrs {
		if stream, err = ua.dial(ctx, ua.serverName(), addr); err == nil {
			break
		}
		err = fmt.Errorf("sip: connect to %s: %w", addr, err)
		if ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	c := &conn{ua: ua, stream: stream, outbound: true, done: make(chan struct{}), pong: make(chan struct{}, 1), told: make(chan struct{}, 1)}
	ua.out = c
	ua.wg.Add(3)
	go ua.readStream(c)
	go ua.closeWithUA(c)
	go ua.keepStream(c)
	ua.log.Info("connected", "server", addr, "transport", ua.cfg.Transport)
	return c, nil
}

// serverName returns the name the server's certificate is to have.
func (ua *UA) serverName() string {
	if ua.cfg.TLS != nil && ua.cfg.TLS.ServerName != "" {
		return ua.cfg.TLS.ServerName
	}
	return ua.serverHost()
}

// dial opens a stream connection to addr, whose certificate is to have name.
func (ua *UA) dial(ctx context.Context, name, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	d := &net.Dialer{}
	if ua.cfg.Transport != "tls" {
		return d.DialContext(ctx, "tcp", addr)
	}
	cfg := ua.cfg.TLS.Clone()
	if cfg == nil {
		cfg = &tls.Config{}
	}
	cfg.ServerName = name
	return (&tls.Dialer{NetDialer: d, Config: cfg}).DialContext(ctx, "tcp", addr)
}

// open returns a stream connection to addr that is not the one to the server,
// opening it if there is none.
func (ua *UA) open(ctx context.Context, name, addr string) (*conn, error) {
	to := name + " " + addr
	ua.acceptedMu.Lock()
	i := slices.IndexFunc(ua.accepted, func(o *conn) bool { return o.to == to && !isClosed(o.done) })
	if i >= 0 {
		defer ua.acceptedMu.Unlock()
		return ua.accepted[i], nil
	}
	ua.acceptedMu.Unlock()
	stream, err := ua.dial(ctx, name, addr)
	if err != nil {
		return nil, err
	}
	c := &conn{ua: ua, stream: stream, to: to, done: make(chan struct{})}
	ua.take(c)
	return c, nil
}

// reach returns the connection to where uri says requests go. It is over the
// transport of the trunk, whatever uri names: there is no other here. flow is
// the connection to the server, or nil. An address that means something only
// in the network or on the host of who names it, which is at named, is not
// taken: here it leads nowhere, or to somebody else.
func (ua *UA) reach(ctx context.Context, uri URI, named net.IP, flow *conn) (*conn, error) {
	ctx, cancel := context.WithTimeout(ctx, otherTimeout)
	defer cancel()
	host := uri.Host
	if uri.Port != 0 {
		host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(uri.Port))
	}
	if uri.Host == "" {
		return nil, fmt.Errorf("sip: %s names no host", uri)
	}
	err := fmt.Errorf("sip: %s has no address", host)
	for _, addr := range ua.lookup(ctx, host) {
		var a *net.UDPAddr // of a stream too: an address and a port
		if a, err = net.ResolveUDPAddr("udp", addr); err != nil {
			continue
		}
		if flow != nil {
			ip, port := flow.remote()
			if ip.Equal(a.IP) && port == a.Port {
				return flow, nil
			}
		}
		if scope(a.IP) < scope(named) {
			err = fmt.Errorf("sip: %s is an address of the peer's own", a.IP)
			continue
		}
		if ua.cfg.Transport == "udp" {
			return &conn{ua: ua, raddr: a}, nil
		}
		var c *conn
		if c, err = ua.open(ctx, strings.Trim(uri.Host, "[]"), a.String()); err == nil {
			return c, nil
		}
	}
	return nil, err
}

// shared is the address space between a provider and its customers (RFC 6598).
var shared = &net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// scope returns how far ip means the same: on its host, on its link, in its
// network or everywhere.
func scope(ip net.IP) int {
	switch {
	case ip.IsLoopback() || ip.IsUnspecified():
		return 0
	case ip.IsLinkLocalUnicast():
		return 1
	case ip.IsPrivate() || shared.Contains(ip):
		return 2
	}
	return 3
}

// readStream reads messages from a stream connection until it fails.
func (ua *UA) readStream(c *conn) {
	defer ua.wg.Done()
	r := bufio.NewReaderSize(c.stream, maxLineLen)
	for {
		m, err := Read(r, c.blank)
		if err != nil {
			ua.drop(c, err)
			close(c.done)
			return
		}
		c.heard.Store(time.Now().UnixNano())
		ua.receive(m, c)
	}
}

// drop closes a connection that no longer carries messages. If it is the
// one to the server, the next request opens another, and what the server
// told about keep-alives over it no longer holds.
func (ua *UA) drop(c *conn, reason error) {
	c.stream.Close()
	ua.flowMu.Lock()
	if ua.out == c {
		ua.out = nil
		ua.setKeeping(keeping{})
		ua.log.Info("connection closed", "reason", reason.Error())
		ua.signalFlowLost()
	}
	ua.flowMu.Unlock()
}

// closeWithUA closes the connection when the user agent closes.
func (ua *UA) closeWithUA(c *conn) {
	defer ua.wg.Done()
	select {
	case <-ua.closed:
		c.stream.Close()
	case <-c.done:
	}
}

func (ua *UA) readUDP() {
	defer ua.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, raddr, err := ua.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n <= 4 { // keep-alive
			continue
		}
		if buf[0] < 2 { // STUN; a SIP message never begins so (RFC 5626 section 8)
			ua.stun(buf[:n], raddr)
			continue
		}
		m, err := Parse(buf[:n])
		if err != nil {
			ua.log.Debug("dropped datagram", "from", raddr.String(), "reason", err.Error())
			continue
		}
		ua.receive(m, &conn{ua: ua, raddr: raddr})
	}
}

// maxAccepted is how many connections but the one to the server are kept. A
// peer keeps its connections open for as long as it likes (RFC 3261 section
// 18), so one more than that closes the one that was silent the longest.
const maxAccepted = 64

// admit takes a connection among those that are kept.
func (ua *UA) admit(c *conn) {
	ua.acceptedMu.Lock()
	defer ua.acceptedMu.Unlock()
	kept := ua.accepted[:0]
	var silent *conn
	for _, o := range ua.accepted {
		select {
		case <-o.done: // it has ended
			continue
		default:
		}
		kept = append(kept, o)
		if silent == nil || o.heard.Load() < silent.heard.Load() {
			silent = o
		}
	}
	if len(kept) >= maxAccepted {
		silent.stream.Close() // its reader ends it
	}
	ua.accepted = append(kept, c)
}

func (ua *UA) accept(l net.Listener) {
	defer ua.wg.Done()
	for {
		stream, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			ua.log.Warn("accepting a connection failed", "error", err.Error())
			select {
			case <-ua.closed:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		ua.take(&conn{ua: ua, stream: stream, done: make(chan struct{})})
	}
}

// take begins to read from a connection that is not the one to the server.
func (ua *UA) take(c *conn) {
	c.heard.Store(time.Now().UnixNano())
	ua.admit(c)
	ua.wg.Add(2)
	go ua.readStream(c)
	go ua.closeWithUA(c)
}

// listen opens the UDP socket or the stream listener.
func (ua *UA) listen() error {
	addr := ua.cfg.Listen
	if ua.cfg.Transport == "udp" {
		if addr == "" {
			addr = ":0"
		}
		laddr, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			return err
		}
		if ua.udp, err = net.ListenUDP("udp", laddr); err != nil {
			return err
		}
		ua.wg.Add(1)
		go ua.readUDP()
		return nil
	}
	if addr == "" {
		return nil
	}
	var l net.Listener
	var err error
	if ua.cfg.Transport == "tls" {
		if ua.cfg.ServerTLS == nil {
			return errors.New("sip: listening on TLS needs a certificate")
		}
		l, err = tls.Listen("tcp", addr, ua.cfg.ServerTLS)
	} else {
		l, err = net.Listen("tcp", addr)
	}
	if err != nil {
		return err
	}
	ua.listener = l
	ua.listenPort = l.Addr().(*net.TCPAddr).Port
	ua.wg.Add(1)
	go ua.accept(l)
	return nil
}
