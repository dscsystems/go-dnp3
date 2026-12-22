package outstation

import (
	"encoding/binary"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/objects"
)

// staticTypes is the order a class 0 response reports point types in. It
// matches the group numbering, which is what masters and analysers expect to
// see.
var staticTypes = []dnp3.PointType{
	dnp3.TypeBinary,
	dnp3.TypeDoubleBitBinary,
	dnp3.TypeBinaryOutputStatus,
	dnp3.TypeCounter,
	dnp3.TypeFrozenCounter,
	dnp3.TypeAnalog,
	dnp3.TypeFrozenAnalog,
	dnp3.TypeAnalogOutputStatus,
	dnp3.TypeOctetString,
}

// responseBuilder accumulates object headers into fragments, starting a new
// fragment when the current one fills.
//
// Multi-fragment responses are the normal case for an integrity poll: a
// thousand analog points do not fit in 2048 octets, so the response is a
// series of fragments the master confirms one at a time.
type responseBuilder struct {
	max       int
	fragments [][]byte
	cur       []byte
	ctx       objects.Context
}

func newResponseBuilder(maxFragment int, ctx objects.Context) *responseBuilder {
	if maxFragment <= 0 {
		maxFragment = app.DefaultMaxFragment
	}
	return &responseBuilder{max: maxFragment, ctx: ctx}
}

// room returns how many octets remain in the current fragment, leaving space
// for the response header that will be prepended.
func (b *responseBuilder) room() int {
	return b.max - app.ResponseHeaderSize - len(b.cur)
}

// flush ends the current fragment.
func (b *responseBuilder) flush() {
	if len(b.cur) > 0 {
		b.fragments = append(b.fragments, b.cur)
		b.cur = nil
	}
}

// add appends an object header, starting a new fragment if it does not fit.
func (b *responseBuilder) add(h app.ObjectHeader) {
	if h.Size() > b.room() && len(b.cur) > 0 {
		b.flush()
	}
	b.cur = app.AppendObjectHeader(b.cur, h)
}

// done returns every accumulated fragment body. A response with no objects
// still produces one empty body, because an empty response is a real answer.
func (b *responseBuilder) done() [][]byte {
	b.flush()
	if len(b.fragments) == 0 {
		return [][]byte{nil}
	}
	return b.fragments
}

// ---------- Static data ----------

// buildStaticRange appends the points of one type over an index range.
//
// It emits a header per contiguous run that fits the current fragment, so a
// range spanning a fragment boundary is split into two headers rather than
// being truncated.
func (s *Session) buildStaticRange(b *responseBuilder, pt dnp3.PointType, variation uint8, start, stop uint16) {
	s.db.eachRun(pt, start, stop, func(start, stop uint16) {
		if pt == dnp3.TypeOctetString {
			s.buildOctetStrings(b, start, stop)
			return
		}
		s.buildStaticPoints(b, pt, variation, start, stop)
	})
}

// buildStaticPoints is buildStaticRange for points that all exist.
func (s *Session) buildStaticPoints(b *responseBuilder, pt dnp3.PointType, variation uint8, start, stop uint16) {
	// Each point is reported in the variation reportVariation picks for it,
	// which can differ from one point to the next. An object header carries
	// exactly one variation, so points that disagree cannot share one: the
	// range is reported as runs of consecutive points that agree, each under
	// its own header.
	//
	// Resolving the variation once from the first point and applying it to the
	// rest reports every later point in a variation it did not ask for. For a
	// float analog following an integer one, that means through the integer
	// codec, and the master reads back a truncated value it has no way to
	// know is wrong.
	//
	// The loop runs on int so a range ending at 0xFFFF cannot wrap.
	for idx := int(start); idx <= int(stop); {
		v, ok := s.reportVariation(pt, variation, uint16(idx))
		if !ok {
			return
		}
		end := idx
		for end < int(stop) {
			next, ok := s.reportVariation(pt, variation, uint16(end+1))
			if !ok || next != v {
				break
			}
			end++
		}
		s.buildStaticRun(b, pt, v, uint16(idx), uint16(end))
		idx = end + 1
	}
}

