package master

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
)

// The request methods below are safe to call from any goroutine. Each hands a
// task to the session goroutine and waits for it to finish, so no caller ever
// touches protocol state directly.

// run submits a task and waits for its outcome.
//
// The caller keeps its own reference to the completion channel rather than
// reading it back off the task. Once the task is submitted it belongs to the
// session goroutine, which clears the field when it finishes — reading t.done
// here afterwards would be a race on a field the session owns.
func (s *Session) run(ctx context.Context, t *task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	op := &operation{}
	done := make(chan error, 1)
	t.op, t.done = op, done
	// The session goroutine owns t once it is submitted.
	releases := t.abandon != nil

	select {
	case s.submit <- t:
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}

	// Cancel before returning: the session then discards what is unsent, sends
	// no further step, and leaves the caller's results and buffers alone.
	sent, settled := op.cancel()
	if settled {
		return <-done // it finished before the cancellation could take hold
	}
	select {
	case err := <-done:
		if !errors.Is(err, errAbandoned) {
			return err // it finished before the cancellation took hold
		}
		return ctx.Err()
	default:
	}

	// A request that holds something open on the outstation is given one
	// response timeout to let go of it.
	if sent && releases {
		timer := time.NewTimer(s.cfg.ResponseTimeout)
		defer timer.Stop()
		select {
		case err := <-done:
			s.log.Debug("cancelled request released", "err", err)
		case <-timer.C:
		}
	}
	return ctx.Err()
}

// ScanClasses reads the given classes once and waits for the response.
//
// An integrity poll is [dnp3.ClassAll]; a routine event poll is
// [dnp3.Class123].
func (s *Session) ScanClasses(ctx context.Context, mask dnp3.Class) error {
	if mask == 0 {
		return fmt.Errorf("master: %w: empty class mask", dnp3.ErrBadConfig)
	}
	return s.run(ctx, newScanTask(mask, s.handler))
}

// IntegrityPoll reads every class, which re-baselines the master's picture of
// the outstation.
func (s *Session) IntegrityPoll(ctx context.Context) error {
	return s.ScanClasses(ctx, dnp3.ClassAll)
}

// ScanRange reads a contiguous index range of one group and variation.
//
// Pass variation zero to let the outstation choose its default, which is what
// a master normally wants: the outstation knows which encoding carries its
// points without loss.
func (s *Session) ScanRange(ctx context.Context, group, variation uint8, start, stop uint16) error {
	if start > stop {
		return fmt.Errorf("master: %w: start %d above stop %d", dnp3.ErrBadConfig, start, stop)
	}
	return s.run(ctx, newRangeScanTask(group, variation, start, stop))
}

// ScanAll reads every object of one group and variation, with the
// all-objects qualifier (0x06). Pass variation zero for the outstation's
// default.
//
// Unlike [Session.ScanRange] it needs no knowledge of how many points the
// outstation has, which is what a master discovering a device wants.
func (s *Session) ScanAll(ctx context.Context, group, variation uint8) error {
	return s.run(ctx, newAllObjectsScanTask(group, variation))
}

