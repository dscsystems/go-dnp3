// Package channel provides the physical layer beneath a DNP3 session: the
// thing that produces a byte stream and reproduces it after a failure.
//
// Every transport DNP3 runs over — TCP, TLS, UDP, serial, or an in-process
// pipe — reduces to the same contract: hand me a connection, and hand me
// another one when this breaks. Keeping that behind one small interface is
// what lets the session layer be written once.
package channel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"
)

// Channel produces connections for a session.
//
// Connect blocks until a connection is available or the context is done. A
// session calls it again after every disconnection, so implementations own
// their own reconnect timing.
type Channel interface {
	Connect(ctx context.Context) (io.ReadWriteCloser, error)
	Close() error
	String() string
}

// ErrClosed means the channel has been shut down and will produce no more
// connections.
var ErrClosed = errors.New("channel: closed")

// ErrNoPeer is returned by a write on a UDP channel that has no configured
// remote address and has not yet heard from anyone.
var ErrNoPeer = errors.New("channel: no UDP peer known yet")

// Retry describes how long to wait between connection attempts.
//
// The jitter matters more than it looks. A substation that loses a switch
// brings every master's connection down at the same instant; without jitter
// they all retry in lockstep and keep colliding, turning one outage into a
// self-sustaining thundering herd.
type Retry struct {
	// Min is the first delay. Zero or less means connect once, no retry.
	Min time.Duration
	// Max caps the delay. Zero or less caps it at DefaultRetry's maximum,
	// since an uncapped exponential soon waits longer than anyone means.
	Max time.Duration
	// Factor multiplies the delay after each failed attempt. Below 1 it is
	// taken as 1: a constant delay, never a shrinking one.
	Factor float64
	// Jitter is the fraction of the delay to randomise, from 0 to 1.
	Jitter float64
}

// DefaultRetry backs off from half a second to a minute.
var DefaultRetry = Retry{
	Min:    500 * time.Millisecond,
	Max:    60 * time.Second,
	Factor: 2,
	Jitter: 0.2,
}

// NoRetry connects once and gives up, which is what tests and one-shot tools
// want.
var NoRetry = Retry{Min: 0, Max: 0, Factor: 1}

// delay returns the wait before attempt n, counting from zero.
func (r Retry) delay(n int) time.Duration {
	if r.Min <= 0 {
		return 0
	}
	ceiling := r.Max
	if ceiling <= 0 {
		ceiling = DefaultRetry.Max
	}
	ceiling = max(ceiling, r.Min)
	factor := max(r.Factor, 1)
	d := float64(r.Min)
	for range n {
		d *= factor
		if d >= float64(ceiling) {
			d = float64(ceiling)
			break
		}
	}
	if r.Jitter > 0 {
		// Symmetric jitter: the delay is scaled by 1±Jitter.
		d *= 1 + r.Jitter*(2*rand.Float64()-1)
	}
	return time.Duration(d)
}

