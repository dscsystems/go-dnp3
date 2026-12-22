// Package stack couples the link and transport layers to a byte stream.
//
// A master and an outstation differ entirely at the application layer and
// barely at all below it: both frame fragments, both reassemble them, both
// answer link-layer requests. That shared plumbing lives here so neither
// session has to reimplement it, and so the two cannot drift apart.
//
// A Stack is not safe for concurrent use, and is deliberately not made so.
// Sessions call it only from their own goroutine; their read goroutine hands
// raw octets across a channel rather than calling in directly. Locking the
// stack instead would make it possible to interleave a send with the
// processing of an inbound frame, and the link state machines are not
// interleavable — a frame count bit advanced from two places is a lost or
// duplicated fragment.
package stack

import (
	"errors"
	"fmt"
	"io"

	"github.com/dscsystems/go-dnp3/internal/link"
	"github.com/dscsystems/go-dnp3/internal/transport"
)

// Config parameterises a stack.
type Config struct {
	// LocalAddr and RemoteAddr are the link addresses of the two stations.
	LocalAddr  uint16
	RemoteAddr uint16
	// IsMaster sets the direction bit and selects which side answers what.
	IsMaster bool
	// SelfAddress accepts the discovery destination for outstations only.
	SelfAddress bool
	// UseConfirms enables link-layer confirmation. Over TCP this is normally
	// off, since the transport already guarantees ordered delivery; over
	// serial it is normally on.
	UseConfirms bool
	// MaxRetries is how many times a confirmed frame is retransmitted.
	MaxRetries int
	// MaxRxFragment caps a reassembled application fragment.
	MaxRxFragment int
}

// Stack owns the link and transport state for one connection.
//
// It performs no I/O of its own and reads no clock: Send writes through a
// caller-supplied writer, Receive is fed octets the caller has already read,
// and link timeouts are reported by the caller through OnTimeout. That keeps
// the blocking, the goroutines and the timers in the session, where they can
// be cancelled.
type Stack struct {
	cfg Config

	parser *link.Parser
	pri    link.Primary
	sec    link.Secondary
	seg    transport.Segmenter
	reasm  *transport.Reassembler

	// awaiting is set while a confirmed frame is unacknowledged, and dest is
	// the address the fragment in flight is going to.
	awaiting bool
	dest     uint16

	// txFrame and txSeg are reused across sends so a steady poll loop does
	// not allocate. They are single-goroutine state, like everything else
	// here.
	txFrame []byte
	txSeg   []byte
	// rxFrame is a separate buffer for link-layer replies, so answering an
	// inbound frame cannot overwrite a fragment mid-transmission.
	rxFrame []byte

	// observe, when set, is told about frames dropped or otherwise worth
	// reporting; admit, when set, decides whether a primary frame may be
	// served, and reports a refusal itself. Both are nil unless security reporting is on.
	observe func(Observation)
	admit   func(link.Header) bool

	// linkStatus, when set, is told the source of each link status request.
	linkStatus func(source uint16)
}

// ObsKind says what an [Observation] is about.
type ObsKind uint8

// Observation kinds.
const (
	// ObsParser: the parser discarded input; Parser holds the deltas.
	ObsParser ObsKind = iota + 1
	// ObsForeignDest: a frame for another station.
	ObsForeignDest
	// ObsWrongDir: a frame whose DIR bit matches our own role.
	ObsWrongDir
	// ObsInvalidSource: a frame from an address no station may hold.
	ObsInvalidSource
	// ObsUnexpectedSource: a reply from a station we are not talking to.
	ObsUnexpectedSource
	// ObsSecondary: the secondary station noted something; Note says what.
	ObsSecondary
	// ObsTransport: reassembly discarded something; Discard says what.
	ObsTransport
	// ObsBroadcast: user data to a broadcast address.
	ObsBroadcast
	// ObsSelfAddress: a frame to the self address.
	ObsSelfAddress
)

// Observation is something the stack saw that security reporting may want.
type Observation struct {
	Kind    ObsKind
	Header  link.Header
	Note    link.Note
	Discard transport.DiscardReason
	Parser  link.Stats // deltas, for ObsParser
}

// SetObserver installs the security reporting hooks. Either may be nil.
func (s *Stack) SetObserver(observe func(Observation), admit func(link.Header) bool) {
	s.observe, s.admit = observe, admit
}

// OnLinkStatusRequest has fn called with the source address of each link status
// request the stack answers.
func (s *Stack) OnLinkStatusRequest(fn func(source uint16)) { s.linkStatus = fn }