// forEachPointRun calls fn for each run of consecutive point indexes a
// request header names, and reports whether the header names points in a
// form the outstation understands:
//
//   - all objects: every point;
//   - a start-stop range: that range;
//   - a count with an index prefix: the listed indexes, consecutive ones
//     merged into a single run.
//
// A count with no index prefix says how many points but not which, and is
// left to the caller. Indexes above the 16-bit point space name no point: a
// range starting there is empty, one ending there stops at the top, and a
// listed one is skipped. Narrowing them to uint16 instead would wrap each onto
// a point that does exist.
func forEachPointRun(h app.ObjectHeader, fn func(start, stop uint16)) bool {
	spec := h.Range.Spec
	switch {
	case spec == app.RangeAllObjects:
		fn(0, 0xFFFF)

	case spec.IsStartStop():
		if h.Range.Start <= 0xFFFF {
			fn(uint16(h.Range.Start), uint16(min(h.Range.Stop, 0xFFFF)))
		}

	case spec.IsCount() && h.Qualifier.IndexPrefix().IsIndex():
		width := h.Qualifier.IndexPrefix().Octets()
		var first, last uint32
		open := false
		for off := 0; off+width <= len(h.Data); off += width {
			idx := readPrefix(h.Data[off:], width)
			switch {
			case idx > 0xFFFF:
				continue
			case open && idx == last+1:
				last = idx
				continue
			}
			if open {
				fn(uint16(first), uint16(last))
			}
			first, last, open = idx, idx, true
		}
		if open {
			fn(uint16(first), uint16(last))
		}

	default:
		return false
	}
	return true
}

// checkStaticRead sets the indication a read of static points earns when it
// names points the device does not have: OBJECT_UNKNOWN when it has none of
// the type at all, PARAMETER_ERROR when the range or the listed indexes name
// one that is missing. The points that do exist are reported regardless; the
// indication is what tells the master the rest were not left out by accident.
func (s *Session) checkStaticRead(pt dnp3.PointType, h app.ObjectHeader) {
	if s.db.count(pt) == 0 {
		s.iin = s.iin.Set(app.IINObjectUnknown)
		return
	}
	if s.db.namesMissing(pt, h) {
		s.iin = s.iin.Set(app.IINParameterError)
	}
}

// checkNamedPoints is checkStaticRead for a request that acts on points: all
// objects names whatever there is, which may be nothing.
func (s *Session) checkNamedPoints(pt dnp3.PointType, h app.ObjectHeader) {
	if h.Range.Spec != app.RangeAllObjects {
		s.checkStaticRead(pt, h)
	}
}

// namesMissing reports whether a request header names a point the database
// does not have. All objects names only the points there are, and a count
// without an index prefix names none in particular.
func (db *Database) namesMissing(pt dnp3.PointType, h app.ObjectHeader) bool {
	spec := h.Range.Spec
	switch {
	case spec.IsStartStop():
		if h.Range.Start > h.Range.Stop || h.Range.Stop >= uint32(db.extent(pt)) {
			return true
		}
		// The range has a gap unless its points make one run covering it.
		missing := true
		db.eachRun(pt, uint16(h.Range.Start), uint16(h.Range.Stop), func(start, stop uint16) {
			if uint32(start) == h.Range.Start && uint32(stop) == h.Range.Stop {
				missing = false
			}
		})
		return missing
	case spec.IsCount() && h.Qualifier.IndexPrefix().IsIndex():
		width := h.Qualifier.IndexPrefix().Octets()
		for off := 0; off+width <= len(h.Data); off += width {
			if index := readPrefix(h.Data[off:], width); index > 0xFFFF || !db.has(pt, uint16(index)) {
				return true
			}
		}
	}
	return false
}

// reportVariation returns the variation to report a static point in, for a
// read that asked for requested: that, or for variation zero the one the
// point is configured with.
//
// A variation without flags is only for a point whose flags are normal, which
// is what leaving them out says. A point that is offline, or forced, or
// restarting is reported in the matching variation with flags instead, or the
// master would read its value as good.
func (s *Session) reportVariation(pt dnp3.PointType, requested uint8, index uint16) (uint8, bool) {
	v, flags, ok := s.staticPoint(pt, index)
	if !ok {
		return 0, false
	}
	if requested != 0 {
		v = requested
	}
	if flagged, has := withFlags[pt][v]; has && flags != dnp3.Online {
		v = flagged
	}
	return v, true
}