// AddPeriodicScan schedules a recurring class poll.
//
// It returns as soon as the scan is queued; the poll then runs for the life of
// the session. Failures do not stop it — a poll that fails because the link
// dropped must keep trying once the link returns.
func (s *Session) AddPeriodicScan(ctx context.Context, period time.Duration, mask dnp3.Class) error {
	if period <= 0 {
		return fmt.Errorf("master: %w: period must be positive", dnp3.ErrBadConfig)
	}
	if mask == 0 {
		return fmt.Errorf("master: %w: empty class mask", dnp3.ErrBadConfig)
	}

	t := newScanTask(mask, s.handler)
	t.period = period

	select {
	case s.submit <- t:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Restart asks the outstation to restart and waits for its acknowledgement.
//
// The outstation answers with how long it expects to be unavailable before it
// actually restarts, so a successful return means the request was accepted,
// not that the device is back.
//
// [Session.RestartWithDelay] also returns that delay.
func (s *Session) Restart(ctx context.Context, mode dnp3.RestartMode) error {
	return s.run(ctx, newRestartTask(mode, nil))
}

// RestartWithDelay is [Session.Restart], returning the delay the outstation
// announced: how long after its answer it expects to be available again. A
// response without a group 52 object returns a zero delay.
func (s *Session) RestartWithDelay(ctx context.Context, mode dnp3.RestartMode) (time.Duration, error) {
	var delayMillis uint32
	if err := s.run(ctx, newRestartTask(mode, &delayMillis)); err != nil {
		return 0, err
	}
	return time.Duration(delayMillis) * time.Millisecond, nil
}

// WriteTime sets the outstation's clock.
func (s *Session) WriteTime(ctx context.Context, t time.Time) error {
	return s.run(ctx, newWriteTimeTask(t))
}

// SyncTime sets the outstation's clock to the current time using the LAN
// procedure, which writes the time directly.
//
// It assumes the transit delay is negligible against the outstation's
// timestamp resolution — true over Ethernet, not over a slow serial link. Use
// [Session.SyncTimeWithDelay] there.
func (s *Session) SyncTime(ctx context.Context) error {
	return s.WriteTime(ctx, time.Now())
}

// SyncTimeWithDelay sets the outstation's clock using the serial procedure:
// measure the turnaround with DELAY_MEASURE, then write a time already
// corrected for it.
//
// The correction is the round trip less the outstation's own processing delay,
// halved — the one-way transit. Without it the outstation's clock lands late by
// that amount, which over a 1200 baud link is easily tens of milliseconds and
// puts every event it stamps into the past.
//
// The two requests are chained so nothing can be scheduled between them; a
// poll landing in the middle would be measured into the correction.
func (s *Session) SyncTimeWithDelay(ctx context.Context) error {
	var outstationDelay uint32
	var sentAt, gotAt time.Time

	measure := newDelayMeasureTask(&outstationDelay)
	measure.onDone = func(app.IIN) { gotAt = time.Now() }
	measure.next = func() *task {
		// Round trip minus what the outstation says it spent, halved.
		roundTrip := gotAt.Sub(sentAt)
		processing := time.Duration(outstationDelay) * time.Millisecond
		oneWay := max((roundTrip-processing)/2, 0)

		s.log.Debug("serial time sync",
			"round_trip", roundTrip, "outstation_delay", processing, "one_way", oneWay)
		return newWriteTimeTask(time.Now().Add(oneWay))
	}

	sentAt = time.Now()
	return s.run(ctx, measure)
}

// SyncTimeRecorded sets the outstation's clock using the LAN procedure.
//
// The master sends RECORD_CURRENT_TIME, noting its own clock as the request
// goes out, then writes that time as group 50 variation 3. The outstation
// notes when the first request arrived and adds however long it has held it,
// so the transit delay is measured rather than assumed — without the master
// having to know what it was. The two requests are chained so nothing is
// scheduled between them.
func (s *Session) SyncTimeRecorded(ctx context.Context) error {
	var recorded time.Time
	record := &task{
		name:     "record-current-time",
		funcCode: app.FuncRecordCurrentTime,
		priority: priorityStartup,
		build: func(*app.Builder) error {
			recorded = time.Now()
			return nil
		},
	}
	var rejected error
	record.next = func() *task {
		write := newWriteRecordedTimeTask(recorded)
		write.onDone = func(iin app.IIN) { rejected = rejection("recorded time write", iin) }
		return write
	}
	if err := s.run(ctx, record); err != nil {
		return err
	}
	return rejected
}

// rejection turns the request-error indications on a response into an error,
// or returns nil if it carries none.
func rejection(what string, iin app.IIN) error {
	switch {
	case iin.Has(app.IINNoFuncCodeSupport):
		return fmt.Errorf("master: %s: %w", what, dnp3.ErrNotSupported)
	case iin.Has(app.IINParameterError), iin.Has(app.IINObjectUnknown):
		return fmt.Errorf("master: %s: %w (IIN %v)", what, dnp3.ErrRejected, iin)
	}
	return nil
}

// runChecked runs a task and reports an outstation's refusal as an error.
func (s *Session) runChecked(ctx context.Context, what string, t *task) error {
	var rejected error
	t.onDone = func(iin app.IIN) { rejected = rejection(what, iin) }
	if err := s.run(ctx, t); err != nil {
		return err
	}
	return rejected
}

// FreezeCounters asks the outstation to freeze every counter now, and to clear
// the running counters afterwards when clear is true. Read the frozen counters
// (group 21) to collect the result.
func (s *Session) FreezeCounters(ctx context.Context, clear bool) error {
	return s.Freeze(ctx, FreezeRequest{Clear: clear})
}

// FreezeCountersNoReply is [Session.FreezeCounters] with the no-response
// function codes, IMMED_FREEZE_NR and FREEZE_CLEAR_NR. Nothing comes back, so
// this returns as soon as the request is on the wire; it is meant above all
// for broadcasts, which no outstation answers.
func (s *Session) FreezeCountersNoReply(ctx context.Context, clear bool) error {
	return s.Freeze(ctx, FreezeRequest{Clear: clear, NoReply: true})
}

// FreezeAtTime asks the outstation to freeze every counter at a time, and
// again every interval when that is non-zero. A time already past with no
// interval is refused by the outstation with PARAMETER_ERROR.
//
// [Session.Freeze] also freezes analog inputs or chosen points, and can ask
// for no response.
func (s *Session) FreezeAtTime(ctx context.Context, at time.Time, interval time.Duration) error {
	if err := checkFreezeInterval(interval); err != nil {
		return err
	}
	return s.runChecked(ctx, "freeze at time", newFreezeAtTimeTask(at, interval, []PointSet{AllPoints(20)}))
}

// WriteDeadband sets the analog deadbands of one or more points.
//
// A deadband is how a master tells an outstation how much a point must move
// before it is worth an event. Raising it is the usual answer to an analog
// that chatters; lowering it is how a point that matters gets reported
// promptly.
func (s *Session) WriteDeadband(ctx context.Context, deadbands map[uint16]float32) error {
	if len(deadbands) == 0 {
		return fmt.Errorf("master: %w: no deadbands", dnp3.ErrBadConfig)
	}
	if len(deadbands) > 255 {
		return fmt.Errorf("master: %w: %d deadbands exceeds the 255 a one-octet count can carry",
			dnp3.ErrBadConfig, len(deadbands))
	}
	return s.run(ctx, newWriteDeadbandTask(deadbands))
}

// EnableUnsolicited turns on unsolicited reporting for a set of classes.
func (s *Session) EnableUnsolicited(ctx context.Context, mask dnp3.Class) error {
	return s.run(ctx, newUnsolicitedTask(true, mask))
}

// DisableUnsolicited turns off unsolicited reporting for a set of classes.
func (s *Session) DisableUnsolicited(ctx context.Context, mask dnp3.Class) error {
	return s.run(ctx, newUnsolicitedTask(false, mask))
}
