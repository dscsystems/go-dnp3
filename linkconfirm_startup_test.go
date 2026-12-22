package dnp3_test

import (
	"context"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/master"
	"github.com/dscsystems/go-dnp3/outstation"
)

// The startup steps follow one another at once, and each response is confirmed,
// so with link confirms the next frame is often ready before the last one has
// been acknowledged. It has to wait rather than fail.
func TestStartupSequenceOverConfirmedLink(t *testing.T) {
	a, b := channel.Pipe()
	o := outstation.New(outstation.Config{
		LocalAddr: 10, RemoteAddr: 1, UseLinkConfirms: true, LinkRetries: 3,
		Database:    outstation.DatabaseConfig{Binary: 2},
		Unsolicited: outstation.UnsolicitedConfig{Enabled: true},
	}, nil, nil)
	o.Database().Configure(dnp3.TypeBinary, 0, outstation.PointConfig{Class: dnp3.Class1})
	o.Update(func(db *outstation.Database) {
		db.UpdateBinary(0, dnp3.Binary{Value: true, Flags: dnp3.Online})
	})
	m := master.New(master.Config{
		LocalAddr: 1, RemoteAddr: 10, UseLinkConfirms: true, LinkRetries: 3,
		IntegrityOnStartup: true, DisableUnsolOnStartup: true, UnsolClassMask: dnp3.Class123,
	}, nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{}, 2)
	go func() { _ = o.Run(ctx, b); done <- struct{}{} }()
	go func() { _ = m.Run(ctx, a); done <- struct{}{} }()
	defer func() { cancel(); <-done; <-done }()

	// Disable unsolicited, the integrity poll and enable unsolicited, at the
	// least.
	deadline := time.Now().Add(5 * time.Second)
	for m.Stats().TasksSucceeded < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if st := m.Stats(); st.TasksFailed != 0 || st.TasksSucceeded < 3 {
		t.Errorf("%d steps succeeded and %d failed", st.TasksSucceeded, st.TasksFailed)
	}
}