// withFlags maps each static variation without flags to the one that carries
// the same value with them.
var withFlags = map[dnp3.PointType]map[uint8]uint8{
	dnp3.TypeBinary:             {1: 2},
	dnp3.TypeDoubleBitBinary:    {1: 2},
	dnp3.TypeBinaryOutputStatus: {1: 2},
	dnp3.TypeCounter:            {5: 1, 6: 2},
	dnp3.TypeFrozenCounter:      {9: 1, 10: 2},
	dnp3.TypeAnalog:             {3: 1, 4: 2},
	dnp3.TypeFrozenAnalog:       {5: 1, 6: 2},
}

// staticPoint returns the static variation a point is configured to be
// reported in, and its flags.
func (s *Session) staticPoint(pt dnp3.PointType, index uint16) (uint8, dnp3.Flags, bool) {
	var flags dnp3.Flags
	var cfg PointConfig
	var ok bool
	switch pt {
	// A binary's flags octet carries its state in the top bit, and a double
	// bit's in the top two; a value parsed off the wire keeps them there, and
	// they say nothing about whether the point is normal.
	case dnp3.TypeBinary:
		var v dnp3.Binary
		v, cfg, ok = s.db.Binary(index)
		flags = v.Flags &^ dnp3.StateBit
	case dnp3.TypeDoubleBitBinary:
		var v dnp3.DoubleBitBinary
		v, cfg, ok = s.db.DoubleBit(index)
		flags = v.Flags & 0x3F
	case dnp3.TypeCounter:
		var v dnp3.Counter
		v, cfg, ok = s.db.Counter(index)
		flags = v.Flags
	case dnp3.TypeFrozenCounter:
		var v dnp3.FrozenCounter
		v, cfg, ok = s.db.FrozenCounter(index)
		flags = v.Flags
	case dnp3.TypeFrozenAnalog:
		var v dnp3.Analog
		v, cfg, ok = s.db.FrozenAnalog(index)
		flags = v.Flags
	case dnp3.TypeAnalog:
		var v dnp3.Analog
		v, cfg, ok = s.db.Analog(index)
		flags = v.Flags
	case dnp3.TypeBinaryOutputStatus:
		var v dnp3.BinaryOutputStatus
		v, cfg, ok = s.db.BinaryOutputStatus(index)
		flags = v.Flags &^ dnp3.StateBit
	case dnp3.TypeAnalogOutputStatus:
		var v dnp3.AnalogOutputStatus
		v, cfg, ok = s.db.AnalogOutputStatus(index)
		flags = v.Flags
	}
	return cfg.StaticVariation, flags, ok
}

// buildStaticRun reports points start through stop, all in one variation,
// splitting across fragments as the space in each allows.
func (s *Session) buildStaticRun(b *responseBuilder, pt dnp3.PointType, variation uint8, start, stop uint16) {
	gv := staticGroupVar(pt, variation)
	if bits := packedBits(gv); bits > 0 {
		s.buildPackedRun(b, pt, gv, bits, start, stop)
		return
	}
	d, ok := objects.Lookup(gv)
	if !ok {
		return
	}
	size, ok := d.SizeOctets()
	if !ok || size == 0 {
		return
	}

	// Indexes are carried as int: stepping a uint16 past a run that ends at
	// 0xFFFF wraps it to zero, and the loop never terminates.
	for idx := int(start); idx <= int(stop); {
		// How many points fit in what is left of the fragment, after the
		// header and its range field.
		const headerOverhead = app.ObjectHeaderSize + 4 // worst-case 16-bit range
		avail := b.room() - headerOverhead
		if avail < size {
			b.flush()
			avail = b.room() - headerOverhead
			if avail < size {
				return // a single object does not fit an empty fragment
			}
		}

		runLen := min(avail/size, int(stop)-idx+1)
		last := idx + runLen - 1

		data := make([]byte, 0, runLen*size)
		for i := idx; i <= last; i++ {
			data = s.encodeStatic(data, pt, gv, uint16(i), b.ctx)
		}

		b.add(rangeObjectHeader(gv, uint16(idx), uint16(last), data))
		idx = last + 1
	}
}

// packedBits returns how many bits a point takes in a bit-packed variation,
// or zero for one that is not.
func packedBits(gv objects.GroupVar) int {
	switch gv {
	case objects.GV(1, 1), objects.GV(10, 1):
		return 1
	case objects.GV(3, 1):
		return 2
	}
	return 0
}

