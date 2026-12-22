package conformance

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/internal/link"
	"github.com/dscsystems/go-dnp3/outstation"
)

// sparse is a device with gaps in its indexes. They are given out of order and
// with a repeat, which must make no difference.
func sparse() outstation.DatabaseConfig {
	list := func() []uint16 { return []uint16{900, 5, 6, 65535, 5} }
	cfg := outstation.DatabaseConfig{
		Binary: 2, Analog: 1000, DefaultClass: dnp3.Class1,
		Indexes: map[dnp3.PointType][]uint16{},
	}
	for _, pt := range []dnp3.PointType{
		dnp3.TypeAnalog, dnp3.TypeFrozenAnalog, dnp3.TypeCounter, dnp3.TypeBinaryOutputStatus, dnp3.TypeOctetString,
	} {
		cfg.Indexes[pt] = list()
	}
	cfg.Indexes[dnp3.TypeFrozenCounter] = []uint16{6}
	return cfg
}

// staticIndexes lists the point indexes the headers of one group report.
func staticIndexes(f app.Fragment, group uint8) []uint32 {
	var out []uint32
	for _, h := range f.Objects {
		if h.Group == group {
			for i := h.Range.Start; i <= h.Range.Stop; i++ {
				out = append(out, i)
			}
		}
	}
	return out
}

func TestSparseIndexesAreReported(t *testing.T) {
	h := newHarness(t, outstation.Config{Database: sparse()}, nil)
	all := []uint32{5, 6, 900, 65535}
	list := func(group uint8, indexes ...uint16) app.ObjectHeader {
		var data []byte
		for _, i := range indexes {
			data = append(data, byte(i), byte(i>>8))
		}
		return app.ObjectHeader{Group: group, Qualifier: app.MakeQualifier(app.PrefixIndex2, app.RangeCount16),
			Range: app.Range{Spec: app.RangeCount16, Count: uint32(len(indexes))}, Data: data}
	}
	for _, tc := range []struct {
		name  string
		read  app.ObjectHeader
		group uint8
		want  []uint32
		err   bool
	}{
		{"class 0", app.ReadAllObjects(60, 1), 30, all, false},
		{"all analogs", app.ReadAllObjects(30, 0), 30, all, false},
		{"all outputs, packed", app.ReadAllObjects(10, 1), 10, all, false},
		{"all strings", app.ReadAllObjects(110, 0), 110, all, false},
		{"all deadbands", app.ReadAllObjects(34, 0), 34, all, false},
		{"range without a gap", app.ReadRange(30, 0, 5, 6), 30, []uint32{5, 6}, false},
		{"range with gaps", app.ReadRange(30, 0, 0, 900), 30, []uint32{5, 6, 900}, true},
		{"range that is all gap", app.ReadRange(30, 0, 7, 899), 30, nil, true},
		{"listed points", list(30, 900, 5), 30, []uint32{900, 5}, false},
		{"a listed gap", list(30, 5, 7), 30, []uint32{5}, true},
		{"a type with a count", app.ReadAllObjects(1, 0), 1, []uint32{0, 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := h.request(app.FuncRead, tc.read)
			if got := staticIndexes(r, tc.group); !slices.Equal(got, tc.want) {
				t.Errorf("reported points %v, want %v", got, tc.want)
			}
			if got := r.Header.IIN.Has(app.IINParameterError); got != tc.err {
				t.Errorf("IIN = %v, PARAMETER_ERROR should be %v", r.Header.IIN, tc.err)
			}
		})
	}
}

func TestSparseIndexesAreTheOnlyPoints(t *testing.T) {
	rec := &recordingHandler{}
	h := newHarness(t, outstation.Config{Database: sparse()}, rec)
	db := h.out.Database()

	for i, want := range map[uint16]bool{0: false, 5: true, 7: false, 899: false, 900: true, 901: false, 65535: true} {
		if _, _, ok := db.Analog(i); ok != want {
			t.Errorf("analog %d exists = %v, want %v", i, ok, want)
		}
		if ok := db.Configure(dnp3.TypeAnalog, i, outstation.PointConfig{Class: dnp3.Class1}); ok != want {
			t.Errorf("configuring analog %d = %v, want %v", i, ok, want)
		}
	}
	c := db.Counts()
	if c.Analog != 4 || c.Binary != 2 || !slices.Equal(c.Indexes[dnp3.TypeAnalog], []uint16{5, 6, 900, 65535}) {
		t.Errorf("counts = %+v", c)
	}

	// An update of a gap changes nothing and raises nothing.
	h.out.Update(func(db *outstation.Database) {
		db.UpdateAnalog(7, dnp3.Analog{Value: 1, Flags: dnp3.Online})
		db.UpdateAnalog(900, dnp3.Analog{Value: 2, Flags: dnp3.Online})
		db.UpdateCounter(5, dnp3.Counter{Value: 3, Flags: dnp3.Online})
		db.UpdateCounter(6, dnp3.Counter{Value: 4, Flags: dnp3.Online})
	})
	r := h.request(app.FuncRead, app.ReadAllObjects(32, 0))
	if len(r.Objects) != 1 || r.Objects[0].Range.Count != 1 {
		t.Errorf("analog events = %+v, want the one of point 900", r.Objects)
	}

	// Counter 5 has no frozen counter to go to; it is cleared all the same.
	if r := h.request(app.FuncFreezeClear, app.ReadAllObjects(20, 0)); r.Header.IIN.HasAny(app.RequestErrorMask) {
		t.Errorf("freeze: IIN = %v", r.Header.IIN)
	}
	if f, _, _ := db.FrozenCounter(6); f.Value != 4 {
		t.Errorf("frozen counter 6 = %d, want 4", f.Value)
	}
	if v, _, _ := db.Counter(5); v.Value != 0 {
		t.Errorf("counter 5 = %d after a freeze and clear", v.Value)
	}

	// Commands reach the outputs there are, and only those.
	h.request(app.FuncDirectOperate, crobHeader(7, dnp3.ControlLatchOn))
	if rec.operates != 0 {
		t.Error("a command for a gap reached the handler")
	}
	h.request(app.FuncDirectOperate, crobHeader(6, dnp3.ControlLatchOn))
	if rec.operates != 1 {
		t.Error("a command for an output did not reach the handler")
	}
}

