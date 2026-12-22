package outstation

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/internal/app"
	"github.com/dscsystems/go-dnp3/internal/stack"
	"github.com/dscsystems/go-dnp3/objects"
)

// lineChan hands out the connections a test gives it, one at a time.
type lineChan struct{ c chan io.ReadWriteCloser }

func (l lineChan) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (lineChan) Close() error   { return nil }
func (lineChan) String() string { return "line" }

// testMaster is the other end of one connection.
type testMaster struct {
	conn  net.Conn
	stack *stack.Stack
	frags chan app.Fragment
	dead  chan struct{}
	// writeDelay holds back everything written, link acknowledgements too.
	writeDelay time.Duration
}

func (m *testMaster) Write(b []byte) (int, error) {
	time.Sleep(m.writeDelay)
	return m.conn.Write(b)
}

func (l lineChan) dial(source uint16) *testMaster {
	a, b := net.Pipe()
	m := &testMaster{
		conn:  b,
		stack: stack.New(stack.Config{LocalAddr: source, RemoteAddr: 10, IsMaster: true}),
		frags: make(chan app.Fragment, 100),
		dead:  make(chan struct{}),
	}
	go func() {
		defer close(m.dead)
		buf := make([]byte, stack.ReadChunk)
		for {
			n, err := b.Read(buf)
			_ = m.stack.Receive(m, buf[:n], func(r stack.Received) {
				if f, perr := app.ParseFragment(nil, bytes.Clone(r.Fragment)); perr == nil {
					m.frags <- f
				}
			})
			if err != nil {
				return
			}
		}
	}()
	l.c <- a
	return m
}

func (m *testMaster) hangUp() {
	_ = m.conn.Close()
	<-m.dead
}

func (m *testMaster) send(seq uint8, uns bool, fc app.FuncCode, objs ...app.ObjectHeader) {
	frag := app.BuildRequest(nil, app.Control{Fir: true, Fin: true, Uns: uns, Seq: seq}, fc, objs...)
	_ = m.stack.Send(m, frag)
}

func (m *testMaster) next(t *testing.T) app.Fragment {
	t.Helper()
	select {
	case f := <-m.frags:
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("nothing from the outstation within 3s")
		return app.Fragment{}
	}
}

func serveLine(t *testing.T, cfg Config, cmds CommandHandler) (*Session, lineChan) {
	t.Helper()
	l := lineChan{make(chan io.ReadWriteCloser)}
	cfg.LocalAddr, cfg.RemoteAddr = 10, 1
	s := New(cfg, nil, cmds)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx, l) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, l
}

// classOneEvents configures binary points to report class 1 events.
func classOneEvents(t *testing.T, s *Session) {
	t.Helper()
	if !s.db.Configure(dnp3.TypeBinary, 0, PointConfig{Class: dnp3.Class1}) {
		t.Fatal("no binary point to configure")
	}
}

// enableUnsolicited answers the null unsolicited response and turns class 1
// reporting on.
func enableUnsolicited(t *testing.T, m *testMaster) {
	t.Helper()
	null := m.next(t)
	m.send(null.Header.Control.Seq, true, app.FuncConfirm)
	m.send(0, false, app.FuncEnableUnsolicited, app.ReadAllObjects(60, 2))
	m.next(t)
}

func TestUnconfirmedEventsSurviveAReconnect(t *testing.T) {
	s, l := serveLine(t, Config{Database: DatabaseConfig{Binary: 1}, Unsolicited: UnsolicitedConfig{Enabled: true}}, nil)
	classOneEvents(t, s)

	m := l.dial(1)
	enableUnsolicited(t, m)
	s.Update(func(db *Database) { db.UpdateBinary(0, dnp3.Binary{Value: true, Flags: dnp3.Online}) })
	if f := m.next(t); len(f.Objects) == 0 {
		t.Fatal("the event was not reported")
	}
	m.hangUp() // without confirming it

	m = l.dial(1)
	null := m.next(t)
	m.send(null.Header.Control.Seq, true, app.FuncConfirm)
	m.send(1, false, app.FuncRead, app.ReadAllObjects(60, 2))
	if f := m.next(t); len(f.Objects) == 0 {
		t.Error("the unconfirmed event was not offered again")
	}
}

