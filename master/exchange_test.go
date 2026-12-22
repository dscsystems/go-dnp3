package master

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/internal/stack"
	"github.com/dscsystems/go-dnp3/objects"
)

// scripted is an outstation that answers each request with whatever a test
// says, so that the master can be given answers no real one would send.
type scripted struct {
	mu    sync.Mutex
	funcs []app.FuncCode
}

func (s *scripted) seen(fc app.FuncCode) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, f := range s.funcs {
		if f == fc {
			n++
		}
	}
	return n
}

// eventually waits for the outstation to have seen a function code.
func (s *scripted) eventually(t *testing.T, fc app.FuncCode) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); s.seen(fc) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the outstation never received %v", fc)
		}
	}
}

// startScripted runs a master against reply, which returns the objects of a
// response, or false to stay silent. The startup write is answered for it.
func startScripted(t *testing.T, reply func(app.Fragment) ([]app.ObjectHeader, bool)) (*Session, *scripted) {
	t.Helper()
	a, b := net.Pipe()
	ch := &oneConnChannel{conn: a, closed: make(chan struct{})}
	m := New(Config{LocalAddr: 1, RemoteAddr: 10, ResponseTimeout: time.Second}, nil)
	peer := &scripted{}

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = m.Run(ctx, ch) }()
	go func() {
		defer wg.Done()
		link := stack.New(stack.Config{LocalAddr: 10, RemoteAddr: 1})
		buf := make([]byte, stack.ReadChunk)
		started := false
		for {
			n, err := b.Read(buf)
			_ = link.Receive(b, buf[:n], func(r stack.Received) {
				req, perr := app.ParseFragment(nil, bytes.Clone(r.Fragment))
				if perr != nil || req.Header.Func == app.FuncConfirm {
					return
				}
				var objs []app.ObjectHeader
				if started {
					peer.mu.Lock()
					peer.funcs = append(peer.funcs, req.Header.Func)
					peer.mu.Unlock()
					var answer bool
					if objs, answer = reply(req); !answer {
						return
					}
				}
				started = true
				out := app.AppendHeader(nil, app.Header{
					Control: app.Control{Fir: true, Fin: true, Seq: req.Header.Control.Seq},
					Func:    app.FuncResponse,
				})
				for _, o := range objs {
					out = app.AppendObjectHeader(out, o)
				}
				_ = link.Send(b, out)
			})
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = a.Close()
		_ = b.Close()
		wg.Wait()
	})
	return m, peer
}

// echoed returns a copy of a command request's objects for an answer.
func echoed(req app.Fragment) []app.ObjectHeader {
	out := make([]app.ObjectHeader, len(req.Objects))
	for i, h := range req.Objects {
		h.Data = bytes.Clone(h.Data)
		out[i] = h
	}
	return out
}

func TestIncompleteCommandEchoIsNotSuccess(t *testing.T) {
	// One header of two CROBs with one-octet index prefixes: 12 octets each.
	const object = 12
	tests := []struct {
		name   string
		mangle func(h *app.ObjectHeader)
		want   string
	}{
		{"second command missing", func(h *app.ObjectHeader) {
			h.Range.Count, h.Data = 1, h.Data[:object]
		}, "not echoed"},
		{"wrong index", func(h *app.ObjectHeader) { h.Data[object] = 9 }, "different object or point"},
		{"changed command", func(h *app.ObjectHeader) { h.Data[object+3]++ }, "changed the command"},
		{"extra object", func(h *app.ObjectHeader) {
			h.Range.Count, h.Data = 3, append(h.Data, h.Data[:object]...)
		}, "3 command objects echoed for 2 sent"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, peer := startScripted(t, func(req app.Fragment) ([]app.ObjectHeader, bool) {
				objs := echoed(req)
				tc.mangle(&objs[0])
				return objs, true
			})
			result, err := m.SelectAndOperate(t.Context(), LatchOn(1), LatchOn(2))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one saying %q", err, tc.want)
			}
			if result.OK() {
				t.Errorf("result %v reports success", result)
			}
			if n := peer.seen(app.FuncOperate); n != 0 {
				t.Errorf("%d OPERATE requests followed a bad SELECT", n)
			}
		})
	}
}

