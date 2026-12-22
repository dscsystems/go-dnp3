package outstation

import (
	"errors"
	"io"
	"time"

	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/objects"
)

// unsolState is the outstation's unsolicited reporting state.
//
// Unsolicited responses have their own sequence space, separate from the
// solicited one, and their own confirmation: an outstation that mixed the two
// would confirm a poll with an event acknowledgement and drop data.
type unsolState struct {
	// seq is the next unsolicited sequence number to use.
	seq uint8

	// nullSent records that the initial null unsolicited response has been
	// sent, and nullConfirmed that the master answered it.
	nullSent      bool
	nullConfirmed bool

	// awaiting is set while a response is unconfirmed, with its sequence
	// number and deadline.
	awaiting bool
	awaitSeq uint8
	deadline time.Time

	// retries counts consecutive unconfirmed attempts.
	retries int

	// lastBody is the object data of the response last transmitted, kept so a
	// retry can repeat it, and retained says there is one: a null response's
	// body is empty. A master tells a retransmission apart from new data
	// purely by the sequence number, so a retry that keeps the sequence
	// number — as it must — has to carry the same data too, or the difference
	// is discarded as a duplicate and never delivered.
	lastBody []byte
	retained bool

	// nextAllowed is the earliest a further unsolicited response may be sent,
	// which is how a device that has given up retrying backs off.
	nextAllowed time.Time

	// firstEventAt is when the oldest unreported event appeared, which starts
	// the hold-time clock. It is zero when nothing is waiting.
	firstEventAt time.Time
}

// reset returns the state to what it is after a restart.
func (u *unsolState) reset() {
	*u = unsolState{}
}

// UnsolicitedConfig paces unsolicited reporting.
type UnsolicitedConfig struct {
	// Enabled allows the outstation to send unsolicited responses at all.
	// The master still has to enable the individual classes with
	// ENABLE_UNSOLICITED; this is the device-level switch that says the
	// outstation is capable of it.
	Enabled bool

	// HoldTime is how long to wait after an event before transmitting, so a
	// burst of changes becomes one response rather than twenty. Zero sends as
	// soon as an event appears.
	HoldTime time.Duration

	// MaxEvents transmits as soon as this many events are queued, regardless
	// of the hold time. Zero means no threshold.
	MaxEvents int

	// ConfirmTimeout is how long to wait for the master's confirmation before
	// retrying.
	ConfirmTimeout time.Duration

	// MaxRetries is how many times an unconfirmed response is re-sent before
	// the outstation gives up and waits for the master to poll instead.
	MaxRetries int
}

func (c *UnsolicitedConfig) applyDefaults() {
	if c.ConfirmTimeout <= 0 {
		c.ConfirmTimeout = 5 * time.Second
	}
	if c.MaxRetries <= 0 {
		c.MaxRetries = 3
	}
}

// pollUnsolicited decides whether to transmit an unsolicited response and does
// so if the moment is right.
//
// It runs on the session's tick, which is what lets the hold time and the
// confirm timeout be enforced without a timer per event.
func (s *Session) pollUnsolicited(w io.Writer, now time.Time) error {
	if !s.cfg.Unsolicited.Enabled || !s.connected {
		return nil
	}

	// An unconfirmed response is either still in its window or has run out.
	if s.unsol.awaiting {
		if now.Before(s.unsol.deadline) {
			return nil
		}
		return s.onUnsolicitedTimeout(w, now)
	}

	// Nothing unsolicited goes out while a solicited response is in progress.
	// The two would be awaiting confirmations at once, and the events a
	// confirmation of one released could be the other's.
	if len(s.pendingBodies) > 0 {
		return nil
	}
	// Nor while the link layer is still sending the last fragment, which with
	// confirmed frames takes until the master has acknowledged them all.
	if s.stack.Busy() {
		return nil
	}

	// A retry repeats the fragment the master did not confirm, exactly as it
	// went out the first time. Building a fresh one from whatever is queued
	// now would put events the master has never seen behind the sequence
	// number of a transmission it has already seen, so it would match them as
	// a duplicate, deliver none of them, and confirm them away regardless.
	if s.unsol.retries > 0 && s.unsol.retained {
		return s.retryUnsolicited(w, now)
	}

	// The null unsolicited response comes first and comes before any data.
	//
	// Its job is to tell a master that has just connected — or reconnected to
	// an outstation that restarted — that this outstation exists and is
	// asserting DEVICE_RESTART, without gambling event data on a session the
	// master may not be ready for.
	if !s.unsol.nullConfirmed {
		if !s.unsol.nullSent || now.After(s.unsol.nextAllowed) {
			return s.sendUnsolicited(w, nil, now, true)
		}
		return nil
	}

	if s.unsolClasses == 0 || now.Before(s.unsol.nextAllowed) {
		return nil
	}

	pending := s.db.events.Count(s.unsolClasses)
	if pending == 0 {
		return nil
	}

	// Hold briefly so a burst of changes becomes one response, unless enough
	// events have piled up that waiting no longer helps.
	if s.cfg.Unsolicited.HoldTime > 0 && s.unsol.firstEventAt.IsZero() {
		s.unsol.firstEventAt = now
	}
	if s.cfg.Unsolicited.HoldTime > 0 {
		enough := s.cfg.Unsolicited.MaxEvents > 0 && pending >= s.cfg.Unsolicited.MaxEvents
		if !enough && now.Sub(s.unsol.firstEventAt) < s.cfg.Unsolicited.HoldTime {
			return nil
		}
	}
	s.unsol.firstEventAt = time.Time{}

	events := s.db.events.Select(s.unsolClasses, 64)
	if len(events) == 0 {
		return nil
	}
	return s.sendUnsolicited(w, events, now, false)
}

