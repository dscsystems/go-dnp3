// Package outstation implements the DNP3 outstation role: the device that
// holds measurements, answers a master's polls, and executes its commands.
package outstation

import (
	"bytes"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/objects"
)

// PointConfig describes how one point is reported.
type PointConfig struct {
	// Class is the event class the point's events are assigned to.
	// [dnp3.ClassNone] suppresses events for the point entirely.
	Class dnp3.Class
	// StaticVariation is the variation used when the point is reported in
	// response to a class 0 or range read.
	StaticVariation uint8
	// EventVariation is the variation used when the point's events are
	// reported.
	EventVariation uint8
	// Deadband is how far an analog or counter must move before it generates
	// an event. It is ignored for binary types, which event on any change.
	Deadband float64

	// CommandEventClass is the class of the command events (groups 13 and 43)
	// recorded when a control is operated on this output point. It applies to
	// binary and analog output status points only, and [dnp3.ClassNone], the
	// default, records none.
	CommandEventClass dnp3.Class
	// CommandEventVariation is the group 13 or 43 variation those events are
	// reported in. Zero mirrors the command: the variation with a time whose
	// value has the width of the command's own.
	CommandEventVariation uint8
}

// DatabaseConfig sizes the database and sets the defaults every point starts
// with.
type DatabaseConfig struct {
	Binary             int
	DoubleBitBinary    int
	Counter            int
	FrozenCounter      int
	Analog             int
	FrozenAnalog       int
	TimeAndInterval    int
	VirtualTerminal    int
	BinaryOutputStatus int
	AnalogOutputStatus int
	OctetString        int

	// Defaults applied to every point at construction. A caller changes
	// individual points afterwards with [Database.Configure].
	DefaultClass dnp3.Class

	// Indexes names the points of a type one by one, for a device whose
	// indexes have gaps. A type listed here has exactly these points, in
	// whatever order they are given, and its count above is ignored; a type
	// that is not has the points from zero up to its count.
	//
	// A read of a range with gaps in it reports the points that exist, and
	// PARAMETER_ERROR for the ones that do not. Storage is kept up to the
	// highest index of each type. TimeAndInterval cannot be listed.
	Indexes map[dnp3.PointType][]uint16

	// FrozenEventsOnChange has a freeze raise an event only for a point whose
	// frozen value or flags it changed; a frozen analog must also move past
	// its deadband. By default every frozen point raises one, since the event
	// is also how a master learns when the freeze was made.
	FrozenEventsOnChange bool
}

// resolved returns the configuration with the count of every type listed in
// Indexes set to the number of points listed, and Indexes sorted, without
// repeats, and independent of the caller's.
func (c DatabaseConfig) resolved() DatabaseConfig {
	if c.Indexes == nil {
		return c
	}
	indexes := make(map[dnp3.PointType][]uint16, len(c.Indexes))
	for pt, list := range c.Indexes {
		list = slices.Clone(list)
		slices.Sort(list)
		list = slices.Compact(list)
		indexes[pt] = list
		switch pt {
		case dnp3.TypeBinary:
			c.Binary = len(list)
		case dnp3.TypeDoubleBitBinary:
			c.DoubleBitBinary = len(list)
		case dnp3.TypeCounter:
			c.Counter = len(list)
		case dnp3.TypeFrozenCounter:
			c.FrozenCounter = len(list)
		case dnp3.TypeAnalog:
			c.Analog = len(list)
		case dnp3.TypeFrozenAnalog:
			c.FrozenAnalog = len(list)
		case dnp3.TypeVirtualTerminal:
			c.VirtualTerminal = len(list)
		case dnp3.TypeBinaryOutputStatus:
			c.BinaryOutputStatus = len(list)
		case dnp3.TypeAnalogOutputStatus:
			c.AnalogOutputStatus = len(list)
		case dnp3.TypeOctetString:
			c.OctetString = len(list)
		}
	}
	c.Indexes = indexes
	return c
}

// point pairs a value with its configuration and the last value reported, so
// deadbands are measured against what the master was actually told.
type point[T any] struct {
	value    T
	cfg      PointConfig
	reported float64
	hasEvent bool
	// absent marks a gap in a type whose indexes are sparse: storage with no
	// point in it. It never changes once the database is built.
	absent bool
}