// A request still queued when its caller gives up is never sent.
func TestCancelledQueuedCommandIsNotSent(t *testing.T) {
	m, peer := startScripted(t, func(req app.Fragment) ([]app.ObjectHeader, bool) {
		return echoed(req), req.Header.Func != app.FuncRead
	})
	blocker := make(chan error, 1)
	go func() { blocker <- m.IntegrityPoll(t.Context()) }()
	peer.eventually(t, app.FuncRead)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.DirectOperate(ctx, LatchOn(1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if err := <-blocker; !errors.Is(err, dnp3.ErrTimeout) {
		t.Fatalf("blocker: %v", err)
	}
	// Anything queued behind the blocker has run by the time this has.
	if _, err := m.DirectOperate(t.Context(), LatchOn(2)); err != nil {
		t.Fatal(err)
	}
	if n := peer.seen(app.FuncDirectOperate); n != 1 {
		t.Errorf("%d controls sent, want only the one not cancelled", n)
	}
}

func TestCancelledSelectDoesNotOperate(t *testing.T) {
	release := make(chan struct{})
	m, peer := startScripted(t, func(req app.Fragment) ([]app.ObjectHeader, bool) {
		if req.Header.Func == app.FuncSelect {
			<-release
		}
		return echoed(req), true
	})
	ctx, cancel := context.WithCancel(t.Context())
	got := make(chan error, 1)
	go func() { _, err := m.SelectAndOperate(ctx, LatchOn(1)); got <- err }()
	peer.eventually(t, app.FuncSelect)
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(release)
	if _, err := m.DirectOperate(t.Context(), LatchOn(2)); err != nil {
		t.Fatal(err)
	}
	if n := peer.seen(app.FuncOperate); n != 0 {
		t.Errorf("%d OPERATE requests after the SELECT was cancelled", n)
	}
}

const testHandle = 7

// fileAnswers plays an outstation's side of a transfer. mangle may alter each
// object before it is sent.
type fileAnswers struct {
	requestID func(uint16) uint16
	status    func(*objects.FileTransportStatus)
	block     func(*objects.FileTransport)
	data      []byte
	hold      chan struct{} // delays the answer to a block, when set
	written   bytes.Buffer
}

func (f *fileAnswers) reply(t *testing.T) func(app.Fragment) ([]app.ObjectHeader, bool) {
	wrap := func(variation uint8, data []byte) ([]app.ObjectHeader, bool) {
		h, err := app.FreeFormat(70, variation, data)
		if err != nil {
			t.Error(err)
		}
		return []app.ObjectHeader{h}, true
	}
	return func(req app.Fragment) ([]app.ObjectHeader, bool) {
		obj, err := app.FirstFreeFormatObject(req.Objects[0])
		if err != nil {
			t.Error(err)
			return nil, true
		}
		status := objects.FileCommandStatus{Handle: testHandle, Size: uint32(len(f.data)), MaxBlockSize: 64}
		switch req.Header.Func {
		case app.FuncOpenFile, app.FuncDeleteFile:
			cmd, _ := objects.ParseFileCommand(obj)
			status.RequestID = cmd.RequestID
		case app.FuncCloseFile, app.FuncAbortFile:
			in, _ := objects.ParseFileCommandStatus(obj)
			status.RequestID = in.RequestID
		case app.FuncRead:
			if f.hold != nil {
				<-f.hold
			}
			block := objects.FileTransport{Handle: testHandle, Last: true, Data: f.data}
			if f.block != nil {
				f.block(&block)
			}
			return wrap(5, objects.AppendFileTransport(nil, block))
		case app.FuncWrite:
			if f.hold != nil {
				<-f.hold
			}
			in, _ := objects.ParseFileTransport(obj)
			f.written.Write(in.Data)
			ack := objects.FileTransportStatus{Handle: in.Handle, Block: in.Block, Last: in.Last}
			if f.status != nil {
				f.status(&ack)
			}
			return wrap(6, objects.AppendFileTransportStatus(nil, ack))
		}
		if f.requestID != nil {
			status.RequestID = f.requestID(status.RequestID)
		}
		return wrap(4, objects.AppendFileCommandStatus(nil, status))
	}
}

func TestFileResponsesMustMatchTheRequest(t *testing.T) {
	wrongID := func(id uint16) uint16 { return id + 1 }
	t.Run("open answers another request", func(t *testing.T) {
		f := &fileAnswers{requestID: wrongID}
		m, _ := startScripted(t, f.reply(t))
		if _, err := m.ReadFileBytes(t.Context(), "a"); !errors.Is(err, dnp3.ErrMalformed) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("delete answers another request", func(t *testing.T) {
		f := &fileAnswers{requestID: wrongID}
		m, _ := startScripted(t, f.reply(t))
		if err := m.DeleteFile(t.Context(), "a"); !errors.Is(err, dnp3.ErrMalformed) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("delete with no status", func(t *testing.T) {
		m, _ := startScripted(t, func(app.Fragment) ([]app.ObjectHeader, bool) { return nil, true })
		if err := m.DeleteFile(t.Context(), "a"); !errors.Is(err, dnp3.ErrMalformed) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("data for another handle", func(t *testing.T) {
		f := &fileAnswers{data: []byte("x"), block: func(b *objects.FileTransport) { b.Handle++ }}
		m, _ := startScripted(t, f.reply(t))
		got, err := m.ReadFileBytes(t.Context(), "a")
		if !errors.Is(err, dnp3.ErrMalformed) || len(got) != 0 {
			t.Errorf("got %q, err = %v", got, err)
		}
	})
	for name, mangle := range map[string]func(*objects.FileTransportStatus){
		"ack for another handle": func(s *objects.FileTransportStatus) { s.Handle++ },
		"ack for another block":  func(s *objects.FileTransportStatus) { s.Block++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fileAnswers{status: mangle}
			m, peer := startScripted(t, f.reply(t))
			if err := m.WriteFileBytes(t.Context(), "a", []byte("abc")); !errors.Is(err, dnp3.ErrMalformed) {
				t.Errorf("err = %v", err)
			}
			peer.eventually(t, app.FuncAbortFile)
		})
	}
	t.Run("truncated status object", func(t *testing.T) {
		f := &fileAnswers{}
		answer := f.reply(t)
		m, peer := startScripted(t, func(req app.Fragment) ([]app.ObjectHeader, bool) {
			if req.Header.Func == app.FuncWrite {
				h, _ := app.FreeFormat(70, 6, []byte{1, 2, 3})
				return []app.ObjectHeader{h}, true
			}
			return answer(req)
		})
		if err := m.WriteFileBytes(t.Context(), "a", []byte("abc")); err == nil {
			t.Error("an unreadable acknowledgement was taken for success")
		}
		peer.eventually(t, app.FuncAbortFile)
	})
}

func TestWriteFileHonoursTheDeclaredSize(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 20)
	for _, size := range []int{0, 1, 64, 128, 150} {
		f := &fileAnswers{}
		m, _ := startScripted(t, f.reply(t))
		src := bytes.NewReader(data)
		if err := m.WriteFile(t.Context(), "a", src, uint32(size)); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(f.written.Bytes(), data[:size]) || src.Len() != len(data)-size {
			t.Errorf("size %d: sent %d octets, left %d unread", size, f.written.Len(), src.Len())
		}
	}

	f := &fileAnswers{}
	m, peer := startScripted(t, f.reply(t))
	err := m.WriteFile(t.Context(), "a", bytes.NewReader(data[:70]), 100)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short source: err = %v", err)
	}
	peer.eventually(t, app.FuncAbortFile)
	if n := peer.seen(app.FuncCloseFile); n != 0 {
		t.Errorf("a short file was committed with %d closes", n)
	}
}

func TestCancelledTransferIsReleasedAndLeavesBuffersAlone(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		f := &fileAnswers{data: []byte("late"), hold: make(chan struct{})}
		m, peer := startScripted(t, f.reply(t))
		ctx, cancel := context.WithCancel(t.Context())
		var dst bytes.Buffer
		got := make(chan error, 1)
		go func() { _, err := m.ReadFile(ctx, "a", &dst); got <- err }()
		peer.eventually(t, app.FuncRead)
		cancel()
		time.AfterFunc(20*time.Millisecond, func() { close(f.hold) })
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		// ReadFile waited for the release, so the close has been sent.
		if n := peer.seen(app.FuncCloseFile); n != 1 {
			t.Errorf("%d closes, want 1", n)
		}
		if dst.Len() != 0 {
			t.Errorf("dst was written after cancellation: %q", dst.String())
		}
	})
	t.Run("write", func(t *testing.T) {
		f := &fileAnswers{hold: make(chan struct{})}
		m, peer := startScripted(t, f.reply(t))
		ctx, cancel := context.WithCancel(t.Context())
		src := bytes.NewReader(make([]byte, 200))
		got := make(chan error, 1)
		go func() { got <- m.WriteFile(ctx, "a", src, 200) }()
		peer.eventually(t, app.FuncWrite)
		cancel()
		time.AfterFunc(20*time.Millisecond, func() { close(f.hold) })
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if n := peer.seen(app.FuncAbortFile); n != 1 {
			t.Errorf("%d aborts, want 1", n)
		}
		if src.Len() != 200-64 {
			t.Errorf("src has %d octets left, want %d: it was read after cancellation", src.Len(), 200-64)
		}
	})
}

// cancellingWriter gives the request up from inside the transfer and fails.
type cancellingWriter struct{ cancel context.CancelFunc }

var errDiskFull = errors.New("disk full")

func (w cancellingWriter) Write([]byte) (int, error) { w.cancel(); return 0, errDiskFull }

// A transfer that fails as its caller gives up is never a success, and the
// handle is let go of either way.
func TestFailedTransferCancelledAtTheEndIsNotSuccess(t *testing.T) {
	for range 20 {
		f := &fileAnswers{data: []byte("hello")}
		m, peer := startScripted(t, f.reply(t))
		ctx, cancel := context.WithCancel(t.Context())
		_, err := m.ReadFile(ctx, "a", cancellingWriter{cancel})
		if !errors.Is(err, errDiskFull) && !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		peer.eventually(t, app.FuncCloseFile)
	}
}

// A cancellation landing between two steps of a chain leaves one release, not
// one for each step.
func TestCancelBetweenChainStepsReleasesOnce(t *testing.T) {
	s := New(Config{}, nil)
	tr := &transfer{handle: testHandle}
	old := &task{op: &operation{}, done: make(chan error, 1), abandon: tr.release}
	next := &task{abandon: tr.release}
	old.op.cancel()
	s.handOver(old, next)
	if n := s.sched.len(); n != 0 {
		t.Errorf("the finished step queued %d releases", n)
	}
	if next.done == nil {
		t.Error("the caller's request was not handed on")
	}
}

func TestPartMillisecondFreezeIntervalIsRefused(t *testing.T) {
	m := New(Config{}, nil)
	at := time.Now().Add(time.Hour)
	for _, interval := range []time.Duration{time.Microsecond, 1500 * time.Microsecond, -time.Millisecond} {
		if err := m.FreezeAtTime(t.Context(), at, interval); !errors.Is(err, dnp3.ErrBadConfig) {
			t.Errorf("FreezeAtTime(%v): %v", interval, err)
		}
		if err := m.Freeze(t.Context(), FreezeRequest{At: at, Interval: interval}); !errors.Is(err, dnp3.ErrBadConfig) {
			t.Errorf("Freeze(%v): %v", interval, err)
		}
	}
}
