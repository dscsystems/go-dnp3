package dnp3_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/master"
	"github.com/dscsystems/go-dnp3/outstation"
)

// deadbandCollector records the deadbands a master receives.
type deadbandCollector struct {
	master.NopHandler
	mu     sync.Mutex
	values map[uint32]float64
}

func (c *deadbandCollector) HandleDeadband(_ master.HeaderInfo, v []dnp3.Indexed[float64]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range v {
		c.values[x.Index] = x.Value
	}
}

// More deadbands than fit in one fragment are answered across several. They
// used to go into a single oversized one, which the master could not take.
func TestReadManyDeadbands(t *testing.T) {
	const points = 1000
	for variation := range uint8(4) {
		t.Run(fmt.Sprintf("g34v%d", variation), func(t *testing.T) {
			out := outstation.New(outstation.Config{
				LocalAddr: 10, RemoteAddr: 1,
				Database:      outstation.DatabaseConfig{Analog: points},
				MaxTxFragment: 300,
			}, nil, nil)
			coll := &deadbandCollector{values: map[uint32]float64{}}
			m := master.New(master.Config{LocalAddr: 1, RemoteAddr: 10, ResponseTimeout: 2 * time.Second}, coll)
			runPair(t, out, m)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := m.WriteDeadband(ctx, map[uint16]float32{0: 1, 255: 2, 256: 3, points - 1: 4}); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := m.ScanAll(ctx, 34, variation); err != nil {
				t.Fatalf("read: %v", err)
			}
			coll.mu.Lock()
			defer coll.mu.Unlock()
			if len(coll.values) != points {
				t.Fatalf("received %d deadbands, want %d", len(coll.values), points)
			}
			for i, want := range map[uint32]float64{0: 1, 1: 0, 255: 2, 256: 3, points - 1: 4} {
				if got := coll.values[i]; got != want {
					t.Errorf("deadband %d = %v, want %v", i, got, want)
				}
			}
		})
	}
}