// present reports whether there is a point at index i.
func present[T any](pts []point[T], i int) bool {
	return i >= 0 && i < len(pts) && !pts[i].absent
}

// Database holds an outstation's measurements.
//
// It is not safe for concurrent use on its own. Access goes through
// [Session.Update] and the session's own goroutine, which serialises it.
type Database struct {
	binary          []point[dnp3.Binary]
	doubleBit       []point[dnp3.DoubleBitBinary]
	counter         []point[dnp3.Counter]
	frozen          []point[dnp3.FrozenCounter]
	analog          []point[dnp3.Analog]
	frozenAnalog    []point[dnp3.Analog]
	timeAndInterval []dnp3.TimeAndInterval
	terminal        []point[dnp3.OctetString]
	binaryOut       []point[dnp3.BinaryOutputStatus]
	analogOut       []point[dnp3.AnalogOutputStatus]
	octet           []point[dnp3.OctetString]

	datasets       map[datasetKey][]byte
	datasetClasses map[uint16]dnp3.Class
	events         *EventBuffer

	// cfg is the configuration the database was built from, resolved.
	cfg DatabaseConfig

	// mu guards reads taken outside the session goroutine, such as a
	// diagnostic snapshot.
	mu sync.RWMutex
}

// defaultStaticVariations are the variations used when a point's
// configuration does not name one. They are the widest lossless encoding for
// each type, which is the safe default: a narrower one silently truncates.
var defaultStaticVariations = map[dnp3.PointType]uint8{
	dnp3.TypeBinary:             2, // g1v2, with flags
	dnp3.TypeDoubleBitBinary:    2, // g3v2
	dnp3.TypeCounter:            1, // g20v1, 32-bit with flags
	dnp3.TypeFrozenCounter:      1, // g21v1
	dnp3.TypeFrozenAnalog:       1,
	dnp3.TypeAnalog:             1, // g30v1, 32-bit with flags
	dnp3.TypeBinaryOutputStatus: 2, // g10v2
	dnp3.TypeAnalogOutputStatus: 1, // g40v1
}

var defaultEventVariations = map[dnp3.PointType]uint8{
	dnp3.TypeBinary:             2, // g2v2, with absolute time
	dnp3.TypeDoubleBitBinary:    2, // g4v2
	dnp3.TypeCounter:            5, // g22v5, with time
	dnp3.TypeFrozenCounter:      5, // g23v5
	dnp3.TypeFrozenAnalog:       3,
	dnp3.TypeAnalog:             3, // g32v3, 32-bit with time
	dnp3.TypeBinaryOutputStatus: 2, // g11v2
	dnp3.TypeAnalogOutputStatus: 3, // g42v3
}

// NewDatabase builds a database from a configuration.
func NewDatabase(cfg DatabaseConfig, events *EventBuffer) *Database {
	cfg = cfg.resolved()
	db := &Database{events: events, cfg: cfg}

	db.binary = makePoints[dnp3.Binary](cfg, dnp3.TypeBinary)
	db.doubleBit = makePoints[dnp3.DoubleBitBinary](cfg, dnp3.TypeDoubleBitBinary)
	db.counter = makePoints[dnp3.Counter](cfg, dnp3.TypeCounter)
	db.frozen = makePoints[dnp3.FrozenCounter](cfg, dnp3.TypeFrozenCounter)
	db.frozenAnalog = makePoints[dnp3.Analog](cfg, dnp3.TypeFrozenAnalog)
	db.timeAndInterval = make([]dnp3.TimeAndInterval, cfg.TimeAndInterval)
	db.terminal = makePoints[dnp3.OctetString](cfg, dnp3.TypeVirtualTerminal)
	db.analog = makePoints[dnp3.Analog](cfg, dnp3.TypeAnalog)
	db.binaryOut = makePoints[dnp3.BinaryOutputStatus](cfg, dnp3.TypeBinaryOutputStatus)
	db.analogOut = makePoints[dnp3.AnalogOutputStatus](cfg, dnp3.TypeAnalogOutputStatus)
	db.octet = makePoints[dnp3.OctetString](cfg, dnp3.TypeOctetString)

	return db
}