// buildPackedRun is buildStaticRun for a bit-packed variation, whose points
// share octets: the unit of encoding is the range, not the object, so a run
// is sized in bits.
func (s *Session) buildPackedRun(b *responseBuilder, pt dnp3.PointType, gv objects.GroupVar, bits int, start, stop uint16) {
	const headerOverhead = app.ObjectHeaderSize + 4 // worst-case 16-bit range
	for idx := int(start); idx <= int(stop); {
		capacity := (b.room() - headerOverhead) * 8 / bits
		if capacity < 1 {
			b.flush()
			capacity = (b.room() - headerOverhead) * 8 / bits
			if capacity < 1 {
				return
			}
		}
		last := min(idx+capacity-1, int(stop))

		var data []byte
		if pt == dnp3.TypeDoubleBitBinary {
			values := make([]dnp3.DoubleBit, 0, last-idx+1)
			for i := idx; i <= last; i++ {
				v, _, _ := s.db.DoubleBit(uint16(i))
				values = append(values, v.Value)
			}
			data = objects.AppendPackedDoubleBit(nil, values)
		} else {
			values := make([]bool, 0, last-idx+1)
			for i := idx; i <= last; i++ {
				if pt == dnp3.TypeBinaryOutputStatus {
					v, _, _ := s.db.BinaryOutputStatus(uint16(i))
					values = append(values, v.Value)
				} else {
					v, _, _ := s.db.Binary(uint16(i))
					values = append(values, v.Value)
				}
			}
			data = objects.AppendPackedBinary(nil, values)
		}

		b.add(rangeObjectHeader(gv, uint16(idx), uint16(last), data))
		idx = last + 1
	}
}

// encodeStatic appends one point's static encoding.
func (s *Session) encodeStatic(dst []byte, pt dnp3.PointType, gv objects.GroupVar, index uint16, ctx objects.Context) []byte {
	switch pt {
	case dnp3.TypeBinary:
		v, _, _ := s.db.Binary(index)
		if c, ok := objects.BinaryCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeDoubleBitBinary:
		v, _, _ := s.db.DoubleBit(index)
		if c, ok := objects.DoubleBitCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeCounter:
		v, _, _ := s.db.Counter(index)
		if c, ok := objects.CounterCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeFrozenCounter:
		v, _, _ := s.db.FrozenCounter(index)
		if c, ok := objects.FrozenCounterCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeFrozenAnalog:
		v, _, _ := s.db.FrozenAnalog(index)
		if c, ok := objects.AnalogCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeAnalog:
		v, _, _ := s.db.Analog(index)
		if c, ok := objects.AnalogCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeBinaryOutputStatus:
		v, _, _ := s.db.BinaryOutputStatus(index)
		if c, ok := objects.BinaryOutputCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	case dnp3.TypeAnalogOutputStatus:
		v, _, _ := s.db.AnalogOutputStatus(index)
		if c, ok := objects.AnalogOutputCodec(gv); ok {
			return c.Write(dst, v, ctx)
		}
	}
	return dst
}

func typeCount(c DatabaseConfig, pt dnp3.PointType) int {
	switch pt {
	case dnp3.TypeBinary:
		return c.Binary
	case dnp3.TypeDoubleBitBinary:
		return c.DoubleBitBinary
	case dnp3.TypeCounter:
		return c.Counter
	case dnp3.TypeFrozenCounter:
		return c.FrozenCounter
	case dnp3.TypeFrozenAnalog:
		return c.FrozenAnalog
	case dnp3.TypeAnalog:
		return c.Analog
	case dnp3.TypeBinaryOutputStatus:
		return c.BinaryOutputStatus
	case dnp3.TypeAnalogOutputStatus:
		return c.AnalogOutputStatus
	case dnp3.TypeOctetString:
		return c.OctetString
	case dnp3.TypeVirtualTerminal:
		return c.VirtualTerminal
	}
	return 0
}

// rangeObjectHeader builds a header addressing an inclusive index range,
// choosing the narrowest range encoding that fits.
func rangeObjectHeader(gv objects.GroupVar, start, stop uint16, data []byte) app.ObjectHeader {
	spec := app.RangeStartStop16
	if stop <= 0xFF {
		spec = app.RangeStartStop8
	}
	return app.ObjectHeader{
		Group:     gv.Group,
		Variation: gv.Variation,
		Qualifier: app.MakeQualifier(app.PrefixNone, spec),
		Range: app.Range{
			Spec:  spec,
			Start: uint32(start),
			Stop:  uint32(stop),
			Count: uint32(stop-start) + 1,
		},
		Data: data,
	}
}

