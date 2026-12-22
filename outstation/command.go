package outstation

import (
	"bytes"
	"io"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/internal/stack"
	"github.com/dscsystems/go-dnp3/objects"
)

// OperateType says how a command reached the outstation.
//
// The distinction matters to an implementation that logs or authorises
// controls: a direct operate arrived with no prior select, so nothing was
// reserved, and a no-reply operate will get no acknowledgement whatever the
// outcome.
type OperateType uint8

// Operate types.
const (
	// OperateDirect is a DIRECT_OPERATE: execute immediately, answer with the
	// outcome.
	OperateDirect OperateType = iota
	// OperateDirectNoAck is a DIRECT_OPERATE_NR: execute immediately and send
	// no response at all.
	OperateDirectNoAck
	// OperateSelected is an OPERATE following a successful SELECT.
	OperateSelected
)

func (o OperateType) String() string {
	switch o {
	case OperateDirect:
		return "direct-operate"
	case OperateDirectNoAck:
		return "direct-operate-no-reply"
	case OperateSelected:
		return "operate-after-select"
	default:
		return "OperateType(?)"
	}
}

// AnalogOutput is an analog output command, carried as a float64 regardless of
// the variation it arrived in.
//
// The variation is kept because it is information the handler may need — a
// setpoint sent as a 16-bit integer cannot express what one sent as a double
// can — but a handler that does not care can read Value and ignore it.
type AnalogOutput struct {
	Value float64
	// Variation is the group 41 variation the command arrived in: 1 for
	// 32-bit integer, 2 for 16-bit, 3 for single precision, 4 for double.
	Variation uint8
}

// CommandHandler executes controls.
//
// Select is called for a SELECT and must not operate anything: it reports
// whether the outstation *would* accept the command. Operate is called for an
// OPERATE, a DIRECT_OPERATE or a DIRECT_OPERATE_NR, and is the call that
// actually moves the plant.
//
// Both are called from the session goroutine, so a handler that takes a long
// time stalls the protocol. Anything slow belongs behind a queue — but note
// that returning success before the operation completes is a claim the
// outstation cannot take back.
type CommandHandler interface {
	SelectCROB(index uint16, c dnp3.ControlRelayOutputBlock) dnp3.CommandStatus
	OperateCROB(index uint16, c dnp3.ControlRelayOutputBlock, op OperateType) dnp3.CommandStatus

	SelectAnalog(index uint16, v AnalogOutput) dnp3.CommandStatus
	OperateAnalog(index uint16, v AnalogOutput, op OperateType) dnp3.CommandStatus
}

// OutputPoints is implemented by a CommandHandler that says which outputs
// the device has. A command for any other is refused with NOT_SUPPORTED and
// PARAMETER_ERROR, and never reaches the handler.
//
// Without it, the database's output status points stand for the outputs: one
// with four binary output statuses has four binary outputs. A database with no
// output status of the type says nothing either way, and every command for it
// goes to the handler.
type OutputPoints interface {
	// HasOutput reports whether the device has the output: pt is
	// TypeBinaryOutputStatus for a CROB, TypeAnalogOutputStatus for an
	// analog output.
	HasOutput(pt dnp3.PointType, index uint16) bool
}

// RejectingCommandHandler refuses every command with NOT_SUPPORTED.
//
// It is the default, and it is deliberately a refusal rather than a success:
// an outstation whose controls are not wired up must say so, not silently
// report that a breaker operated.
type RejectingCommandHandler struct{}

func (RejectingCommandHandler) SelectCROB(uint16, dnp3.ControlRelayOutputBlock) dnp3.CommandStatus {
	return dnp3.CommandNotSupported
}

func (RejectingCommandHandler) OperateCROB(uint16, dnp3.ControlRelayOutputBlock, OperateType) dnp3.CommandStatus {
	return dnp3.CommandNotSupported
}

func (RejectingCommandHandler) SelectAnalog(uint16, AnalogOutput) dnp3.CommandStatus {
	return dnp3.CommandNotSupported
}

func (RejectingCommandHandler) OperateAnalog(uint16, AnalogOutput, OperateType) dnp3.CommandStatus {
	return dnp3.CommandNotSupported
}