// sleep waits for the backoff delay or the context, whichever comes first.
func (r Retry) sleep(ctx context.Context, attempt int) error {
	d := r.delay(attempt)
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---------- TCP client ----------

type tcpClient struct {
	addr    string
	retry   Retry
	dialer  net.Dialer
	attempt int

	mu     sync.Mutex
	closed bool
	sec    secHolder
}

// TCPClient returns a channel that dials addr, retrying with backoff.
func TCPClient(addr string, retry Retry) Channel {
	return &tcpClient{
		addr:   addr,
		retry:  retry,
		dialer: net.Dialer{Timeout: 10 * time.Second},
	}
}

func (c *tcpClient) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	for {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return nil, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		conn, err := c.dialer.DialContext(ctx, "tcp", c.addr)
		if err == nil {
			c.attempt = 0
			return closeIfClosed(&c.mu, &c.closed, conn)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.sec.dialFailed(c.addr, c.attempt, err)
		if c.retry.Min <= 0 {
			return nil, err
		}

		if serr := c.retry.sleep(ctx, c.attempt); serr != nil {
			return nil, serr
		}
		c.attempt++
	}
}

// closeIfClosed hands back a connection that was established while the
// channel was open, or closes it and reports ErrClosed if the channel was
// closed while the connection was being made. A dial can take seconds, and a
// connection made for a channel nobody is using any more has nobody to close
// it.
func closeIfClosed[C io.Closer](mu *sync.Mutex, closed *bool, conn C) (C, error) {
	mu.Lock()
	defer mu.Unlock()
	if *closed {
		_ = conn.Close()
		var zero C
		return zero, ErrClosed
	}
	return conn, nil
}

func (c *tcpClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *tcpClient) String() string { return "tcp-client " + c.addr }

// ---------- TCP server ----------

type tcpServer struct {
	addr string
	opts ServerOptions

	mu       sync.Mutex
	listener *net.TCPListener
	closed   bool
	busy     busyRejecter
	sec      secHolder
}

// BusyPolicy says what a server channel, which serves one connection at a
// time, does with a connection that arrives while it is serving another.
type BusyPolicy uint8

const (
	// BusyBacklog leaves the new connection in the listener's backlog until
	// the current one ends. The peer sees its connection succeed and then
	// hears nothing. This is the default.
	BusyBacklog BusyPolicy = iota
	// BusyReject accepts the new connection and closes it at once, so the
	// peer learns straight away that the outstation is serving someone else
	// instead of waiting on a connection that will not be answered.
	BusyReject
)

// ServerOptions tunes a TCP server channel.
type ServerOptions struct {
	// Busy says what to do with a connection that arrives while one is being
	// served.
	Busy BusyPolicy
}

// TCPServer returns a channel that accepts inbound connections on addr,
// serving one at a time.
//
// An outstation that accepts one master at a time is the common field
// configuration; serving several concurrently needs a session per connection,
// which belongs above this layer.
func TCPServer(addr string) Channel {
	return &tcpServer{addr: addr}
}

// TCPServerWithOptions is [TCPServer] with its behaviour tuned by opts.
func TCPServerWithOptions(addr string, opts ServerOptions) Channel {
	return &tcpServer{addr: addr, opts: opts}
}

// Addr returns the address the listener bound to, which is how a test that
// asked for port 0 finds out what it got.
func (s *tcpServer) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *tcpServer) listen() (*net.TCPListener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.listener != nil {
		return s.listener, nil
	}
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		return nil, err
	}
	tl, ok := l.(*net.TCPListener)
	if !ok {
		_ = l.Close()
		return nil, fmt.Errorf("channel: expected a TCP listener for %q", s.addr)
	}
	s.listener = tl
	return tl, nil
}

func (s *tcpServer) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	l, err := s.listen()
	if err != nil {
		return nil, err
	}
	// The rejecter for the previous connection, if any, must stop accepting
	// before this accept starts: two accepts at once would race for the
	// next connection.
	s.busy.stop()
	var conn net.Conn
	for {
		conn, err = acceptContext(ctx, l, s.sec.acceptFailed)
		if err != nil {
			return nil, err
		}
		if s.sec.admit(conn) {
			break
		}
	}
	if s.opts.Busy == BusyReject {
		return s.busy.start(l, conn, &s.sec), nil
	}
	return conn, nil
}

