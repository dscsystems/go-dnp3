package channel

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dscsystems/go-dnp3/secevent"
)

// UDP is a legal DNP3 transport, and a genuinely awkward one.
//
// The stack above expects a stream: the link layer resynchronises on a
// delimiter, and the transport function reassembles fragments across frames.
// UDP delivers datagrams that may be dropped, duplicated or reordered, and
// none of those layers were designed to repair that — the link layer's frame
// count bit assumes an ordered channel.
//
// So this presents a datagram socket as a stream, keeping each datagram whole
// in both directions: one read out of a datagram may span several link frames,
// and the frames of one application fragment leave as a single datagram. What
// it cannot do is hide loss: a dropped datagram is a dropped fragment. A
// message has to fit in one datagram, so use UDP where the network is reliable
// and the messages are small, and prefer TCP everywhere else.

// UDPConfig describes a UDP endpoint.
type UDPConfig struct {
	// LocalAddr is the address to bind. Empty binds an ephemeral port on all
	// interfaces, which is what a master normally wants.
	LocalAddr string
	// RemoteAddr is where to send. Empty means reply to wherever the last
	// datagram came from, which is what an outstation normally wants: a master
	// that comes back on a new source port is answered there. Each new sender
	// is put to the session's security policy, if it has one, before it is
	// served. The channel has one peer at a time, so masters whose requests
	// overlap need a channel each.
	RemoteAddr string

	// PinPeer drops datagrams from anyone but the peer: RemoteAddr when it is
	// set, otherwise whoever wrote first. Without it a datagram socket takes
	// requests from any host that can reach the port, unless the security
	// policy refuses it. With RemoteAddr set the replies still go there, so
	// such a host operates the outstation without seeing an answer; without
	// it the replies, unsolicited responses included, follow the last sender.
	// A master that changes its source port is locked out while this is set.
	PinPeer bool
}

// UDPChannel returns a channel over a UDP socket.
func UDPChannel(cfg UDPConfig) Channel {
	return &udpChannel{cfg: cfg}
}

type udpChannel struct {
	cfg UDPConfig

	mu     sync.Mutex
	conn   *net.UDPConn
	remote *net.UDPAddr
	closed bool

	// rmu is held while the socket is being read, so that closing a
	// connection can wait for its reader to leave.
	rmu sync.Mutex

	// foreign counts datagrams that came from someone other than the peer,
	// and dropped those PinPeer refused.
	foreign, dropped atomic.Uint64

	sec secHolder
}

func (c *udpChannel) Addr() net.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	return c.conn.LocalAddr()
}

func (c *udpChannel) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn != nil {
		// A datagram socket has no connection to re-establish, so a
		// reconnecting session gets the same socket back.
		return &udpConn{ch: c}, nil
	}

	local := c.cfg.LocalAddr
	if local == "" {
		local = ":0"
	}
	laddr, err := net.ResolveUDPAddr("udp", local)
	if err != nil {
		return nil, fmt.Errorf("channel: resolving %q: %w", local, err)
	}

	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		return nil, err
	}
	c.conn = conn

	if c.cfg.RemoteAddr != "" {
		raddr, err := net.ResolveUDPAddr("udp", c.cfg.RemoteAddr)
		if err != nil {
			_ = conn.Close()
			c.conn = nil
			return nil, fmt.Errorf("channel: resolving %q: %w", c.cfg.RemoteAddr, err)
		}
		c.remote = raddr
	}
	return &udpConn{ch: c}, nil
}

func (c *udpChannel) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		return err
	}
	return nil
}

func (c *udpChannel) String() string {
	if c.cfg.RemoteAddr != "" {
		return "udp " + c.cfg.LocalAddr + "→" + c.cfg.RemoteAddr
	}
	return "udp " + c.cfg.LocalAddr
}

// maxDatagram is the most a UDP datagram can carry.
const maxDatagram = 65507

