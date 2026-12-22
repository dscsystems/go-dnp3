package dnp3_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/master"
	"github.com/dscsystems/go-dnp3/objects"
	"github.com/dscsystems/go-dnp3/outstation"
)

// managed starts a pair whose outstation has the given configuration.
func managed(t *testing.T, cfg outstation.Config) (*master.Session, *outstation.Session, context.Context) {
	t.Helper()
	mch, och := channel.Pipe()
	cfg.LocalAddr, cfg.RemoteAddr = 10, 1
	out := outstation.New(cfg, nil, nil)
	m := master.New(master.Config{LocalAddr: 1, RemoteAddr: 10, ResponseTimeout: 2 * time.Second}, newCollector())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { _ = out.Run(ctx, och) })
	wg.Go(func() { _ = m.Run(ctx, mch) })
	t.Cleanup(func() {
		cancel()
		_ = mch.Close()
		_ = och.Close()
		wg.Wait()
	})
	waitFor(t, 3*time.Second, m.Connected)
	return m, out, ctx
}

func TestMasterAssignClass(t *testing.T) {
	m, out, ctx := managed(t, outstation.Config{Database: outstation.DatabaseConfig{
		Binary: 2, Analog: 300, DefaultClass: dnp3.Class1,
	}})

	if err := m.AssignClass(ctx, dnp3.Class3, master.AllPoints(1), master.PointRange(30, 2, 260)); err != nil {
		t.Fatal(err)
	}
	if err := m.AssignClass(ctx, dnp3.ClassNone, master.PointRange(30, 5, 5)); err != nil {
		t.Fatal(err)
	}

	db := out.Database()
	for i := range uint16(2) {
		if _, cfg, _ := db.Binary(i); cfg.Class != dnp3.Class3 {
			t.Errorf("binary %d is in %v, want class 3", i, cfg.Class)
		}
	}
	for i, want := range map[uint16]dnp3.Class{
		1: dnp3.Class1, 2: dnp3.Class3, 5: dnp3.ClassNone, 260: dnp3.Class3, 261: dnp3.Class1,
	} {
		if _, cfg, _ := db.Analog(i); cfg.Class != want {
			t.Errorf("analog %d is in %v, want %v", i, cfg.Class, want)
		}
	}

	if err := m.AssignClass(ctx, dnp3.Class1, master.AllPoints(99)); !errors.Is(err, dnp3.ErrRejected) {
		t.Errorf("a group the outstation does not have: %v, want ErrRejected", err)
	}
}

func TestMasterFreeze(t *testing.T) {
	counters, analogs := master.AllPoints(20), master.AllPoints(30)
	soon := func() time.Time { return time.Now().Add(100 * time.Millisecond) }
	for _, tc := range []struct {
		name            string
		req             func() master.FreezeRequest
		counter, analog bool // whether point 1 of each is frozen
		first           bool // whether point 0 is frozen as well
		cleared         bool
	}{
		{"default", func() master.FreezeRequest { return master.FreezeRequest{} }, true, false, true, false},
		{"analogs", func() master.FreezeRequest { return master.FreezeRequest{Points: []master.PointSet{analogs}} }, false, true, true, false},
		{"both, clear, no reply", func() master.FreezeRequest {
			return master.FreezeRequest{Points: []master.PointSet{counters, analogs}, Clear: true, NoReply: true}
		}, true, true, true, true},
		{"range", func() master.FreezeRequest {
			return master.FreezeRequest{Points: []master.PointSet{master.PointRange(30, 1, 1)}}
		}, false, true, false, false},
		{"at time, no reply", func() master.FreezeRequest { return master.FreezeRequest{At: soon(), NoReply: true} }, true, false, true, false},
		{"analogs at time", func() master.FreezeRequest {
			return master.FreezeRequest{Points: []master.PointSet{analogs}, At: soon()}
		}, false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, out, ctx := managed(t, outstation.Config{Database: outstation.DatabaseConfig{
				Counter: 2, FrozenCounter: 2, Analog: 2, FrozenAnalog: 2,
			}})
			out.Update(func(db *outstation.Database) {
				for i := range uint16(2) {
					db.UpdateCounter(i, dnp3.Counter{Value: 7, Flags: dnp3.Online})
					db.UpdateAnalog(i, dnp3.Analog{Value: 9, Flags: dnp3.Online})
				}
			})
			db := out.Database()
			waitFor(t, 2*time.Second, func() bool { a, _, _ := db.Analog(1); return a.Value == 9 })

			if err := m.Freeze(ctx, tc.req()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 2*time.Second, func() bool {
				c, _, _ := db.FrozenCounter(1)
				a, _, _ := db.FrozenAnalog(1)
				return (c.Value == 7) == tc.counter && (a.Value == 9) == tc.analog
			})
			c, _, _ := db.FrozenCounter(0)
			a, _, _ := db.FrozenAnalog(0)
			if (c.Value == 7) != (tc.counter && tc.first) || (a.Value == 9) != (tc.analog && tc.first) {
				t.Errorf("point 0 frozen as counter %v, analog %v", c.Value, a.Value)
			}
			if run, _, _ := db.Counter(1); (run.Value == 0) != tc.cleared {
				t.Errorf("running counter is %d after the freeze, cleared should be %v", run.Value, tc.cleared)
			}
		})
	}
}

type managementCall struct {
	op      outstation.ManagementOperation
	payload []byte
}