func makePoints[T any](cfg DatabaseConfig, pt dnp3.PointType) []point[T] {
	n := typeCount(cfg, pt)
	list, sparse := cfg.Indexes[pt]
	if sparse && len(list) > 0 {
		n = int(list[len(list)-1]) + 1 // sorted, so the last is the highest
	}
	pts := make([]point[T], n)
	for i := range pts {
		pts[i].absent = sparse
		pts[i].cfg = PointConfig{
			Class:           cfg.DefaultClass,
			StaticVariation: defaultStaticVariations[pt],
			EventVariation:  defaultEventVariations[pt],
		}
	}
	for _, i := range list {
		pts[i].absent = false
	}
	return pts
}

// Counts returns how many points of each type the database holds. For the
// types whose indexes were listed, Indexes says which they are, in order.
func (db *Database) Counts() DatabaseConfig {
	c := db.cfg.resolved() // a copy, so the caller cannot change ours
	return DatabaseConfig{
		Binary:             c.Binary,
		DoubleBitBinary:    c.DoubleBitBinary,
		Counter:            c.Counter,
		FrozenCounter:      c.FrozenCounter,
		Analog:             c.Analog,
		FrozenAnalog:       c.FrozenAnalog,
		TimeAndInterval:    c.TimeAndInterval,
		VirtualTerminal:    c.VirtualTerminal,
		BinaryOutputStatus: c.BinaryOutputStatus,
		AnalogOutputStatus: c.AnalogOutputStatus,
		OctetString:        c.OctetString,
		Indexes:            c.Indexes,
	}
}

// count returns how many points of a type there are.
func (db *Database) count(pt dnp3.PointType) int { return typeCount(db.cfg, pt) }

// extent returns one more than the highest index of a type.
func (db *Database) extent(pt dnp3.PointType) int {
	if list := db.cfg.Indexes[pt]; len(list) > 0 {
		return int(list[len(list)-1]) + 1
	}
	return db.count(pt)
}

// has reports whether a type has a point at an index.
func (db *Database) has(pt dnp3.PointType, index uint16) bool {
	if list, sparse := db.cfg.Indexes[pt]; sparse {
		_, ok := slices.BinarySearch(list, index)
		return ok
	}
	return int(index) < db.count(pt)
}

// eachRun calls fn for each run of consecutive points a type has from start
// through stop. A type without gaps has at most one.
func (db *Database) eachRun(pt dnp3.PointType, start, stop uint16, fn func(start, stop uint16)) {
	list, sparse := db.cfg.Indexes[pt]
	if !sparse {
		if n := db.count(pt); int(start) < n && start <= stop {
			fn(start, uint16(min(int(stop), n-1)))
		}
		return
	}
	i, _ := slices.BinarySearch(list, start)
	for i < len(list) && list[i] <= stop {
		j := i
		for j+1 < len(list) && list[j+1] == list[j]+1 && list[j+1] <= stop {
			j++
		}
		fn(list[i], list[j])
		i = j + 1
	}
}