func TestUnsolicitedWaitsForTheLinkConfirmation(t *testing.T) {
	s, l := serveLine(t, Config{
		Database: DatabaseConfig{Binary: 1}, UseLinkConfirms: true, LinkRetries: 3,
		LinkTimeout: 2 * time.Second, Unsolicited: UnsolicitedConfig{Enabled: true},
	}, nil)
	classOneEvents(t, s)

	m := l.dial(1)
	enableUnsolicited(t, m)
	time.Sleep(100 * time.Millisecond)
	m.writeDelay = 200 * time.Millisecond
	m.send(1, false, app.FuncDelayMeasure)
	s.Update(func(db *Database) { db.UpdateBinary(0, dnp3.Binary{Value: true, Flags: dnp3.Online}) })
	select {
	case <-m.dead:
		t.Fatal("the outstation dropped the connection")
	case <-time.After(time.Second):
	}
}

type countingCommands struct {
	RejectingCommandHandler
	operated chan struct{}
}

func (countingCommands) SelectCROB(uint16, dnp3.ControlRelayOutputBlock) dnp3.CommandStatus {
	return dnp3.CommandSuccess
}

func (c countingCommands) OperateCROB(uint16, dnp3.ControlRelayOutputBlock, OperateType) dnp3.CommandStatus {
	c.operated <- struct{}{}
	return dnp3.CommandSuccess
}

func TestSelectIsNotOperatedByAnotherMaster(t *testing.T) {
	crob := app.ObjectHeader{
		Group: 12, Variation: 1,
		Qualifier: app.MakeQualifier(app.PrefixIndex1, app.RangeCount8),
		Range:     app.Range{Spec: app.RangeCount8, Count: 1},
		Data:      append([]byte{0}, objects.AppendCROB(nil, dnp3.ControlRelayOutputBlock{Code: dnp3.ControlLatchOn, Count: 1})...),
	}
	for name, reconnect := range map[string]bool{"same connection": false, "after a reconnect": true} {
		t.Run(name, func(t *testing.T) {
			cmds := countingCommands{operated: make(chan struct{}, 1)}
			_, l := serveLine(t, Config{}, cmds)
			m := l.dial(1)
			m.send(3, false, app.FuncSelect, crob)
			m.next(t)
			if reconnect {
				m.hangUp()
				m = l.dial(7)
			} else {
				// The same line, another source address.
				m.stack = stack.New(stack.Config{LocalAddr: 7, RemoteAddr: 10, IsMaster: true})
			}
			m.send(4, false, app.FuncOperate, crob)
			select {
			case <-cmds.operated:
				t.Error("operated on a selection made by another master")
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// A UDP outstation with nobody to send its null unsolicited response to waits
// to be polled rather than reconnecting.
func TestUnsolicitedWithoutAUDPPeerKeepsTheConnection(t *testing.T) {
	ch := channel.UDPChannel(channel.UDPConfig{LocalAddr: "127.0.0.1:0"})
	s := New(Config{LocalAddr: 10, RemoteAddr: 1, Unsolicited: UnsolicitedConfig{Enabled: true}}, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx, ch) }()
	defer func() { cancel(); _ = ch.Close(); <-done }()

	time.Sleep(300 * time.Millisecond)
	if n := s.Stats().Connections; n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

func TestQueuedOctetStringEventsKeepTheirValues(t *testing.T) {
	db := NewDatabase(DatabaseConfig{OctetString: 1}, NewEventBuffer(EventBufferConfig{}))
	if !db.Configure(dnp3.TypeOctetString, 0, PointConfig{Class: dnp3.Class1}) {
		t.Fatal("no octet string point to configure")
	}
	db.UpdateOctetString(0, dnp3.OctetString("aaaa"))
	db.UpdateOctetString(0, dnp3.OctetString("bbbb"))
	events := db.events.Select(dnp3.Class1, 10)
	if len(events) != 2 || string(events[0].OctetString) != "aaaa" || string(events[1].OctetString) != "bbbb" {
		t.Errorf("events = %v", events)
	}
}
