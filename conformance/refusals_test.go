package conformance

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/objects"
	"github.com/dscsystems/go-dnp3/outstation"
)

// Only a zero written to index 7 clears DEVICE_RESTART.
func TestOtherIndicationWritesAreRefused(t *testing.T) {
	for name, write := range map[string]struct {
		index uint32
		value byte
	}{"a one": {7, 1}, "another index": {4, 0}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, outstation.Config{Database: smallDB()}, nil)
			resp := h.request(app.FuncWrite, app.ObjectHeader{
				Group: 80, Variation: 1,
				Qualifier: app.MakeQualifier(app.PrefixNone, app.RangeStartStop8),
				Range:     app.Range{Spec: app.RangeStartStop8, Start: write.index, Stop: write.index, Count: 1},
				Data:      []byte{write.value},
			})
			if !resp.Header.IIN.Has(app.IINDeviceRestart) || !resp.Header.IIN.Has(app.IINParameterError) {
				t.Errorf("IIN = %v, want DEVICE_RESTART and PARAMETER_ERROR", resp.Header.IIN)
			}
		})
	}
}

// A deadband no change can exceed, or a negative one, is refused.
func TestMeaninglessDeadbandIsRefused(t *testing.T) {
	for _, v := range []float32{float32(math.NaN()), float32(math.Inf(1)), -1} {
		h := newHarness(t, outstation.Config{Database: smallDB()}, nil)
		resp := h.request(app.FuncWrite, app.ObjectHeader{
			Group: 34, Variation: 3,
			Qualifier: app.MakeQualifier(app.PrefixNone, app.RangeStartStop8),
			Range:     app.Range{Spec: app.RangeStartStop8, Count: 1},
			Data:      binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)),
		})
		if !resp.Header.IIN.Has(app.IINParameterError) {
			t.Errorf("deadband %v: IIN = %v, want PARAMETER_ERROR", v, resp.Header.IIN)
		}
		if _, cfg, _ := h.out.Database().Analog(0); cfg.Deadband != 0 {
			t.Errorf("deadband %v was stored as %v", v, cfg.Deadband)
		}
	}
}

func TestMissingPointsAreReported(t *testing.T) {
	cfg := outstation.Config{Database: outstation.DatabaseConfig{Binary: 2, Counter: 2, TimeAndInterval: 2}}
	tests := []struct {
		name    string
		fc      app.FuncCode
		objects []app.ObjectHeader
	}{
		{"assign class", app.FuncAssignClass, []app.ObjectHeader{app.ReadAllObjects(60, 2), app.ReadRange(1, 0, 50, 60)}},
		{"assign class before a class", app.FuncAssignClass, []app.ObjectHeader{app.ReadRange(1, 0, 0, 1)}},
		{"freeze", app.FuncImmedFreeze, []app.ObjectHeader{app.ReadRange(20, 0, 50, 60)}},
		{"time and interval", app.FuncRead, []app.ObjectHeader{app.ReadRange(50, 4, 5, 6)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, cfg, nil)
			if resp := h.request(tc.fc, tc.objects...); !resp.Header.IIN.Has(app.IINParameterError) {
				t.Errorf("IIN = %v, want PARAMETER_ERROR", resp.Header.IIN)
			}
		})
	}
}

// A set of long attributes does not fit one fragment, so it takes several.
func TestManyAttributesSpanFragments(t *testing.T) {
	var attrs []dnp3.Attribute
	for i := range 12 {
		attrs = append(attrs, objects.StringAttribute(uint8(200+i), strings.Repeat("x", 250)))
	}
	h := newHarness(t, outstation.Config{Attributes: attrs}, nil)
	before := h.count()
	h.send(app.FuncRead, app.ReadRange(0, dnp3.AttrAll, 0, 0))
	for i := 0; ; i++ {
		f := h.await(before + i)
		if f.Header.Control.Fin {
			if i == 0 {
				t.Fatalf("one fragment carried every attribute: IIN %v, %d objects", f.Header.IIN, len(f.Objects))
			}
			return
		}
		h.sendConfirm(f.Header.Control.Seq)
	}
}