// Configure sets the reporting configuration for one point. It is a no-op for
// an index the database does not have, so a configuration file listing a point
// that was removed does not panic the outstation at startup.
//
// It also refuses, returning false, an event variation the outstation has no
// encoding for. Accepted, every event the point raised would be impossible to
// report.
func (db *Database) Configure(pt dnp3.PointType, index uint16, cfg PointConfig) bool {
	if !eventVariationEncodable(pt, cfg.EventVariation) {
		return false
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	switch pt {
	case dnp3.TypeBinary:
		return setConfig(db.binary, i, cfg)
	case dnp3.TypeDoubleBitBinary:
		return setConfig(db.doubleBit, i, cfg)
	case dnp3.TypeCounter:
		return setConfig(db.counter, i, cfg)
	case dnp3.TypeFrozenCounter:
		return setConfig(db.frozen, i, cfg)
	case dnp3.TypeFrozenAnalog:
		return setConfig(db.frozenAnalog, i, cfg)
	case dnp3.TypeVirtualTerminal:
		return setConfig(db.terminal, i, cfg)
	case dnp3.TypeAnalog:
		return setConfig(db.analog, i, cfg)
	case dnp3.TypeBinaryOutputStatus:
		return setConfig(db.binaryOut, i, cfg)
	case dnp3.TypeAnalogOutputStatus:
		return setConfig(db.analogOut, i, cfg)
	case dnp3.TypeOctetString:
		return setConfig(db.octet, i, cfg)
	}
	return false
}

// eventVariationEncodable reports whether events of a point type can be
// reported in the given variation; zero keeps the current one. Octet strings
// and virtual terminal blocks take their variation from the value's length,
// so there is no variation to check.
func eventVariationEncodable(pt dnp3.PointType, v uint8) bool {
	if v == 0 || pt == dnp3.TypeOctetString || pt == dnp3.TypeVirtualTerminal {
		return true
	}
	d, ok := objects.Lookup(objects.GV(eventGroup(pt), v))
	if !ok {
		return false
	}
	size, ok := d.SizeOctets()
	return ok && size > 0
}

func setConfig[T any](pts []point[T], i int, cfg PointConfig) bool {
	if !present(pts, i) {
		return false
	}
	if cfg.StaticVariation == 0 {
		cfg.StaticVariation = pts[i].cfg.StaticVariation
	}
	if cfg.EventVariation == 0 {
		cfg.EventVariation = pts[i].cfg.EventVariation
	}
	pts[i].cfg = cfg
	return true
}

// AssignClass sets the event class of every point of a type.
func (db *Database) AssignClass(pt dnp3.PointType, class dnp3.Class) {
	db.assignClassRange(pt, class, 0, 0xFFFF)
}

// assignClassRange sets the event class of the points of a type from start
// through stop, which is what an ASSIGN_CLASS request naming those points
// asks for. Indexes past the last point are ignored.
func (db *Database) assignClassRange(pt dnp3.PointType, class dnp3.Class, start, stop uint16) {
	db.mu.Lock()
	defer db.mu.Unlock()

	switch pt {
	case dnp3.TypeDataset:
		if db.datasetClasses == nil {
			db.datasetClasses = map[uint16]dnp3.Class{}
		}
		for key := range db.datasets {
			if key.group == 87 && key.index >= start && key.index <= stop {
				db.datasetClasses[key.index] = class
			}
		}
	case dnp3.TypeBinary:
		assignClass(db.binary, class, start, stop)
	case dnp3.TypeDoubleBitBinary:
		assignClass(db.doubleBit, class, start, stop)
	case dnp3.TypeCounter:
		assignClass(db.counter, class, start, stop)
	case dnp3.TypeFrozenCounter:
		assignClass(db.frozen, class, start, stop)
	case dnp3.TypeFrozenAnalog:
		assignClass(db.frozenAnalog, class, start, stop)
	case dnp3.TypeVirtualTerminal:
		assignClass(db.terminal, class, start, stop)
	case dnp3.TypeAnalog:
		assignClass(db.analog, class, start, stop)
	case dnp3.TypeBinaryOutputStatus:
		assignClass(db.binaryOut, class, start, stop)
	case dnp3.TypeAnalogOutputStatus:
		assignClass(db.analogOut, class, start, stop)
	case dnp3.TypeOctetString:
		assignClass(db.octet, class, start, stop)
	}
}

func assignClass[T any](pts []point[T], class dnp3.Class, start, stop uint16) {
	for i := int(start); i <= int(stop) && i < len(pts); i++ {
		pts[i].cfg.Class = class
	}
}

// ---------- Updates ----------

// UpdateBinary sets a binary input, generating an event if the value or its
// quality changed and the point is assigned to an event class.
func (db *Database) UpdateBinary(index uint16, v dnp3.Binary) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.binary, i) {
		return
	}
	p := &db.binary[i]
	changed := p.value.Value != v.Value || p.value.Flags != v.Flags
	p.value = v
	if changed {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeBinary, Index: index,
			Variation: p.cfg.EventVariation, Binary: v, Time: v.Time,
		})
	}
}

// UpdateDoubleBit sets a double-bit binary input.
func (db *Database) UpdateDoubleBit(index uint16, v dnp3.DoubleBitBinary) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.doubleBit, i) {
		return
	}
	p := &db.doubleBit[i]
	changed := p.value.Value != v.Value || p.value.Flags != v.Flags
	p.value = v
	if changed {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeDoubleBitBinary, Index: index,
			Variation: p.cfg.EventVariation, DoubleBit: v, Time: v.Time,
		})
	}
}

// UpdateBinaryOutputStatus sets a binary output's reported state.
func (db *Database) UpdateBinaryOutputStatus(index uint16, v dnp3.BinaryOutputStatus) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.binaryOut, i) {
		return
	}
	p := &db.binaryOut[i]
	changed := p.value.Value != v.Value || p.value.Flags != v.Flags
	p.value = v
	if changed {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeBinaryOutputStatus, Index: index,
			Variation: p.cfg.EventVariation, BinaryOutput: v, Time: v.Time,
		})
	}
}