// acceptContext accepts one connection, giving up when the context ends or
// the listener is closed.
//
// Any other accept error is the listener's trouble rather than the caller's —
// a stale deadline, a process out of file descriptors, a connection reset
// before it could be accepted — and it passes. A server channel has no retry
// policy, and the sessions treat a connect error as fatal, so returning one
// would end an outstation for good over a moment's trouble. It waits and
// accepts again instead, backing off as net/http's server does.
//
// onErr, when not nil, is told about each error it rides out.
func acceptContext(ctx context.Context, l *net.TCPListener, onErr func(error)) (net.Conn, error) {
	var backoff time.Duration
	for {
		conn, err := acceptOnce(ctx, l)
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
		if errors.Is(err, net.ErrClosed) {
			return nil, ErrClosed
		}
		if onErr != nil {
			onErr(err)
		}
		backoff = min(max(2*backoff, acceptMinBackoff), acceptMaxBackoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// The bounds of the wait between failed accepts.
const (
	acceptMinBackoff = 5 * time.Millisecond
	acceptMaxBackoff = time.Second
)

// acceptOnce makes one accept, interruptible by the context.
//
// The interruption is a deadline rather than a close. Closing the listener
// would work once and then leave the channel permanently unable to accept —
// a session whose connect was cancelled could never come back, which is
// exactly what a reconnect is.
func acceptOnce(ctx context.Context, l *net.TCPListener) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			_ = l.SetDeadline(time.Now())
		case <-done:
		}
	}()

	conn, err := l.Accept()
	// Stop the watchdog, and wait for it, before clearing the deadline so the
	// next accept is not immediately stale. Clearing first would race a
	// cancellation landing just after Accept returned: the watchdog's
	// deadline would outlive the clear and fail the next accept outright.
	close(done)
	<-exited
	_ = l.SetDeadline(time.Time{})

	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}

	// A connection that arrived while the caller was giving up. Cancellation
	// and the handshake race each other, and the deadline that interrupts an
	// accept is set by another goroutine, so there is a window in which both
	// happen.
	//
	// Handing it back would give it to a caller that has stopped waiting for
	// it and will not close it, leaving a peer that believes it is connected
	// talking to nothing — which on a listener serving one session at a time
	// is a device that never gets a second chance to be accepted.
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = conn.Close()
		return nil, ctxErr
	}
	return conn, nil
}

func (s *tcpServer) Close() error {
	s.mu.Lock()
	s.closed = true
	var err error
	if s.listener != nil {
		err = s.listener.Close()
	}
	s.mu.Unlock()
	s.busy.stop()
	return err
}

func (s *tcpServer) String() string { return "tcp-server " + s.addr }

// TCPServerAddr returns the bound address of a channel created by
// [TCPServer], or nil if it has not bound yet.
func TCPServerAddr(c Channel) net.Addr {
	if s, ok := c.(*tcpServer); ok {
		return s.Addr()
	}
	return nil
}

// ---------- In-process pipe ----------

// Pipe returns two channels connected to each other in memory.
//
// This is what every integration test runs over, and what the terminal
// explorer's demo mode uses: a full master and outstation talking to each
// other through the real link, transport and application layers, with no
// socket and no hardware.
func Pipe() (a, b Channel) {
	p := &pipePair{done: make(chan struct{})}
	return &pipeEnd{pair: p, side: 0}, &pipeEnd{pair: p, side: 1}
}

type pipePair struct {
	mu      sync.Mutex
	pending [2]io.ReadWriteCloser
	claimed [2]bool

	once sync.Once
	done chan struct{}
}

// claim hands out one end of a connected pair.
//
// The first side to ask creates the pair and parks the other end for its peer;
// the second side collects it, and the slot resets for the next reconnect. A
// side that asks twice without its peer having collected — which is what a
// reconnect looks like when only one end dropped — gets a fresh pair, and the
// stale one is closed so the peer sees the disconnection rather than talking
// into an abandoned pipe.
func (p *pipePair) claim(side int) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	select {
	case <-p.done:
		return nil, ErrClosed
	default:
	}

	if p.pending[0] == nil || p.claimed[side] {
		p.discardLocked()
		x, y := net.Pipe()
		p.pending = [2]io.ReadWriteCloser{x, y}
		p.claimed = [2]bool{}
	}

	c := p.pending[side]
	p.claimed[side] = true
	if p.claimed[0] && p.claimed[1] {
		p.pending = [2]io.ReadWriteCloser{}
		p.claimed = [2]bool{}
	}
	return c, nil
}

// discardLocked closes any unclaimed ends. The caller holds the lock.
func (p *pipePair) discardLocked() {
	for i, c := range p.pending {
		if c != nil {
			_ = c.Close()
			p.pending[i] = nil
		}
	}
}

type pipeEnd struct {
	pair *pipePair
	side int
}

func (e *pipeEnd) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return e.pair.claim(e.side)
}

func (e *pipeEnd) Close() error {
	e.pair.once.Do(func() {
		close(e.pair.done)
		e.pair.mu.Lock()
		e.pair.discardLocked()
		e.pair.mu.Unlock()
	})
	return nil
}

func (e *pipeEnd) String() string { return fmt.Sprintf("pipe-%d", e.side) }