// udpConn presents the datagram socket as a stream.
//
// A datagram is a message, so the two directions keep it whole. On the way in
// a datagram is read entire and handed out in as many Reads as the caller's
// buffer needs: reading straight into a caller's buffer sized for one link
// frame would throw away the rest of a datagram carrying several. On the way
// out, the frames of one message are gathered and sent as one datagram — see
// BeginMessage.
type udpConn struct {
	ch *udpChannel

	// rbuf holds the datagram being read out, and pending what is left of it.
	rbuf    []byte
	pending []byte

	closed atomic.Bool

	// check, when set, decides whether a peer this connection is about to
	// learn may be served; refused remembers the ones it turned away, so a
	// refused peer costs one check rather than one per datagram.
	check   func(netip.AddrPort) bool
	refused map[netip.AddrPort]bool

	// wbuf gathers the frames of a message between BeginMessage and
	// EndMessage.
	wmu      sync.Mutex
	wbuf     []byte
	batching bool
}

func (u *udpConn) Read(p []byte) (int, error) {
	for len(u.pending) == 0 {
		u.ch.mu.Lock()
		conn := u.ch.conn
		u.ch.mu.Unlock()
		if conn == nil {
			return 0, ErrClosed
		}
		if u.rbuf == nil {
			u.rbuf = make([]byte, maxDatagram)
		}

		n, addr, err := u.receive(conn)
		if err != nil {
			if u.closed.Load() {
				return 0, ErrClosed
			}
			return 0, err
		}

		if !u.accept(addr, n == 0) {
			u.ch.dropped.Add(1)
			continue
		}

		u.pending = u.rbuf[:n] // an empty datagram loops round for the next
	}

	n := copy(p, u.pending)
	u.pending = u.pending[n:]
	return n, nil
}

// accept decides whether a datagram from addr is delivered, and makes addr the
// peer when there is none yet or when the channel follows its senders. An
// empty datagram carries no request, so it never changes the peer.
func (u *udpConn) accept(addr *net.UDPAddr, empty bool) bool {
	c := u.ch
	c.mu.Lock()
	peer := c.remote
	c.mu.Unlock()
	if peer != nil && sameUDPAddr(addr, peer) {
		return true
	}

	follows := c.cfg.RemoteAddr == "" && !c.cfg.PinPeer
	if !empty && (peer == nil || follows) {
		if !u.admitPeer(unmap(addr.AddrPort())) {
			return false
		}
		c.mu.Lock()
		c.remote = addr
		c.mu.Unlock()
		if peer != nil {
			c.foreign.Add(1)
			c.foreignSource(addr, peer, secevent.Observed, "delivered, and replies now go there")
		}
		return true
	}
	if peer == nil {
		return true // empty, from nobody in particular: there is nothing to deliver
	}

	c.foreign.Add(1)
	if c.cfg.PinPeer {
		c.foreignSource(addr, peer, secevent.Blocked, "dropped")
		return false
	}
	c.foreignSource(addr, peer, secevent.Observed, "delivered")
	return true
}

// SetPeerCheck installs a check run on each peer this connection learns from
// the datagrams it receives, before anything from that peer is delivered. A session's
// security policy uses it to apply its allowlist and MAC pinning to a peer
// it could not know when the connection opened. It is called on the reading
// goroutine.
func (u *udpConn) SetPeerCheck(check func(netip.AddrPort) bool) { u.check = check }

// admitPeer runs the peer check, remembering refusals.
func (u *udpConn) admitPeer(ap netip.AddrPort) bool {
	if u.check == nil {
		return true
	}
	if u.refused[ap] {
		return false
	}
	if u.check(ap) {
		return true
	}
	if u.refused == nil || len(u.refused) >= 256 {
		u.refused = map[netip.AddrPort]bool{}
	}
	u.refused[ap] = true
	return false
}