// New returns a stack for one connection.
func New(cfg Config) *Stack {
	if cfg.MaxRxFragment <= 0 {
		cfg.MaxRxFragment = transport.DefaultMaxFragment
	}
	return &Stack{
		cfg:    cfg,
		parser: link.NewParser(),
		reasm:  transport.NewReassembler(cfg.MaxRxFragment),
		pri: link.Primary{
			LocalAddr:   cfg.LocalAddr,
			RemoteAddr:  cfg.RemoteAddr,
			IsMaster:    cfg.IsMaster,
			UseConfirms: cfg.UseConfirms,
			MaxRetries:  cfg.MaxRetries,
		},
		sec: link.Secondary{
			LocalAddr: cfg.LocalAddr,
			IsMaster:  cfg.IsMaster,
		},
		dest:    cfg.RemoteAddr,
		txFrame: make([]byte, 0, link.MaxFrameSize),
		txSeg:   make([]byte, 0, transport.MaxSegmentSize),
		rxFrame: make([]byte, 0, link.MaxFrameSize),
	}
}

// Reset clears all link and transport state, as when a connection is
// re-established. A fragment cannot span a connection and link state does not
// survive one.
func (s *Stack) Reset() {
	s.parser = link.NewParser()
	s.reasm.Reset()
	s.pri.Reset()
	s.sec.Reset()
	s.awaiting = false
	s.seg.Clear()
}

// Stats returns the link and transport counters.
func (s *Stack) Stats() (link.Stats, transport.Stats) {
	return s.parser.Stats(), s.reasm.Stats()
}

// Buffered reports how many received octets are held waiting to complete a
// link frame. Nonzero between reads means a frame has started and not yet
// finished arriving.
func (s *Stack) Buffered() int { return s.parser.Buffered() }

// Pending reports whether a confirmed frame is awaiting acknowledgement.
//
// A session arms its link timer while this is true and calls [Stack.OnTimeout]
// when it fires. With confirmations disabled it is never true.
func (s *Stack) Pending() bool { return s.awaiting }

// Busy reports whether a fragment is still being transmitted, either awaiting
// a confirmation or with segments still to send.
func (s *Stack) Busy() bool { return s.awaiting || s.seg.Pending() }

// Send begins transmitting an application fragment.
//
// With confirmations disabled every segment goes out immediately and the call
// completes the fragment. With them enabled only the first frame is sent;
// [Stack.Pending] then reports true until the peer acknowledges it, and the
// remaining segments follow as each acknowledgement arrives.
func (s *Stack) Send(w io.Writer, fragment []byte) error {
	return s.SendTo(w, s.cfg.RemoteAddr, fragment)
}

// SendTo frames a fragment addressed to a specific station, overriding the
// configured remote address.
//
// An outstation needs this: it must answer whichever master addressed it,
// which is not necessarily the one in its configuration, and a broadcast
// request must be answered to the real source rather than to the broadcast
// address it arrived on.
func (s *Stack) SendTo(w io.Writer, dest uint16, fragment []byte) error {
	if len(fragment) == 0 {
		return fmt.Errorf("stack: refusing to send an empty fragment")
	}
	if s.Busy() {
		return fmt.Errorf("stack: a fragment is already in flight")
	}

	s.dest = dest
	s.seg.Reset(fragment)
	return s.pump(w)
}

// messageWriter is implemented by a writer for a transport that carries a
// message as one unit, such as a UDP datagram. The stack brackets the frames
// of what it sends between BeginMessage and EndMessage so they travel
// together.
type messageWriter interface {
	BeginMessage()
	EndMessage() error
}

// pump sends segments until one needs acknowledging or the fragment is done.
// Everything one call sends is one message to a transport that has them.
func (s *Stack) pump(w io.Writer) (err error) {
	if mw, ok := w.(messageWriter); ok {
		mw.BeginMessage()
		defer func() {
			if eerr := mw.EndMessage(); err == nil {
				err = eerr
			}
		}()
	}
	return s.pumpFrames(w)
}

func (s *Stack) pumpFrames(w io.Writer) error {
	for s.seg.Pending() {
		if s.pri.DataFlowControl() {
			// The peer's last reply said its buffers are full: what is left
			// of this fragment stays queued rather than being sent through
			// that, or lost by consuming it here anyway. Sending resumes on
			// its own once some later reply clears DFC — drain calls pump
			// again after every ActionComplete, including the ACK to a
			// SendLinkStatusRequest probe, whose own gate deliberately lets
			// it go out while paused like this so there is something to
			// elicit that later reply in the first place.
			return nil
		}
		seg, ok := s.seg.Next(s.txSeg[:0])
		if !ok {
			break
		}
		s.txSeg = seg

		saved := s.pri.RemoteAddr
		s.pri.RemoteAddr = s.dest
		f, action, err := s.pri.Send(seg)
		s.pri.RemoteAddr = saved

		if err != nil {
			return fmt.Errorf("stack: link send: %w", err)
		}
		if action == link.ActionFailed {
			return fmt.Errorf("stack: link refused the segment")
		}
		if err := s.write(w, &s.txFrame, f); err != nil {
			return err
		}

		if action == link.ActionTransmit {
			// A confirmed frame: nothing more goes out until the peer answers.
			s.awaiting = true
			return nil
		}
	}
	s.awaiting = false
	return nil
}