// selection is the state a SELECT leaves behind for the OPERATE that follows.
type selection struct {
	active bool
	// objects is the raw object portion of the select request. The operate
	// must reproduce it exactly.
	objects []byte
	seq     uint8
	expires time.Time
	// source is the master that selected, which alone may operate.
	source uint16
}

// clear discards the selection.
func (s *selection) clear() {
	s.active = false
	s.objects = s.objects[:0]
}

// matches reports whether an operate request corresponds to the live
// selection.
//
// The comparison is over the raw object octets, which is the strictest
// reading of the standard's "same objects" requirement and the right one. A
// looser check — matching only indexes, say — would let an OPERATE trip a
// breaker after a SELECT that named a close, and the whole point of
// select-before-operate is that the operator confirms exactly what was
// proposed.
func (s *selection) matches(objectsRaw []byte, seq uint8, now time.Time) (dnp3.CommandStatus, selectFault) {
	// An expired selection is kept rather than cleared when its window
	// closes, so the late operate can be told why it is refused: TIMEOUT says
	// the select arrived and the operator was too slow, where NO_SELECT would
	// send them looking for a select that went missing. Either way nothing
	// operates.
	switch {
	case !s.active:
		return dnp3.CommandNoSelect, faultNoSelect
	case now.After(s.expires):
		return dnp3.CommandTimeout, faultTimeout
	case seq != nextSeq(s.seq):
		// The operate must be the request immediately after the select.
		// Anything else means a request went missing in between, and the
		// operator may not be acting on what they think they are.
		return dnp3.CommandNoSelect, faultSeqGap
	case !bytes.Equal(s.objects, objectsRaw):
		return dnp3.CommandNoSelect, faultMismatch
	default:
		return dnp3.CommandSuccess, faultNone
	}
}

func nextSeq(s uint8) uint8 { return (s + 1) % app.SeqModulus }

// commandOutcome is the status assigned to one command object.
type commandOutcome struct {
	// index is as the request gave it, which may be wider than any point.
	index  uint32
	status dnp3.CommandStatus

	// What the security events need: the object, and whether the outstation
	// refused it before the handler saw it, and why.
	group, variation uint8
	raw              []byte
	refusal          refusal
}

// onCommand handles SELECT, OPERATE, DIRECT_OPERATE and DIRECT_OPERATE_NR.
//
// The response echoes the request's objects with each status filled in, which
// is how a master learns which point in a multi-command request failed.
func (s *Session) onCommand(w io.Writer, r stack.Received, frag app.Fragment) error {
	now := s.appl.Now()
	fc := frag.Header.Func
	objectsRaw := frag.Raw[frag.Header.Size():]

	// A SELECT reserves; everything else operates.
	if fc == app.FuncSelect {
		return s.onSelect(w, r, frag, objectsRaw, now)
	}

	opType := OperateDirect
	switch fc {
	case app.FuncOperate:
		opType = OperateSelected
	case app.FuncDirectOperateNR:
		opType = OperateDirectNoAck
	}

	// An OPERATE is only honoured against a live, matching selection.
	var selectStatus = dnp3.CommandSuccess
	fault := faultNone
	if opType == OperateSelected {
		if s.sel.active && s.sel.source != r.Source {
			// Another master's selection: it is not this one's to operate,
			// nor to consume.
			selectStatus, fault = dnp3.CommandNoSelect, faultNoSelect
		} else {
			selectStatus, fault = s.sel.matches(objectsRaw, frag.Header.Control.Seq, now)
			// The selection is consumed either way: a failed operate must
			// not leave a reservation an operator could stumble into later.
			s.sel.clear()
		}
	}

	body, outcomes := s.executeCommands(frag, opType, selectStatus, now)
	s.logCommands(fc, opType, outcomes)
	s.auditCommands(r, frag, opType, fault, outcomes)

	if fc.NoReply() || r.Broadcast {
		return nil
	}
	return s.respond(w, r, frag.Header, body)
}