// UpdateCounter sets a counter.
func (db *Database) UpdateCounter(index uint16, v dnp3.Counter) {
	db.mu.Lock()
	defer db.mu.Unlock()

	db.setCounter(index, v)
}

// setCounter stores a counter value and raises an event if it moved enough.
func (db *Database) setCounter(index uint16, v dnp3.Counter) {
	i := int(index)
	if !present(db.counter, i) {
		return
	}
	p := &db.counter[i]
	flagsChanged := p.value.Flags != v.Flags
	valueChanged := p.value.Value != v.Value
	p.value = v
	if (flagsChanged || valueChanged) && p.shouldReport(float64(v.Value), flagsChanged) {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeCounter, Index: index,
			Variation: p.cfg.EventVariation, Counter: v, Time: v.Time,
		})
	}
}

// UpdateFrozenCounter sets a frozen counter.
func (db *Database) UpdateFrozenCounter(index uint16, v dnp3.FrozenCounter) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if present(db.frozen, int(index)) {
		db.setFrozen(int(index), v, false)
	}
}

// setFrozen stores a frozen counter value and raises an event if it changed,
// or whatever it is when freeze says a freeze produced it. It is shared by
// UpdateFrozenCounter and the freeze functions so the two cannot disagree
// about anything else. The caller holds db.mu.
//
// A freeze is itself the news, unless the database is configured with
// FrozenEventsOnChange. The master asked for a snapshot, and the event
// is how it learns when the snapshot was taken: a counter that has not moved
// since the last freeze is frozen again all the same, at a new time, and
// leaving its event out would make it look as though that point was never
// frozen at all.
func (db *Database) setFrozen(i int, v dnp3.FrozenCounter, freeze bool) {
	p := &db.frozen[i]
	changed := p.value.Value != v.Value || p.value.Flags != v.Flags
	p.value = v
	if changed || freeze {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeFrozenCounter, Index: uint16(i),
			Variation: p.cfg.EventVariation, FrozenCounter: v, Time: v.Time,
		})
	}
}

// UpdateAnalog sets an analog input.
//
// An event is generated when the value moves further than the deadband from
// the value last *reported*, not from the value last stored. Comparing against
// the stored value lets a point drift indefinitely in deadband-sized steps
// without ever reporting — the classic implementation bug, and one that hides
// a slow ramp toward a limit.
func (db *Database) UpdateAnalog(index uint16, v dnp3.Analog) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.analog, i) {
		return
	}
	p := &db.analog[i]
	flagsChanged := p.value.Flags != v.Flags
	p.value = v

	if p.shouldReport(v.Value, flagsChanged) {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeAnalog, Index: index,
			Variation: p.cfg.EventVariation, Analog: v, Time: v.Time,
		})
	}
}

// UpdateAnalogOutputStatus sets an analog output's reported value.
func (db *Database) UpdateAnalogOutputStatus(index uint16, v dnp3.AnalogOutputStatus) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.analogOut, i) {
		return
	}
	p := &db.analogOut[i]
	flagsChanged := p.value.Flags != v.Flags
	p.value = v

	if p.shouldReport(v.Value, flagsChanged) {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeAnalogOutputStatus, Index: index,
			Variation: p.cfg.EventVariation, AnalogOutput: v, Time: v.Time,
		})
	}
}

// shouldReport decides whether an update warrants an event, and records that
// the point has now been reported at least once.
//
// The first-update latch is set unconditionally rather than inside the
// deadband branch. Folding it into a `flagsChanged || exceedsDeadband(...)`
// expression looks equivalent and is not: Go short-circuits, so an update that
// changed the flags never reaches the deadband check, never sets the latch,
// and the *next* update then reports as if it were the first — firing an event
// no matter how small the move. That is a deadband that silently does nothing
// on every other update.
func (p *point[T]) shouldReport(v float64, flagsChanged bool) bool {
	first := !p.hasEvent
	p.hasEvent = true

	if first || flagsChanged {
		p.reported = v
		return true
	}

	// Every comparison against NaN is false, so the deadband check below can
	// neither see a reading become NaN nor recover from one: a point whose
	// last reported value was NaN would never report again. A move into or
	// out of NaN is a change by definition; NaN to NaN is not.
	if nowNaN, wasNaN := math.IsNaN(v), math.IsNaN(p.reported); nowNaN || wasNaN {
		if nowNaN == wasNaN {
			return false
		}
		p.reported = v
		return true
	}

	delta := v - p.reported
	if delta < 0 {
		delta = -delta
	}
	if delta > p.cfg.Deadband {
		p.reported = v
		return true
	}
	return false
}