// OnTimeout is called by the session when its link timer expires.
//
// It retransmits the unacknowledged frame, or gives up once the retry budget
// is spent. The returned bool reports whether the transmission failed for
// good, which the session surfaces as a failed request rather than a silent
// stall.
func (s *Stack) OnTimeout(w io.Writer) (failed bool, err error) {
	if !s.awaiting {
		return false, nil
	}

	f, action := s.pri.OnTimeout()
	switch action {
	case link.ActionTransmit:
		return false, s.write(w, &s.txFrame, f)
	case link.ActionFailed:
		s.awaiting = false
		s.seg.Clear()
		return true, nil
	default:
		// Nothing is in flight at the link layer, so there is nothing left to
		// wait for. Leaving awaiting set would refuse every later send.
		s.awaiting = false
		return false, nil
	}
}

// Received is what one completed fragment looks like.
type Received struct {
	// Fragment is a completed application fragment. It aliases the stack's
	// reassembly buffer and is valid only for the duration of the callback.
	Fragment []byte
	// Source is the link address the fragment came from.
	Source uint16
	// Dest is the link address it was sent to, which may be a broadcast
	// address. An outstation must answer a broadcast without echoing it.
	Dest uint16
	// Broadcast reports whether Dest was a broadcast address.
	Broadcast bool
}

// Receive feeds received octets, calling fn for each completed application
// fragment.
//
// Link-layer replies — acknowledgements, link status — are written to w as
// they are produced, and an acknowledgement of our own confirmed frame
// releases the next segment.
func (s *Stack) Receive(w io.Writer, data []byte, fn func(Received)) error {
	if s.observe != nil {
		before := s.parser.Stats()
		defer func() {
			after := s.parser.Stats()
			if after.BytesDiscarded != before.BytesDiscarded {
				s.observe(Observation{Kind: ObsParser, Parser: link.Stats{
					BytesDiscarded:  after.BytesDiscarded - before.BytesDiscarded,
					HeaderCRCErrors: after.HeaderCRCErrors - before.HeaderCRCErrors,
					BodyCRCErrors:   after.BodyCRCErrors - before.BodyCRCErrors,
					BadLength:       after.BadLength - before.BadLength,
				}})
			}
		}()
	}
	for len(data) > 0 {
		n, werr := s.parser.Write(data)
		data = data[n:]

		if err := s.drain(w, fn); err != nil {
			return err
		}
		if werr != nil && n == 0 {
			return fmt.Errorf("stack: %w", werr)
		}
	}
	return nil
}

func (s *Stack) drain(w io.Writer, fn func(Received)) error {
	for {
		f, err := s.parser.Next()
		if err != nil {
			// ErrNeedMore is the ordinary case: the buffered octets do not
			// yet make a frame, so there is nothing to do until more arrive.
			// It is matched explicitly rather than treating every error as
			// that one — Next resyncs past corruption itself and so returns
			// nothing else today, but a parser that grows a real error should
			// not have it silently become "carry on".
			if errors.Is(err, link.ErrNeedMore) {
				return nil
			}
			return fmt.Errorf("stack: decode: %w", err)
		}

		if !s.addressedToUs(f.Header.Dest) {
			s.note(ObsForeignDest, f.Header)
			continue
		}

		// DIR is 1 on everything a master transmits and 0 on everything an
		// outstation transmits, so a frame whose direction matches our own
		// role did not come from the other end of this link. Acting on it
		// would let a master process another master's primary frame, or an
		// outstation an outstation's.
		if f.Header.Control.Dir == s.cfg.IsMaster {
			s.note(ObsWrongDir, f.Header)
			continue
		}

		// The destination says the frame is ours to look at; the source says
		// whether it can have come from anywhere at all. An address no
		// station may hold cannot be a sender, and a reply goes back to
		// whatever source it was given — so answering one would put that
		// impossible address on the wire as a destination.
		//
		// This belongs here rather than in the parser: a frame like this is
		// exactly what an operator wants the decoder to show them, so it is
		// dropped where the protocol is acted on, not where it is read.
		if !link.IsValidSource(f.Header.Src) {
			s.note(ObsInvalidSource, f.Header)
			continue
		}

		if f.Header.Control.Prm {
			// Refused before the secondary station sees it, so a refused
			// station cannot reset the link state or move the frame count
			// bit for the one that is allowed.
			if s.admit != nil && !s.admit(f.Header) {
				continue
			}
			res := s.sec.OnFrame(f)
			if s.observe != nil && res.Note != link.NoteNone {
				s.observe(Observation{Kind: ObsSecondary, Header: f.Header, Note: res.Note})
			}
			if s.linkStatus != nil && res.Note == link.NoteRequestLinkStatus {
				s.linkStatus(f.Header.Src)
			}
			if res.Reply != nil {
				// A separate buffer from the transmit path: answering an
				// inbound frame must not disturb a fragment in flight.
				if err := s.write(w, &s.rxFrame, *res.Reply); err != nil {
					return err
				}
			}
			if res.Payload != nil {
				s.deliver(f, res.Payload, fn)
			}
			continue
		}

		// A secondary frame answers something we sent as primary, and must
		// come from the station we are actually exchanging with — s.dest,
		// the address the fragment in flight was sent to — or it could
		// complete or advance an exchange it has nothing to do with, forged
		// or merely misrouted from some other station on the line.
		if f.Header.Src != s.dest {
			// The one exception is discovery. A request sent to the self
			// address is answered from the station's own, so the first valid
			// reply names it: the exchange carries on with that address from
			// here, and anyone else's frame is refused as before. Without this
			// a link-confirmed exchange with an unknown outstation could never
			// be acknowledged, since the ACK comes from an address the primary
			// was not sent to.
			if s.dest != link.SelfAddress || !link.IsValidSource(f.Header.Src) {
				s.note(ObsUnexpectedSource, f.Header)
				continue
			}
			s.dest = f.Header.Src
		}

		next, action := s.pri.OnFrame(f)
		switch action {
		case link.ActionTransmit:
			if err := s.write(w, &s.txFrame, next); err != nil {
				return err
			}
		case link.ActionComplete:
			s.awaiting = false
			if err := s.pump(w); err != nil {
				return err
			}
		case link.ActionFailed:
			s.awaiting = false
			s.seg.Clear()
		}
	}
}