type managementRecorder struct {
	mu     sync.Mutex
	calls  []managementCall
	refuse bool
}

func (r *managementRecorder) Manage(op outstation.ManagementOperation, payload []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, managementCall{op, payload})
	return !r.refuse
}

func TestMasterManagementRequests(t *testing.T) {
	rec := &managementRecorder{}
	m, _, ctx := managed(t, outstation.Config{Management: rec})

	for _, tc := range []struct {
		op      outstation.ManagementOperation
		send    func() error
		payload []byte
	}{
		{outstation.InitializeData, func() error { return m.InitializeData(ctx) }, nil},
		{outstation.InitializeData, func() error { return m.InitializeData(ctx, master.PointRange(20, 1, 2)) }, []byte{20, 0, 0x00, 1, 2}},
		{outstation.InitializeApplication, func() error { return m.InitializeApplication(ctx, "a") }, []byte{90, 1, 0x5B, 1, 1, 0, 'a'}},
		{outstation.StartApplication, func() error { return m.StartApplication(ctx, "a", "bc") },
			[]byte{90, 1, 0x5B, 1, 1, 0, 'a', 90, 1, 0x5B, 1, 2, 0, 'b', 'c'}},
		{outstation.StopApplication, func() error { return m.StopApplication(ctx, "a") }, []byte{90, 1, 0x5B, 1, 1, 0, 'a'}},
		{outstation.SaveConfiguration, func() error { return m.SaveConfiguration(ctx) }, nil},
	} {
		if err := tc.send(); err != nil {
			t.Fatalf("operation %d: %v", tc.op, err)
		}
		rec.mu.Lock()
		got := rec.calls[len(rec.calls)-1]
		rec.mu.Unlock()
		if got.op != tc.op || !bytes.Equal(got.payload, tc.payload) {
			t.Errorf("the outstation got operation %d with % x, want %d with % x", got.op, got.payload, tc.op, tc.payload)
		}
	}

	// A handler that answers without a group 91 object gives the zero result.
	if r, err := m.ActivateConfiguration(ctx, "x"); err != nil || r.Delay != 0 || r.Statuses != nil {
		t.Errorf("activation without a result = %+v, %v", r, err)
	}

	rec.mu.Lock()
	rec.refuse = true
	rec.mu.Unlock()
	if err := m.SaveConfiguration(ctx); !errors.Is(err, dnp3.ErrRejected) {
		t.Errorf("a refused request: %v, want ErrRejected", err)
	}
}

func TestMasterManagementNotSupported(t *testing.T) {
	m, _, ctx := managed(t, outstation.Config{})
	if err := m.StartApplication(ctx, "a"); !errors.Is(err, dnp3.ErrNotSupported) {
		t.Errorf("start application: %v, want ErrNotSupported", err)
	}
	if _, err := m.ActivateConfiguration(ctx, "a"); !errors.Is(err, dnp3.ErrNotSupported) {
		t.Errorf("activate configuration: %v, want ErrNotSupported", err)
	}
}

func TestMasterActivateConfiguration(t *testing.T) {
	want := objects.ActivationResult{Delay: 1500 * time.Millisecond, Statuses: []objects.ActivationStatus{
		{Code: 0, Text: "ok"}, {Code: 2, Text: "bad"},
	}}
	files := make(chan []string, 1)
	m, _, ctx := managed(t, outstation.Config{ActivateConfig: func(names []string) objects.ActivationResult {
		files <- names
		return want
	}})
	got, err := m.ActivateConfiguration(ctx, "a.cfg", "b.cfg")
	if err != nil {
		t.Fatal(err)
	}
	if names := <-files; !slices.Equal(names, []string{"a.cfg", "b.cfg"}) {
		t.Errorf("the outstation was asked for %q", names)
	}
	if got.Delay != want.Delay || !slices.Equal(got.Statuses, want.Statuses) {
		t.Errorf("result = %+v, want %+v", got, want)
	}
}

// Requests that could only be sent wrong are refused before they are sent: the
// session here never runs, so one that got through would hang.
func TestMasterManagementRefusesBadArguments(t *testing.T) {
	m := master.New(master.Config{LocalAddr: 1, RemoteAddr: 10}, newCollector())
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	now := time.Now()
	freeze := func(r master.FreezeRequest) error { return m.Freeze(ctx, r) }
	for name, err := range map[string]error{
		"assign two classes":      m.AssignClass(ctx, dnp3.Class1|dnp3.Class2, master.AllPoints(1)),
		"assign nothing":          m.AssignClass(ctx, dnp3.Class1),
		"assign the zero set":     m.AssignClass(ctx, dnp3.Class1, master.PointSet{}),
		"assign a reversed range": m.AssignClass(ctx, dnp3.Class1, master.PointRange(1, 2, 1)),
		"freeze binaries":         freeze(master.FreezeRequest{Points: []master.PointSet{master.AllPoints(1)}}),
		"clear at a time":         freeze(master.FreezeRequest{At: now, Clear: true}),
		"interval without time":   freeze(master.FreezeRequest{Interval: time.Second}),
		"negative interval":       freeze(master.FreezeRequest{At: now, Interval: -1}),
		"start nothing":           m.StartApplication(ctx),
		"start an empty name":     m.StartApplication(ctx, ""),
	} {
		if !errors.Is(err, dnp3.ErrBadConfig) {
			t.Errorf("%s: %v, want ErrBadConfig", name, err)
		}
	}
}
