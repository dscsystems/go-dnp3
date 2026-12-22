package master

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/objects"
)

// PointSet names points a request acts on: every point of a group, or a
// contiguous index range of it. Make one with [AllPoints] or [PointRange]; the
// zero value names nothing and is refused.
type PointSet struct {
	group       uint8
	start, stop uint16
	all         bool
}

// AllPoints names every point of a static object group, such as 20 for
// counters or 30 for analog inputs.
func AllPoints(group uint8) PointSet { return PointSet{group: group, all: true} }

// PointRange names the points of a static object group from start to stop,
// both included.
func PointRange(group uint8, start, stop uint16) PointSet {
	return PointSet{group: group, start: start, stop: stop}
}

func (p PointSet) check() error {
	if p.group == 0 {
		return fmt.Errorf("master: %w: a point set without a group", dnp3.ErrBadConfig)
	}
	if p.start > p.stop {
		return fmt.Errorf("master: %w: start %d above stop %d", dnp3.ErrBadConfig, p.start, p.stop)
	}
	return nil
}

func (p PointSet) header() app.ObjectHeader {
	if p.all {
		return app.ReadAllObjects(p.group, 0)
	}
	return app.ReadRange(p.group, 0, uint32(p.start), uint32(p.stop))
}

func checkPoints(points []PointSet) error {
	for _, p := range points {
		if err := p.check(); err != nil {
			return err
		}
	}
	return nil
}

func addPoints(b *app.Builder, points []PointSet) error {
	for _, p := range points {
		if err := b.AddObject(p.header()); err != nil {
			return err
		}
	}
	return nil
}

// AssignClass moves points to an event class, with ASSIGN_CLASS. The class is
// one of [dnp3.Class1], [dnp3.Class2] and [dnp3.Class3], or [dnp3.ClassNone]
// (equally [dnp3.Class0]) to stop the points raising events.
//
//	m.AssignClass(ctx, dnp3.Class2, master.AllPoints(1), master.PointRange(30, 0, 7))
//
// An outstation that refuses part of the request may have applied the rest.
func (s *Session) AssignClass(ctx context.Context, class dnp3.Class, points ...PointSet) error {
	var variation uint8
	switch class {
	case dnp3.ClassNone, dnp3.Class0:
		variation = 1
	case dnp3.Class1:
		variation = 2
	case dnp3.Class2:
		variation = 3
	case dnp3.Class3:
		variation = 4
	default:
		return fmt.Errorf("master: %w: points belong to one event class, not %v", dnp3.ErrBadConfig, class)
	}
	if len(points) == 0 {
		return fmt.Errorf("master: %w: no points to assign", dnp3.ErrBadConfig)
	}
	if err := checkPoints(points); err != nil {
		return err
	}
	return s.runChecked(ctx, "assign class", &task{
		name:     "assign-class",
		funcCode: app.FuncAssignClass,
		priority: priorityCommand,
		build: func(b *app.Builder) error {
			if err := b.AddObject(app.ReadAllObjects(60, variation)); err != nil {
				return err
			}
			return addPoints(b, points)
		},
	})
}

// FreezeRequest describes a freeze for [Session.Freeze].
type FreezeRequest struct {
	// Points are the counters (group 20) and analog inputs (group 30) to
	// freeze. None means every counter.
	Points []PointSet

	// Clear also zeroes the running values once they are frozen. It cannot be
	// combined with At: there is no function code for it.
	Clear bool

	// At is when to freeze. The zero time freezes at once.
	At time.Time
	// Interval repeats a freeze made with At. Zero freezes once.
	Interval time.Duration

	// NoReply uses the function code that asks for no response. Nothing comes
	// back, so a refusal goes unnoticed; it is meant above all for broadcasts.
	NoReply bool
}

// Freeze asks the outstation to freeze counters, analog inputs or both: now or
// at a time, with or without a response. [Session.FreezeCounters] and
// [Session.FreezeAtTime] are shorthands for the common cases. Read the frozen
// counters (group 21) or frozen analog inputs (group 31) to collect the result.
func (s *Session) Freeze(ctx context.Context, req FreezeRequest) error {
	points := req.Points
	if len(points) == 0 {
		points = []PointSet{AllPoints(20)}
	}
	if err := checkPoints(points); err != nil {
		return err
	}
	for _, p := range points {
		if p.group != 20 && p.group != 30 {
			return fmt.Errorf("master: %w: group %d cannot be frozen, only counters (20) and analog inputs (30)",
				dnp3.ErrBadConfig, p.group)
		}
	}

	var t *task
	switch {
	case req.At.IsZero() && req.Interval != 0:
		return fmt.Errorf("master: %w: a freeze interval needs a first time", dnp3.ErrBadConfig)
	case req.At.IsZero():
		t = newFreezeTask(req.Clear, points)
	case req.Clear:
		return fmt.Errorf("master: %w: a freeze at a time cannot clear", dnp3.ErrBadConfig)
	case req.Interval < 0 || req.Interval/time.Millisecond > math.MaxUint32:
		return fmt.Errorf("master: %w: freeze interval %v", dnp3.ErrBadConfig, req.Interval)
	default:
		t = newFreezeAtTimeTask(req.At, req.Interval, points)
	}
	if !req.NoReply {
		return s.runChecked(ctx, t.name, t)
	}

	t.funcCode++ // each no-response code follows the one it mirrors
	t.name += "-nr"
	t.noResponse = true
	return s.run(ctx, t)
}