// raise queues an event if the point is assigned to an event class.
func (db *Database) raise(cfg PointConfig, e Event) {
	if db.events == nil || cfg.Class == dnp3.ClassNone {
		return
	}
	e.Class = cfg.Class
	db.events.Add(e)
}

// RaiseBinaryCommandEvent records that a control was operated on a binary
// output, as a group 13 event, if the point has a command event class.
//
// state is the state the output was commanded to and status the outcome the
// outstation reported for the command.
func (db *Database) RaiseBinaryCommandEvent(index uint16, state bool, status dnp3.CommandStatus, at time.Time) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if !present(db.binaryOut, int(index)) {
		return
	}
	cfg := db.binaryOut[index].cfg
	if cfg.CommandEventClass == dnp3.ClassNone || db.events == nil {
		return
	}
	variation := cfg.CommandEventVariation
	if variation != 1 && variation != 2 {
		variation = 2
	}
	db.events.Add(Event{
		Type: dnp3.TypeBinaryCommandEvent, Index: index, Class: cfg.CommandEventClass,
		Variation: variation, Time: dnp3.Now(at),
		CommandStatus: status, CommandState: state,
	})
}

// RaiseAnalogCommandEvent records that a control was operated on an analog
// output, as a group 43 event, if the point has a command event class.
//
// commandVariation is the group 41 variation the command arrived in, which
// decides the event's width when the point does not name one.
func (db *Database) RaiseAnalogCommandEvent(index uint16, value float64, commandVariation uint8, status dnp3.CommandStatus, at time.Time) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if !present(db.analogOut, int(index)) {
		return
	}
	cfg := db.analogOut[index].cfg
	if cfg.CommandEventClass == dnp3.ClassNone || db.events == nil {
		return
	}
	variation := cfg.CommandEventVariation
	if variation < 1 || variation > 8 {
		// Mirror the command, with a time: g41v1 (int32) -> g43v3, g41v2
		// (int16) -> g43v4, g41v3 (float) -> g43v7, g41v4 (double) -> g43v8.
		switch commandVariation {
		case 2:
			variation = 4
		case 3:
			variation = 7
		case 4:
			variation = 8
		default:
			variation = 3
		}
	}
	db.events.Add(Event{
		Type: dnp3.TypeAnalogCommandEvent, Index: index, Class: cfg.CommandEventClass,
		Variation: variation, Time: dnp3.Now(at),
		CommandStatus: status, CommandValue: value,
	})
}

// UpdateOctetString sets an octet string point.
//
// Octet strings are how a device reports the things that are text rather than
// measurements: a point name, a firmware version, a serial number. Their
// encoding is unusual — the variation number *is* the length — so changing the
// string's length changes the variation the outstation reports it in, which is
// legal and which masters must cope with.
func (db *Database) UpdateOctetString(index uint16, v dnp3.OctetString) {
	db.mu.Lock()
	defer db.mu.Unlock()

	i := int(index)
	if !present(db.octet, i) {
		return
	}
	if len(v) > dnp3.MaxOctetStringLen {
		// The length has to fit a variation number. Truncating loses data, but
		// refusing silently would lose all of it.
		v = v[:dnp3.MaxOctetStringLen]
	}

	p := &db.octet[i]
	changed := !bytes.Equal(p.value, v)
	// A new slice each time: queued events still hold the old one.
	p.value = append(dnp3.OctetString(nil), v...)
	if changed {
		db.raise(p.cfg, Event{
			Type: dnp3.TypeOctetString, Index: index,
			Variation: uint8(len(v)), OctetString: p.value,
		})
	}
}

// ---------- Reads ----------

// Binary returns a binary input and whether the index exists.
func (db *Database) Binary(index uint16) (dnp3.Binary, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.binary, index)
}