// The count a device reports about itself is of the points it has.
func TestSparseIndexesCountAsAttribute(t *testing.T) {
	h := newHarness(t, outstation.Config{Database: sparse()}, nil)
	r := h.request(app.FuncRead, app.ReadRange(0, outstation.AttrAnalogInputCount, 0, 0))
	if len(r.Objects) != 1 || r.Objects[0].Data[len(r.Objects[0].Data)-1] != 4 {
		t.Errorf("analog input count = %+v, want 4", r.Objects)
	}
}

func TestClockSynchronizedFromTheStart(t *testing.T) {
	h := newHarness(t, outstation.Config{Database: smallDB(), Clock: outstation.ClockConfig{Synchronized: true}}, nil)
	needTime := func() bool {
		return h.request(app.FuncRead, app.ReadAllObjects(60, 2)).Header.IIN.Has(app.IINNeedTime)
	}
	if needTime() {
		t.Error("NEED_TIME asserted at the start")
	}
	// A restart is a new start.
	h.request(app.FuncColdRestart)
	if needTime() {
		t.Error("NEED_TIME asserted after a restart")
	}
}

func TestClockSynchronizedStillAsksAfterTheInterval(t *testing.T) {
	h := newHarness(t, outstation.Config{Database: smallDB(), Clock: outstation.ClockConfig{
		Synchronized: true, SyncInterval: 200 * time.Millisecond,
	}}, nil)
	time.Sleep(250 * time.Millisecond)
	if iin := h.request(app.FuncRead, app.ReadAllObjects(60, 2)).Header.IIN; !iin.Has(app.IINNeedTime) {
		t.Errorf("IIN = %v after the sync interval, want NEED_TIME", iin)
	}
}

func TestFrozenEventsOnChange(t *testing.T) {
	for _, onChange := range []bool{false, true} {
		h := newHarness(t, outstation.Config{Database: outstation.DatabaseConfig{
			Counter: 1, FrozenCounter: 1, Analog: 1, FrozenAnalog: 1,
			DefaultClass: dnp3.Class1, FrozenEventsOnChange: onChange,
		}}, nil)
		set := func(v uint32) {
			h.out.Update(func(db *outstation.Database) {
				db.UpdateCounter(0, dnp3.Counter{Value: v, Flags: dnp3.Online})
				db.UpdateAnalog(0, dnp3.Analog{Value: float64(v), Flags: dnp3.Online})
			})
		}
		freeze := func() { h.request(app.FuncImmedFreeze, app.ReadAllObjects(20, 0), app.ReadAllObjects(30, 0)) }
		set(1)
		freeze()
		freeze()
		freeze()
		set(2)
		freeze()

		want := uint32(4)
		if onChange {
			want = 2
		}
		for _, group := range []uint8{23, 33} {
			var got uint32
			for _, o := range h.request(app.FuncRead, app.ReadAllObjects(group, 0)).Objects {
				got += o.Range.Count
			}
			if got != want {
				t.Errorf("on change %v: %d events of group %d, want %d", onChange, got, group, want)
			}
		}
	}
}

// observingApp records what the optional observers are told.
type observingApp struct {
	outstation.NopApplication
	mu         sync.Mutex
	links      []uint16
	broadcasts []outstation.Broadcast
}

func (a *observingApp) LinkStatusRequested(source uint16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.links = append(a.links, source)
}

func (a *observingApp) BroadcastReceived(b outstation.Broadcast) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.broadcasts = append(a.broadcasts, b)
}

func (a *observingApp) seen() ([]uint16, []outstation.Broadcast) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.links), slices.Clone(a.broadcasts)
}

func TestApplicationObservesLinkStatusAndBroadcasts(t *testing.T) {
	for name, auth := range map[string]*outstation.SecureAuthenticationConfig{
		"plain":                 nil,
		"secure authentication": {Users: map[uint16][]byte{1: updateKey}},
	} {
		t.Run(name, func(t *testing.T) {
			a := &observingApp{}
			h := newHarnessWithApp(t, outstation.Config{Database: smallDB(), SecureAuthentication: auth}, a)

			frame, err := link.Encode(nil, link.Header{
				Control: link.Control{Dir: true, Prm: true, Func: link.FuncRequestLinkStatus},
				Dest:    outstationAddr, Src: masterAddr,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.conn.Write(frame); err != nil {
				t.Fatal(err)
			}
			// An ordinary request in between must not be reported as either.
			h.request(app.FuncRead, app.ReadAllObjects(60, 1))
			h.sendTo(link.BroadcastNoConfirm, app.FuncImmedFreezeNR, app.ReadAllObjects(20, 0))
			waitFor(t, func() bool { _, b := a.seen(); return len(b) > 0 })

			links, broadcasts := a.seen()
			if !slices.Equal(links, []uint16{masterAddr}) {
				t.Errorf("link status requests from %v, want one from %d", links, masterAddr)
			}
			want := outstation.Broadcast{Source: masterAddr, Dest: link.BroadcastNoConfirm, Function: uint8(app.FuncImmedFreezeNR)}
			if !slices.Equal(broadcasts, []outstation.Broadcast{want}) {
				t.Errorf("broadcasts %+v, want %+v", broadcasts, want)
			}
		})
	}
}