// buildOctetStrings appends octet string points.
//
// These need their own path because the variation number *is* the string's
// length: two points of different lengths cannot share an object header, so a
// range is emitted as one header per run of equal-length strings. Forcing them
// through the fixed-size path would report every string at one length and
// truncate or pad the rest.
func (s *Session) buildOctetStrings(b *responseBuilder, start, stop uint16) {
	if start > stop {
		return
	}

	// Indexes are carried as int for the same reason as in buildStaticRun:
	// stepping a uint16 past 0xFFFF wraps it to zero and the loop never ends.
	// Here the run arithmetic can also overflow well before the top — idx plus
	// a fragment's worth of strings passes 0xFFFF once idx is past about
	// 63,500 — which would put the end of a run before its start.
	for idx := int(start); idx <= int(stop); {
		v, _, ok := s.db.OctetString(uint16(idx))
		if !ok {
			return
		}
		// A zero-length string cannot be encoded: variation zero means "any
		// length" in a request and is not a valid response variation.
		length := max(len(v), 1)

		// Collect the run of following points with the same length.
		last := idx
		for last < int(stop) {
			next, _, ok := s.db.OctetString(uint16(last + 1))
			if !ok || max(len(next), 1) != length {
				break
			}
			last++
		}

		const headerOverhead = app.ObjectHeaderSize + 4
		for idx <= last {
			avail := b.room() - headerOverhead
			if avail < length {
				b.flush()
				avail = b.room() - headerOverhead
				if avail < length {
					return
				}
			}
			runEnd := min(idx+avail/length-1, last)

			data := make([]byte, 0, (runEnd-idx+1)*length)
			for i := idx; i <= runEnd; i++ {
				str, _, _ := s.db.OctetString(uint16(i))
				data = appendOctetString(data, str, length)
			}

			b.add(rangeObjectHeader(objects.GV(110, uint8(length)), uint16(idx), uint16(runEnd), data))
			idx = runEnd + 1
		}
	}
}

// appendOctetString writes one string padded or truncated to length, which the
// fixed-length variation requires.
func appendOctetString(dst []byte, v dnp3.OctetString, length int) []byte {
	if len(v) > length {
		v = v[:length]
	}
	dst = append(dst, v...)
	for range length - len(v) {
		dst = append(dst, 0)
	}
	return dst
}

// ---------- Events ----------

// eventGroup returns the group an event of a point type is reported in.
func eventGroup(pt dnp3.PointType) uint8 {
	switch pt {
	case dnp3.TypeBinary:
		return 2
	case dnp3.TypeDoubleBitBinary:
		return 4
	case dnp3.TypeBinaryOutputStatus:
		return 11
	case dnp3.TypeCounter:
		return 22
	case dnp3.TypeFrozenCounter:
		return 23
	case dnp3.TypeFrozenAnalog:
		return 33
	case dnp3.TypeDataset:
		return 88
	case dnp3.TypeSecurityStatistic:
		return 122
	case dnp3.TypeVirtualTerminal:
		return 113
	case dnp3.TypeAnalog:
		return 32
	case dnp3.TypeAnalogOutputStatus:
		return 42
	case dnp3.TypeOctetString:
		return 111
	case dnp3.TypeBinaryCommandEvent:
		return 13
	case dnp3.TypeAnalogCommandEvent:
		return 43
	}
	return 0
}

// eventTypeForGroup maps an event group to the kind of event it reports, and
// says whether it is one.
func eventTypeForGroup(group uint8) (dnp3.PointType, bool) {
	switch group {
	case 2:
		return dnp3.TypeBinary, true
	case 4:
		return dnp3.TypeDoubleBitBinary, true
	case 11:
		return dnp3.TypeBinaryOutputStatus, true
	case 13:
		return dnp3.TypeBinaryCommandEvent, true
	case 22:
		return dnp3.TypeCounter, true
	case 23:
		return dnp3.TypeFrozenCounter, true
	case 33:
		return dnp3.TypeFrozenAnalog, true
	case 88:
		return dnp3.TypeDataset, true
	case 122:
		return dnp3.TypeSecurityStatistic, true
	case 113:
		return dnp3.TypeVirtualTerminal, true
	case 32:
		return dnp3.TypeAnalog, true
	case 42:
		return dnp3.TypeAnalogOutputStatus, true
	case 43:
		return dnp3.TypeAnalogCommandEvent, true
	case 111:
		return dnp3.TypeOctetString, true
	}
	return dnp3.TypeUnknown, false
}