// onSelect reserves the commands without operating anything.
func (s *Session) onSelect(w io.Writer, r stack.Received, frag app.Fragment, objectsRaw []byte, now time.Time) error {
	if s.sel.active {
		s.selectAbandoned(r, now)
	}
	body, outcomes := s.executeCommands(frag, 0, dnp3.CommandSuccess, now)

	allOK := true
	for _, o := range outcomes {
		if !o.status.OK() {
			allOK = false
			break
		}
	}

	if allOK {
		s.sel.active = true
		s.sel.objects = append(s.sel.objects[:0], objectsRaw...)
		s.sel.seq = frag.Header.Control.Seq
		s.sel.source = r.Source
		s.sel.expires = now.Add(s.cfg.SelectTimeout)
	} else {
		s.sel.clear()
	}

	s.logCommands(app.FuncSelect, 0, outcomes)
	s.auditCommands(r, frag, 0, faultNone, outcomes)
	if r.Broadcast {
		return nil
	}
	return s.respond(w, r, frag.Header, body)
}

// executeCommands walks the request's command objects, running each through
// the handler and building the echo response.
//
// selectStatus lets a failed select-before-operate check short-circuit every
// command in the request without touching the handler, which is what keeps a
// stale OPERATE from moving anything.
func (s *Session) executeCommands(
	frag app.Fragment, opType OperateType, selectStatus dnp3.CommandStatus, _ time.Time,
) ([]byte, []commandOutcome) {
	var body []byte
	var outcomes []commandOutcome

	selecting := frag.Header.Func == app.FuncSelect
	// controls counts the command objects across every header, for
	// MaxControlsPerRequest.
	controls := 0

	for _, h := range frag.Objects {
		// Pattern control (g12v2, with its g12v3 mask) operates a set of points
		// named by a bit mask, which is not what a CROB does. Handing a pattern
		// control block to the handler as though it were a CROB would operate
		// the one point it names and call the rest done, so both are refused as
		// objects this outstation does not have. Only g12v1 is a CROB.
		if h.Group == 12 && h.Variation != 1 {
			s.iin = s.iin.Set(app.IINObjectUnknown)
			continue
		}

		d, ok := objects.Lookup(objects.GV(h.Group, h.Variation))
		if !ok || d.Kind != objects.KindCommand {
			s.iin = s.iin.Set(app.IINObjectUnknown)
			continue
		}
		size, ok := d.SizeOctets()
		if !ok || size == 0 {
			s.iin = s.iin.Set(app.IINObjectUnknown)
			continue
		}

		prefixLen := h.Qualifier.IndexPrefix().Octets()
		if !h.Qualifier.IndexPrefix().IsIndex() {
			// A command with no index prefix cannot say which point it means.
			s.iin = s.iin.Set(app.IINParameterError)
			continue
		}

		echo := make([]byte, 0, len(h.Data))
		echoed := 0
		off := 0
		for range int(h.Count()) {
			if off+prefixLen+size > len(h.Data) {
				break
			}
			wide := readPrefix(h.Data[off:], prefixLen)
			raw := h.Data[off+prefixLen : off+prefixLen+size]
			off += prefixLen + size

			// A four-octet prefix can name an index no point has. Narrowing it
			// to uint16 would wrap it onto one that does — a command for point
			// 65541 operating point 5 — so it is refused here, before any
			// handler sees it, the same way a point the device does not have
			// is. Both are a parameter out of range as well as a refusal.
			index := uint16(wide)
			status := selectStatus
			why := refusedNot
			if !status.OK() {
				why = refusedSelect
			}
			controls++
			switch {
			case wide > 0xFFFF || !s.controlExists(h.Group, index):
				status = dnp3.CommandNotSupported
				why = refusedUnknownPoint
				s.iin = s.iin.Set(app.IINParameterError)
			case s.cfg.MaxControlsPerRequest > 0 && controls > s.cfg.MaxControlsPerRequest:
				// The controls past the limit are refused, and the ones within
				// it carried out: TOO_MANY_OPS on each object says exactly
				// which did not happen.
				status = dnp3.CommandTooManyOps
				why = refusedTooMany
			case status.OK():
				if st := s.guardCommand(frag.Header.Func, h.Group, h.Variation, index, raw); !st.OK() {
					status = st
					why = refusedPolicy
					break
				}
				status = s.runCommand(h.Group, h.Variation, index, raw, selecting, opType)
				if !selecting {
					s.recordCommandEvent(h.Group, h.Variation, index, raw, status)
				}
			}
			outcomes = append(outcomes, commandOutcome{index: wide, status: status,
				group: h.Group, variation: h.Variation, raw: raw, refusal: why})

			echo = append(echo, h.Data[off-prefixLen-size:off]...)
			// The status octet is the last of every command object, so
			// overwriting it in place turns the echoed request into the
			// response the master expects.
			echo[len(echo)-1] = byte(status)
			echoed++
		}

		// The count says how many objects follow. A request that ran short
		// of data echoes fewer than it claimed, and repeating its count would
		// have the master read past the end of the header.
		rng := h.Range
		rng.Count = uint32(echoed)
		body = app.AppendObjectHeader(body, app.ObjectHeader{
			Group:     h.Group,
			Variation: h.Variation,
			Qualifier: h.Qualifier,
			Range:     rng,
			Data:      echo,
		})
	}

	return body, outcomes
}

