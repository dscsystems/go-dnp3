package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/master"
	"github.com/dscsystems/go-dnp3/outstation"
)

type failingSource struct{}

func (failingSource) Read([]byte) (int, error) { return 0, errors.New("disk error") }

// A write the master aborts leaves what the file held before.
func TestAbortedWriteKeepsTheOldFile(t *testing.T) {
	files := &memFiles{files: map[string]*memFile{"/c": {
		name: "/c", data: []byte("original contents"), perms: dnp3.PermOwnerRead | dnp3.PermOwnerWrite,
	}}}
	a, b := channel.Pipe()
	o := outstation.New(outstation.Config{LocalAddr: 10, RemoteAddr: 1,
		Files: outstation.FileConfig{Handler: files, MaxBlockSize: 64}}, nil, nil)
	m := master.New(master.Config{LocalAddr: 1, RemoteAddr: 10}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{}, 2)
	go func() { _ = o.Run(ctx, b); done <- struct{}{} }()
	go func() { _ = m.Run(ctx, a); done <- struct{}{} }()
	stop := func() { cancel(); <-done; <-done }

	deadline := time.Now().Add(3 * time.Second)
	for !m.Connected() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	source := io.MultiReader(strings.NewReader(strings.Repeat("x", 64)), failingSource{})
	if err := m.WriteFile(ctx, "/c", source, 200); err == nil {
		t.Error("the write succeeded")
	}
	aborted := o.Stats().FilesAborted
	stop()
	if aborted != 1 {
		t.Errorf("%d transfers aborted, want 1", aborted)
	}
	if got := string(files.files["/c"].data); got != "original contents" {
		t.Errorf("the file now holds %q", got)
	}
}