// buildEvents appends event objects for the selected events, and returns the
// ones it could not encode at all: a variation with no encoding, or an object
// larger than an empty fragment. Those can never be sent, and the caller has
// to take them out of the selection — otherwise confirming the response would
// delete them as though the master had received them.
//
// Events carry per-object index prefixes because the points that changed are
// not contiguous, and they are grouped into runs sharing a group and variation
// so a burst of analog changes becomes one header rather than fifty.
func (s *Session) buildEvents(b *responseBuilder, events []Event) (unsent []Event) {
	for i := 0; i < len(events); {
		if events[i].Type == dnp3.TypeDataset {
			h, err := app.FreeFormat(88, 1, events[i].Dataset)
			if err == nil && h.Size()+app.ResponseHeaderSize <= b.max {
				b.add(h)
			} else {
				unsent = append(unsent, events[i])
			}
			i++
			continue
		}
		gv := objects.GV(eventGroup(events[i].Type), events[i].Variation)

		// An octet string's size is its variation, not a table lookup: group
		// 111 has no descriptor row for a length to find. Consulting the
		// registry first would silently drop every string event.
		var size int
		relative := false
		if events[i].Type == dnp3.TypeOctetString || events[i].Type == dnp3.TypeVirtualTerminal {
			size = int(gv.Variation)
		} else {
			d, ok := objects.Lookup(gv)
			if ok {
				size, _ = d.SizeOctets()
				relative = d.RelativeTime
			}
		}
		if size == 0 {
			unsent = append(unsent, events[i])
			i++
			continue
		}

		// Collect the run of consecutive events sharing this encoding.
		j := i
		for j < len(events) &&
			eventGroup(events[j].Type) == gv.Group &&
			events[j].Variation == gv.Variation {
			j++
		}

		// Each event carries its point index as a prefix, and the prefix has to
		// be wide enough for every index in the run. A one-octet prefix holds
		// only 0-255: writing index 300 into it reports the event against
		// point 44, and the master has no way to know. One octet is kept where
		// it fits, which is the common case and the smaller encoding; a run
		// reaching past 255 moves to two octets, and so to a two-octet count.
		prefix, spec, maxCount := app.PrefixIndex1, app.RangeCount8, 0xFF
		for k := i; k < j; k++ {
			if events[k].Index > 0xFF {
				prefix, spec, maxCount = app.PrefixIndex2, app.RangeCount16, 0xFFFF
				break
			}
		}
		prefixLen := prefix.Octets()
		perObject := prefixLen + size
		headerOverhead := app.ObjectHeaderSize + spec.Octets()

		// A relative-time event is an offset from a common time of occurrence,
		// and the offset means nothing without the group 51 object it is
		// measured from — in the same fragment, since a master resolves each
		// fragment on its own. So the base travels with every header of
		// relative events, and the room for it is reserved with the header's so
		// the two can never be split across a fragment boundary.
		ctoSize := 0
		if relative {
			ctoSize = s.ctoHeader(time.Time{}).Size()
		}

		for i < j {
			avail := b.room() - ctoSize - headerOverhead
			if avail < perObject {
				b.flush()
				avail = b.room() - ctoSize - headerOverhead
				if avail < perObject {
					unsent = append(unsent, events[i:j]...)
					i = j
					break
				}
			}

			runLen := min(avail/perObject, j-i, maxCount)
			ctx := b.ctx
			if relative {
				// The base is the first event's time, so its own offset is
				// zero, and the run stops at the first event too far past it
				// for sixteen bits of milliseconds (or before it, which an
				// unsigned offset cannot say). That event starts a new base.
				base := s.eventBase(events[i])
				runLen = min(runLen, eventsWithinWindow(events[i:i+runLen], base))
				ctx = ctx.WithCTO(base)
				b.add(s.ctoHeader(base))
			}

			data := make([]byte, 0, runLen*perObject)
			for k := range runLen {
				e := events[i+k]
				if prefixLen == 1 {
					data = append(data, byte(e.Index))
				} else {
					data = binary.LittleEndian.AppendUint16(data, e.Index)
				}
				data = s.encodeEvent(data, gv, e, ctx)
			}

			b.add(app.ObjectHeader{
				Group:     gv.Group,
				Variation: gv.Variation,
				Qualifier: app.MakeQualifier(prefix, spec),
				Range:     app.Range{Spec: spec, Count: uint32(runLen)},
				Data:      data,
			})
			i += runLen
		}
	}
	return unsent
}