// deliver runs a segment through reassembly and reports any completed
// fragment.
func (s *Stack) deliver(f link.Frame, payload []byte, fn func(Received)) {
	res := s.reasm.Accept(payload)
	if s.observe != nil {
		if res.Discarded != transport.DiscardNone {
			s.observe(Observation{Kind: ObsTransport, Header: f.Header, Discard: res.Discarded})
		}
		if res.Complete() {
			switch {
			case link.IsBroadcast(f.Header.Dest):
				s.note(ObsBroadcast, f.Header)
			case f.Header.Dest == link.SelfAddress:
				s.note(ObsSelfAddress, f.Header)
			}
		}
	}
	if !res.Complete() {
		return
	}
	fn(Received{
		Fragment:  res.Fragment,
		Source:    f.Header.Src,
		Dest:      f.Header.Dest,
		Broadcast: link.IsBroadcast(f.Header.Dest),
	})
}

func (s *Stack) note(k ObsKind, h link.Header) {
	if s.observe != nil {
		s.observe(Observation{Kind: k, Header: h})
	}
}

// addressedToUs reports whether a frame is ours to process.
func (s *Stack) addressedToUs(dest uint16) bool {
	return dest == s.cfg.LocalAddr || link.IsBroadcast(dest) || (s.cfg.SelfAddress && !s.cfg.IsMaster && dest == link.SelfAddress)
}

// write encodes a frame into buf and sends it.
func (s *Stack) write(w io.Writer, buf *[]byte, f link.Frame) error {
	out, err := link.Encode((*buf)[:0], f.Header, f.Payload)
	if err != nil {
		return err
	}
	*buf = out
	_, err = w.Write(out)
	return err
}

// SendLinkStatusRequest sends a keep-alive.
//
// An idle TCP connection tells you nothing: a peer that has gone away, or a
// firewall that has quietly dropped the flow, looks exactly like a peer with
// nothing to report. Asking for link status is how a session finds out before
// the next poll is due.
func (s *Stack) SendLinkStatusRequest(w io.Writer) error {
	return s.SendLinkStatusRequestTo(w, s.cfg.RemoteAddr)
}

// SendLinkStatusRequestTo is [Stack.SendLinkStatusRequest] to a station other
// than the configured one.
func (s *Stack) SendLinkStatusRequestTo(w io.Writer, dest uint16) error {
	if s.awaiting {
		return nil // a confirmed frame is genuinely in flight; do not interleave
	}
	saved := s.pri.RemoteAddr
	s.pri.RemoteAddr = dest
	f, action, err := s.pri.RequestLinkStatus()
	s.pri.RemoteAddr = saved
	if err != nil {
		return err
	}
	if action != link.ActionTransmit {
		return nil
	}
	s.awaiting = true
	// The reply has to come from the station probed. A fragment held back by
	// flow control keeps its own destination.
	if !s.seg.Pending() {
		s.dest = dest
	}
	return s.write(w, &s.txFrame, f)
}

// ReadChunk is the size a session's read goroutine should use.
const ReadChunk = link.MaxFrameSize