// DoubleBit returns a double-bit binary input.
func (db *Database) DoubleBit(index uint16) (dnp3.DoubleBitBinary, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.doubleBit, index)
}

// Counter returns a counter.
func (db *Database) Counter(index uint16) (dnp3.Counter, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.counter, index)
}

// FrozenCounter returns a frozen counter.
func (db *Database) FrozenCounter(index uint16) (dnp3.FrozenCounter, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.frozen, index)
}

// Analog returns an analog input.
func (db *Database) Analog(index uint16) (dnp3.Analog, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.analog, index)
}

// BinaryOutputStatus returns a binary output's state.
func (db *Database) BinaryOutputStatus(index uint16) (dnp3.BinaryOutputStatus, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.binaryOut, index)
}

// AnalogOutputStatus returns an analog output's value.
func (db *Database) AnalogOutputStatus(index uint16) (dnp3.AnalogOutputStatus, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.analogOut, index)
}

func get[T any](pts []point[T], index uint16) (T, PointConfig, bool) {
	var zero T
	i := int(index)
	if !present(pts, i) {
		return zero, PointConfig{}, false
	}
	return pts[i].value, pts[i].cfg, true
}

// OctetString returns an octet string point.
func (db *Database) OctetString(index uint16) (dnp3.OctetString, PointConfig, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return get(db.octet, index)
}

// FreezeCounters copies every counter into its frozen counterpart, which is
// what the freeze function codes do. The frozen values are stamped with the
// current time; see freezeCountersRange.
func (db *Database) FreezeCounters() {
	db.freezeCountersRange(0, 0xFFFF, dnp3.Unsynchronized(time.Now()))
}

// freezeCountersRange freezes the counters from start through stop, which is
// what a freeze request naming those counters asks for. Indexes past the last
// counter are ignored.
//
// A frozen value is a snapshot, and at is when it was taken: the time the
// frozen counter variations that carry one report, rather than whenever the
// running counter last happened to change. Each frozen counter that changes
// raises an event just as an application update would, which is how a
// master polling events learns a freeze produced something new — writing the
// value in place, as this once did, left event-driven masters to discover it
// only by reading the frozen counters outright.
func (db *Database) freezeCountersRange(start, stop uint16, at dnp3.Timestamp) {
	db.freezeRange(start, stop, at, false)
}

// freezeClearCountersRange is freezeCountersRange for FREEZE_CLEAR: each
// counter is reset to zero once its value has been frozen, so the frozen value
// holds what accumulated up to the freeze and the running counter starts over.
func (db *Database) freezeClearCountersRange(start, stop uint16, at dnp3.Timestamp) {
	db.freezeRange(start, stop, at, true)
}

func (db *Database) freezeRange(start, stop uint16, at dnp3.Timestamp, clear bool) {
	db.mu.Lock()
	defer db.mu.Unlock()

	// The two bounds are separate: a counter with no frozen counter of the
	// same index has nothing to freeze into, but FREEZE_CLEAR still clears it.
	for i := int(start); i <= int(stop) && i < len(db.counter); i++ {
		if !present(db.counter, i) {
			continue
		}
		c := db.counter[i].value
		if present(db.frozen, i) {
			db.setFrozen(i, dnp3.FrozenCounter{Value: c.Value, Flags: c.Flags, Time: at}, !db.cfg.FrozenEventsOnChange)
		}
		if clear {
			db.setCounter(uint16(i), dnp3.Counter{Value: 0, Flags: c.Flags, Time: at})
		}
	}
}

// staticGroupVar returns the group and variation a point is reported with for
// a static read.
func staticGroupVar(pt dnp3.PointType, variation uint8) objects.GroupVar {
	var group uint8
	switch pt {
	case dnp3.TypeBinary:
		group = 1
	case dnp3.TypeDoubleBitBinary:
		group = 3
	case dnp3.TypeCounter:
		group = 20
	case dnp3.TypeFrozenCounter:
		group = 21
	case dnp3.TypeFrozenAnalog:
		group = 31
	case dnp3.TypeVirtualTerminal:
		group = 112
	case dnp3.TypeAnalog:
		group = 30
	case dnp3.TypeBinaryOutputStatus:
		group = 10
	case dnp3.TypeAnalogOutputStatus:
		group = 40
	case dnp3.TypeOctetString:
		group = 110
	}
	return objects.GV(group, variation)
}