// eventsThatFit returns how many of events, taken in order, fit in one
// unsolicited fragment. A single event too large for the limit is still
// reported alone.
func (s *Session) eventsThatFit(events []Event) int {
	ctx := objects.Context{Synchronized: s.synchronized}
	fits := func(n int) bool {
		b := newResponseBuilder(s.cfg.MaxTxFragment, ctx)
		s.buildEvents(b, events[:n])
		return len(b.done()) == 1
	}

	lo, hi := 1, len(events) // the answer is in [lo, hi]; one is always allowed
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if fits(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// onUnsolicitedTimeout retries or gives up on an unconfirmed response.
func (s *Session) onUnsolicitedTimeout(w io.Writer, now time.Time) error {
	s.unsol.awaiting = false
	s.unsol.retries++
	s.bump(func(st *Stats) { st.UnsolicitedTimeouts++ })
	s.confirmMissed(true)

	if s.deferredRead != nil && s.unsol.nullConfirmed {
		// A read has been waiting for this response to be confirmed. It is
		// answered now instead of the retry, and its response carries the
		// events this one did: sending them both ways would report them
		// twice. The null response has no events for a read to take over,
		// so it goes on being retried, after the read is answered.
		requeued := s.db.events.Unselect()
		s.log.Debug("unsolicited response unconfirmed; answering the deferred read instead of retrying",
			"events_requeued", requeued)
		s.unsol.retries = 0
		s.unsol.retained = false
		s.unsol.lastBody = nil
		s.unsol.nextAllowed = now.Add(s.cfg.Unsolicited.ConfirmTimeout)
		return nil
	}

	if s.unsol.retries > s.cfg.Unsolicited.MaxRetries {
		// Only now do the events go back in the queue, for the master's next
		// poll — or the next unsolicited response, one confirm timeout from
		// now — to collect: losing them because unsolicited delivery failed
		// would defeat the point of the confirmation. Returning them any
		// earlier, while a retry still owes them, would let the retry sweep
		// up whatever else has arrived since and send the lot under the
		// original sequence number.
		requeued := s.db.events.Unselect()
		s.log.Warn("unsolicited response never confirmed; events requeued, pausing before the next",
			"retries", s.unsol.retries, "events_requeued", requeued,
			"pause", s.cfg.Unsolicited.ConfirmTimeout)
		s.unsol.retries = 0
		s.unsol.retained = false
		s.unsol.lastBody = nil
		s.unsol.nextAllowed = now.Add(s.cfg.Unsolicited.ConfirmTimeout)
		return nil
	}

	s.log.Debug("unsolicited response unconfirmed; retrying",
		"attempt", s.unsol.retries)
	return nil
}

// retryUnsolicited retransmits the unconfirmed response: the same sequence
// number and the same objects.
//
// The internal indications are not repeated but taken afresh. They describe
// the outstation now, not when the first attempt was made, and the master may
// have changed them in the meantime: a retry still asserting the
// DEVICE_RESTART the master has just cleared would tell it the outstation had
// restarted again.
func (s *Session) retryUnsolicited(w io.Writer, now time.Time) error {
	if err := s.transmitUnsolicited(w, s.unsol.lastBody); err != nil {
		// The events stay selected; the retry path keeps hold of them until
		// the transmission is either confirmed or given up on.
		return err
	}

	s.unsol.awaiting = true
	s.unsol.awaitSeq = s.unsol.seq
	s.unsol.deadline = now.Add(s.cfg.Unsolicited.ConfirmTimeout)

	s.bump(func(st *Stats) { st.UnsolicitedSent++ })
	s.log.Debug("unsolicited response retransmitted",
		"seq", s.unsol.seq, "attempt", s.unsol.retries)
	return nil
}

// sendUnsolicited transmits one unsolicited response.
func (s *Session) sendUnsolicited(w io.Writer, events []Event, now time.Time, null bool) error {
	// An unsolicited response is a single fragment. If the events do not fit,
	// the rest stay queued for the next one rather than being split across a
	// series the master would have to reassemble without having asked for it.
	// They have to be handed back as well as left out: confirming the response
	// removes every event that is still selected, including the ones that were
	// never sent.
	if !null {
		fit := s.eventsThatFit(events)
		s.db.events.Release(events[fit:])
		events = events[:fit]
	}

	ctx := objects.Context{Synchronized: s.synchronized}
	b := newResponseBuilder(s.cfg.MaxTxFragment, ctx)
	if !null {
		s.db.events.Discard(s.buildEvents(b, events))
	}
	body := b.done()[0]

	// Every transmission through here is a new one, carrying data the master
	// has not been offered before, so it takes the next sequence number. A
	// retry does not come through here at all: it goes through
	// retryUnsolicited, which repeats the stored fragment under the sequence
	// number it already had, because that is the only thing a master's
	// duplicate detection matches on.
	s.unsol.seq = (s.unsol.seq + 1) % app.SeqModulus
	if err := s.transmitUnsolicited(w, body); err != nil {
		// The events are still selected; the retry path requeues them.
		return err
	}

	s.unsol.awaiting = true
	s.unsol.awaitSeq = s.unsol.seq
	s.unsol.deadline = now.Add(s.cfg.Unsolicited.ConfirmTimeout)
	s.unsol.nullSent = s.unsol.nullSent || null
	// Kept for a retry to repeat. The body is the builder's own, built for
	// this response alone, so holding the reference is enough.
	s.unsol.lastBody = body
	s.unsol.retained = true

	s.bump(func(st *Stats) { st.UnsolicitedSent++ })
	s.log.Debug("unsolicited response sent",
		"seq", s.unsol.seq, "events", len(events), "null", null)
	return nil
}

// transmitUnsolicited puts an unsolicited response carrying body on the wire.
func (s *Session) transmitUnsolicited(w io.Writer, body []byte) error {
	err := s.stack.Send(w, s.unsolicitedFragment(body))
	// A UDP outstation with no configured master has nowhere to send until one
	// has been heard from. That is a datagram lost, not a connection: it goes
	// unconfirmed and is retried.
	if errors.Is(err, channel.ErrNoPeer) {
		s.log.Debug("unsolicited response not sent", "err", err)
		err = nil
	}
	if s.stack.Pending() {
		s.linkDeadline = time.Now().Add(s.cfg.LinkTimeout)
	}
	return err
}

// unsolicitedFragment is an unsolicited response carrying body, under the
// current sequence number and with the indications as they are now.
func (s *Session) unsolicitedFragment(body []byte) []byte {
	frag := app.AppendHeader(nil, app.Header{
		Control: app.Control{
			Fir: true, Fin: true, Con: true, Uns: true,
			Seq: s.unsol.seq,
		},
		Func: app.FuncUnsolicitedResponse,
		IIN:  s.currentIIN(),
	})
	return append(frag, body...)
}

// onUnsolicitedConfirm handles a confirmation of an unsolicited response.
func (s *Session) onUnsolicitedConfirm(h app.Header) {
	if !s.unsol.awaiting || h.Control.Seq != s.unsol.awaitSeq {
		s.log.Debug("unexpected unsolicited confirm",
			"seq", h.Control.Seq, "awaiting", s.unsol.awaiting)
		s.unexpectedConfirm(h, true)
		return
	}

	s.unsol.awaiting = false
	s.confirmed()
	s.unsol.retries = 0
	s.unsol.retained = false
	s.unsol.lastBody = nil

	if !s.unsol.nullConfirmed {
		// The master has acknowledged our existence; data may now flow.
		s.unsol.nullConfirmed = true
		s.log.Debug("null unsolicited response confirmed")
		return
	}

	n := s.db.events.Confirm()
	s.log.Debug("unsolicited events confirmed", "count", n)
}