// controlExists reports whether the device has the output a command names,
// as OutputPoints describes.
func (s *Session) controlExists(group uint8, index uint16) bool {
	pt := dnp3.TypeBinaryOutputStatus
	if group == 41 {
		pt = dnp3.TypeAnalogOutputStatus
	}
	if op, ok := s.cmds.(OutputPoints); ok {
		return op.HasOutput(pt, index)
	}
	return s.db.count(pt) == 0 || s.db.has(pt, index)
}

// runCommand decodes one command object and hands it to the handler.
func (s *Session) runCommand(
	group, variation uint8, index uint16, raw []byte, selecting bool, opType OperateType,
) dnp3.CommandStatus {
	switch group {
	case 12:
		if variation != 1 {
			return dnp3.CommandNotSupported
		}
		c := objects.ParseCROB(raw)
		if selecting {
			return s.cmds.SelectCROB(index, c)
		}
		return s.cmds.OperateCROB(index, c, opType)

	case 41:
		v := parseAnalogOutput(variation, raw)
		if selecting {
			return s.cmds.SelectAnalog(index, v)
		}
		return s.cmds.OperateAnalog(index, v, opType)
	}
	return dnp3.CommandNotSupported
}

// recordCommandEvent records an operated control as a group 13 or 43 event.
//
// Only a control that reached the handler is recorded: a SELECT reserves
// nothing and moves nothing, and one refused before the handler saw it — a
// missing selection, an index no point has — never happened as far as the
// device is concerned. What the handler answered is recorded whatever it was,
// since a refused operate is as much part of the record as an accepted one.
func (s *Session) recordCommandEvent(group, variation uint8, index uint16, raw []byte, status dnp3.CommandStatus) {
	now := s.appl.Now()
	switch group {
	case 12:
		if variation != 1 {
			return
		}
		c := objects.ParseCROB(raw)
		state := c.Code.IsClose()
		if !c.Code.IsClose() && !c.Code.IsTrip() {
			state = c.Code.OpType() == dnp3.ControlLatchOn || c.Code.OpType() == dnp3.ControlPulseOn
		}
		s.db.RaiseBinaryCommandEvent(index, state, status, now)
	case 41:
		v := parseAnalogOutput(variation, raw)
		s.db.RaiseAnalogCommandEvent(index, v.Value, variation, status, now)
	}
}

// parseAnalogOutput decodes any of the four group 41 variations into a
// common form.
func parseAnalogOutput(variation uint8, raw []byte) AnalogOutput {
	v := AnalogOutput{Variation: variation}
	switch variation {
	case 1:
		v.Value = float64(objects.ParseAnalogOutputInt32(raw).Value)
	case 2:
		v.Value = float64(objects.ParseAnalogOutputInt16(raw).Value)
	case 3:
		v.Value = float64(objects.ParseAnalogOutputFloat32(raw).Value)
	case 4:
		v.Value = objects.ParseAnalogOutputFloat64(raw).Value
	}
	return v
}

func (s *Session) logCommands(fc app.FuncCode, opType OperateType, outcomes []commandOutcome) {
	for _, o := range outcomes {
		level := "ok"
		if !o.status.OK() {
			level = "rejected"
		}
		s.log.Info("command",
			"func", fc.String(), "operate", opType.String(),
			"index", o.index, "status", o.status.String(), "result", level)
	}
}

// readPrefix reads a little-endian per-object index prefix.
func readPrefix(buf []byte, width int) uint32 {
	switch width {
	case 1:
		return uint32(buf[0])
	case 2:
		return uint32(buf[0]) | uint32(buf[1])<<8
	case 4:
		return uint32(buf[0]) | uint32(buf[1])<<8 | uint32(buf[2])<<16 | uint32(buf[3])<<24
	}
	return 0
}