// sameUDPAddr compares two UDP addresses by IP and port, treating an
// IPv4-mapped IPv6 address as the IPv4 address it carries.
func sameUDPAddr(a, b *net.UDPAddr) bool {
	return a.Port == b.Port && a.IP.Equal(b.IP)
}

// BeginMessage starts gathering writes into one datagram. A message is one
// application fragment, which over UDP has to arrive in a single datagram
// however many link frames it takes; the stack brackets the frames of a
// fragment with BeginMessage and EndMessage. Writes outside a message go out
// as datagrams of their own, which is right for a link-layer acknowledgement.
func (u *udpConn) BeginMessage() {
	u.wmu.Lock()
	defer u.wmu.Unlock()
	u.batching = true
	u.wbuf = u.wbuf[:0]
}

// EndMessage sends what BeginMessage gathered as one datagram.
func (u *udpConn) EndMessage() error {
	u.wmu.Lock()
	defer u.wmu.Unlock()
	u.batching = false
	if len(u.wbuf) == 0 {
		return nil
	}
	_, err := u.send(u.wbuf)
	u.wbuf = u.wbuf[:0]
	return err
}

func (u *udpConn) Write(p []byte) (int, error) {
	u.wmu.Lock()
	defer u.wmu.Unlock()

	if u.batching {
		if len(u.wbuf)+len(p) > maxDatagram {
			return 0, fmt.Errorf("channel: a UDP message exceeds one datagram (%d octets)", maxDatagram)
		}
		u.wbuf = append(u.wbuf, p...)
		return len(p), nil
	}
	return u.send(p)
}

// send transmits p as one datagram to the peer.
func (u *udpConn) send(p []byte) (int, error) {
	u.ch.mu.Lock()
	conn, remote := u.ch.conn, u.ch.remote
	u.ch.mu.Unlock()

	if conn == nil {
		return 0, ErrClosed
	}
	if remote == nil {
		// Nothing has been heard from yet, so there is nowhere to send. This
		// is normal for an outstation that has not been polled.
		return 0, ErrNoPeer
	}
	return conn.WriteToUDP(p, remote)
}

// Close ends a Read in progress and fails later ones. It does not close the
// socket: the channel owns it, and a session reconnecting must find it still
// there. A reader left running would swallow datagrams meant for the next
// connection.
func (u *udpConn) Close() error {
	if u.closed.Swap(true) {
		return nil
	}
	u.ch.mu.Lock()
	conn := u.ch.conn
	u.ch.mu.Unlock()
	if conn == nil {
		return nil
	}
	// A deadline in the past wakes the reader; it is lifted again once the
	// reader has let go of the socket.
	if err := conn.SetReadDeadline(time.Unix(1, 0)); err != nil {
		return nil //nolint:nilerr // the socket is closed: nothing is reading it
	}
	u.ch.rmu.Lock()
	defer u.ch.rmu.Unlock()
	_ = conn.SetReadDeadline(time.Time{})
	return nil
}

// receive reads one datagram, unless the connection has been closed.
func (u *udpConn) receive(conn *net.UDPConn) (int, *net.UDPAddr, error) {
	u.ch.rmu.Lock()
	defer u.ch.rmu.Unlock()
	if u.closed.Load() {
		return 0, nil, ErrClosed
	}
	return conn.ReadFromUDP(u.rbuf)
}

// foreignSource reports a datagram from someone other than the peer.
func (c *udpChannel) foreignSource(from, peer *net.UDPAddr, action secevent.Action, what string) {
	if !c.sec.enabled() {
		return
	}
	c.sec.emit(secevent.Event{
		Kind: secevent.KindConnUDPForeignSource, Action: action,
		Peer:   secevent.PeerInfo{Network: "udp", RemoteAddr: unmap(from.AddrPort())},
		Detail: "datagram from " + from.String() + ", not the peer " + peer.String() + "; " + what,
	})
}

func unmap(ap netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}