// InitializeData asks the outstation to set data back to its initial values,
// with INITIALIZE_DATA. No points sends the request without objects, which
// leaves the choice of data to the device.
//
// This and the other management requests below act on the device rather than
// on the protocol, so what they do is the device's to define, and many
// devices support none: that comes back as [dnp3.ErrNotSupported].
func (s *Session) InitializeData(ctx context.Context, points ...PointSet) error {
	if err := checkPoints(points); err != nil {
		return err
	}
	return s.runChecked(ctx, "initialize data", &task{
		name:     "initialize-data",
		funcCode: app.FuncInitializeData,
		priority: priorityCommand,
		build:    func(b *app.Builder) error { return addPoints(b, points) },
	})
}

// InitializeApplication asks the outstation to make the named applications
// ready to run, with INITIALIZE_APPLICATION.
func (s *Session) InitializeApplication(ctx context.Context, names ...string) error {
	return s.applicationRequest(ctx, "initialize application", app.FuncInitializeAppl, names)
}

// StartApplication asks the outstation to start the named applications, with
// START_APPLICATION.
func (s *Session) StartApplication(ctx context.Context, names ...string) error {
	return s.applicationRequest(ctx, "start application", app.FuncStartAppl, names)
}

// StopApplication asks the outstation to stop the named applications, with
// STOP_APPLICATION.
func (s *Session) StopApplication(ctx context.Context, names ...string) error {
	return s.applicationRequest(ctx, "stop application", app.FuncStopAppl, names)
}

func (s *Session) applicationRequest(ctx context.Context, what string, fc app.FuncCode, names []string) error {
	t, err := newNamesTask(what, fc, 90, 1, names)
	if err != nil {
		return err
	}
	return s.runChecked(ctx, what, t)
}

// SaveConfiguration asks the outstation to store its running configuration in
// non-volatile memory, with SAVE_CONFIGURATION.
func (s *Session) SaveConfiguration(ctx context.Context) error {
	return s.runChecked(ctx, "save configuration", &task{
		name:     "save-configuration",
		funcCode: app.FuncSaveConfig,
		priority: priorityCommand,
		build:    func(*app.Builder) error { return nil },
	})
}

// ActivateConfiguration asks the outstation to put the named configuration
// files into use, with ACTIVATE_CONFIG. The files are ones the outstation
// already holds; [Session.WriteFile] puts one there.
//
// The result carries how long the device expects to need and a status for
// each file. A nil error means only that the request was accepted: look at the
// status codes for whether each file was. An outstation that answers without a
// group 91 object gives the zero result.
func (s *Session) ActivateConfiguration(ctx context.Context, files ...string) (objects.ActivationResult, error) {
	const what = "activate configuration"
	t, err := newNamesTask(what, app.FuncActivateConfig, 70, 8, files)
	if err != nil {
		return objects.ActivationResult{}, err
	}
	var (
		result   objects.ActivationResult
		parseErr error
	)
	t.onFragment = func(frag app.Fragment) {
		for _, h := range frag.Objects {
			if h.Group == 91 && h.Variation == 1 {
				result, parseErr = objects.ParseActivationResult(h.Data)
				return
			}
		}
	}
	if err := s.runChecked(ctx, what, t); err != nil {
		return objects.ActivationResult{}, err
	}
	if parseErr != nil {
		return objects.ActivationResult{}, fmt.Errorf("master: %s: %w", what, parseErr)
	}
	return result, nil
}

// newNamesTask sends a list of names, each as one free-format object.
func newNamesTask(what string, fc app.FuncCode, group, variation uint8, names []string) (*task, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("master: %w: %s names nothing", dnp3.ErrBadConfig, what)
	}
	headers := make([]app.ObjectHeader, 0, len(names))
	for _, name := range names {
		if name == "" {
			return nil, fmt.Errorf("master: %w: %s with an empty name", dnp3.ErrBadConfig, what)
		}
		h, err := app.FreeFormat(group, variation, []byte(name))
		if err != nil {
			return nil, fmt.Errorf("master: %w: %s: %w", dnp3.ErrBadConfig, what, err)
		}
		headers = append(headers, h)
	}
	return &task{
		name:     what,
		funcCode: fc,
		priority: priorityCommand,
		build: func(b *app.Builder) error {
			for _, h := range headers {
				if err := b.AddObject(h); err != nil {
					return err
				}
			}
			return nil
		},
	}, nil
}