// encodeEvent appends one event's object encoding.
func (s *Session) encodeEvent(dst []byte, gv objects.GroupVar, e Event, ctx objects.Context) []byte {
	switch e.Type {
	case dnp3.TypeBinary:
		if c, ok := objects.BinaryCodec(gv); ok {
			return c.Write(dst, e.Binary, ctx)
		}
	case dnp3.TypeDoubleBitBinary:
		if c, ok := objects.DoubleBitCodec(gv); ok {
			return c.Write(dst, e.DoubleBit, ctx)
		}
	case dnp3.TypeCounter:
		if c, ok := objects.CounterCodec(gv); ok {
			return c.Write(dst, e.Counter, ctx)
		}
	case dnp3.TypeFrozenCounter:
		if c, ok := objects.FrozenCounterCodec(gv); ok {
			return c.Write(dst, e.FrozenCounter, ctx)
		}
	case dnp3.TypeFrozenAnalog:
		if c, ok := objects.AnalogCodec(gv); ok {
			return c.Write(dst, e.FrozenAnalog, ctx)
		}
	case dnp3.TypeAnalog:
		if c, ok := objects.AnalogCodec(gv); ok {
			return c.Write(dst, e.Analog, ctx)
		}
	case dnp3.TypeBinaryOutputStatus:
		if c, ok := objects.BinaryOutputCodec(gv); ok {
			return c.Write(dst, e.BinaryOutput, ctx)
		}
	case dnp3.TypeAnalogOutputStatus:
		if c, ok := objects.AnalogOutputCodec(gv); ok {
			return c.Write(dst, e.AnalogOutput, ctx)
		}
	case dnp3.TypeSecurityStatistic:
		dst = append(dst, byte(dnp3.Online), 0, 0)
		dst = binary.LittleEndian.AppendUint32(dst, e.SecurityStatistic)
		if gv.Variation == 2 {
			dst = objects.AppendTime48(dst, e.Time)
		}
		return dst
	case dnp3.TypeOctetString, dnp3.TypeVirtualTerminal:
		return appendOctetString(dst, e.OctetString, int(gv.Variation))
	case dnp3.TypeBinaryCommandEvent, dnp3.TypeAnalogCommandEvent:
		return objects.AppendCommandEvent(dst, gv.Group, gv.Variation, dnp3.CommandEvent{
			Status: e.CommandStatus, Analog: e.Type == dnp3.TypeAnalogCommandEvent,
			State: e.CommandState, Value: e.CommandValue, Time: e.Time,
		})
	}
	return dst
}

// ctoHeader builds the group 51 object that carries a common time of
// occurrence: variation 1 when the outstation's clock is synchronised and 2
// when it is not, which is how a master learns how far to trust the relative
// times that follow.
func (s *Session) ctoHeader(base time.Time) app.ObjectHeader {
	variation := uint8(2)
	if s.synchronized {
		variation = 1
	}
	return app.ObjectHeader{
		Group: 51, Variation: variation,
		Qualifier: app.MakeQualifier(app.PrefixNone, app.RangeCount8),
		Range:     app.Range{Spec: app.RangeCount8, Count: 1},
		Data:      objects.AppendTime48(nil, dnp3.Timestamp{Time: base}),
	}
}

// eventBase picks the common time of occurrence for a run of relative-time
// events starting at e: the event's own time, to the millisecond the encoding
// can carry. An event that carries no time has nothing to anchor to, so the
// current time is used rather than the epoch.
func (s *Session) eventBase(e Event) time.Time {
	if !e.Time.IsValid() {
		return s.appl.Now().Truncate(time.Millisecond)
	}
	return e.Time.Time.Truncate(time.Millisecond)
}

// eventsWithinWindow returns how many of events, from the front, can be
// expressed as a sixteen-bit millisecond offset from base. An event with no
// time is expressed as the base itself. It is always at least one: the run's
// first event is its own base.
func eventsWithinWindow(events []Event, base time.Time) int {
	for n, e := range events {
		if !e.Time.IsValid() {
			continue
		}
		if d := e.Time.Time.Sub(base).Milliseconds(); d < 0 || d > 0xFFFF {
			return max(n, 1)
		}
	}
	return len(events)
}
