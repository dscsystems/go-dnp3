# go-dnp3 user guide

How to build a DNP3 master, an outstation, or a tool that reads DNP3 traffic,
using this library.

For the exhaustive list of types and signatures, see the
[API reference](api.md). For what the implementation does and does not support,
see the [device profile](device-profile.md).

**Contents**

- [Install](#install)
- [DNP3 in five minutes](#dnp3-in-five-minutes)
- [Building a master](#building-a-master)
- [Building an outstation](#building-an-outstation)
- [Transports](#transports)
- [Variations and precision](#variations-and-precision)
- [Events, classes and deadbands](#events-classes-and-deadbands)
- [Controls](#controls)
- [Time synchronisation](#time-synchronisation)
- [Device attributes](#device-attributes)
- [File transfer](#file-transfer)
- [Testing without hardware](#testing-without-hardware)
- [Decoding traffic](#decoding-traffic)
- [The command-line tools](#the-command-line-tools)
- [Logging and observability](#logging-and-observability)
- [Troubleshooting](#troubleshooting)
- [Before you put it in a substation](#before-you-put-it-in-a-substation)

---

## Install

```console
$ go get github.com/dscsystems/go-dnp3
```

Go 1.26 or newer. The library depends on the standard library plus
`go.bug.st/serial`, which is reached only from `channel/serial.go`.

**Licence: GPLv3 or later.** This is strong copyleft, and it is a library: a
program that links it must be released under the GPL too. That is the intended
effect. If you need to link from something proprietary, this is not the right
licence for you and no exception is offered.

---

## DNP3 in five minutes

If you have used Modbus, the things that will surprise you are here.

**Two roles.** A *master* polls; an *outstation* answers. An outstation is the
device in the field — an RTU, a relay, a meter. The master is the SCADA system.
This library implements both.

**Link addresses, not IP.** Every station has a 16-bit link address, and it is
independent of the IP address or the serial port. A master at address 1 talks to
an outstation at address 10 over a socket that knows nothing about either. Both
ends must agree, and getting them wrong produces silence rather than an error —
frames addressed to nobody are simply dropped. This is the single most common
commissioning problem.

**Points are typed and indexed.** Binary inputs, analog inputs, counters, binary
outputs, analog outputs, each independently indexed from zero. Binary input 3
and analog input 3 are different points. There is no shared register space.

**Static values and events are different things.** A *static* read returns the
point's present value. An *event* is a record that the value changed, queued by
the outstation when it changed and delivered later. A master that only reads
static values sees the current state but misses everything that happened between
polls — which is the entire point of a sequence-of-events record. Events are how
you learn that a breaker opened and reclosed while you were not looking.

**Classes are how you ask for events.** Every point is assigned to event class 1,
2 or 3 (or to none, suppressing its events). Class 0 is not an event class at
all: it means "all static data". So:

- an **integrity poll** is class 0+1+2+3 — everything, static and queued events,
  which re-baselines the master's whole picture (`dnp3.ClassAll`);
- a **routine event poll** is class 1+2+3 (`dnp3.Class123`);
- conventionally class 1 is the urgent data and class 3 the least urgent, but
  nothing in the protocol enforces that. It is a configuration convention.

**Unsolicited responses** are the outstation pushing events without being asked.
They have to be enabled at both ends: the outstation must be built with
unsolicited capability, and the master must send ENABLE_UNSOLICITED for the
classes it wants.

**Quality flags travel with every value.** The `Online` bit is the one that
matters most: cleared, the value beside it is not trustworthy. A value of zero
with `Online` clear does not mean the measurement is zero.

**Internal indications (IIN)** are two octets on every response — the
outstation's running health report. `DEVICE_RESTART` means it has restarted and
its event history is gone, so nothing short of an integrity poll will make the
master's picture correct again. `EVENT_BUFFER_OVERFLOW` means events were lost.
`NEED_TIME` means the clock wants setting.

**Confirmation is a real protocol step.** When an outstation sends events it
asks the master to confirm; the events are held until it does, and re-sent if it
does not. This library gets that right on both ends, and it is why events
survive a dropped connection.

---

## Building a master

### The smallest useful master

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/master"
)

// handler receives everything the master decodes. Embedding NopHandler means
// we implement only the methods we care about.
type handler struct {
	master.NopHandler
}

func (h *handler) HandleBinary(info master.HeaderInfo, vs []dnp3.Indexed[dnp3.Binary]) {
	for _, v := range vs {
		kind := "static"
		if info.IsEvent() {
			kind = "event"
		}
		fmt.Printf("BI %d = %v  %s  %s  %s\n",
			v.Index, v.Value.Value, v.Value.Flags.StringFor(dnp3.TypeBinary), kind, v.Value.Time)
	}
}

func (h *handler) HandleAnalog(info master.HeaderInfo, vs []dnp3.Indexed[dnp3.Analog]) {
	for _, v := range vs {
		fmt.Printf("AI %d = %g  %s\n", v.Index, v.Value.Value, v.Value.Flags.StringFor(dnp3.TypeAnalog))
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	m := master.New(master.Config{
		LocalAddr:  1,  // our link address
		RemoteAddr: 10, // the outstation's

		// The standard startup sequence: turn unsolicited reporting off,
		// re-baseline with an integrity poll, then turn on the classes we want.
		DisableUnsolOnStartup: true,
		IntegrityOnStartup:    true,
		UnsolClassMask:        dnp3.Class123,

		ResponseTimeout: 5 * time.Second,
		KeepAlive:       30 * time.Second,
	}, &handler{})

	ch := channel.TCPClient("127.0.0.1:20000", channel.DefaultRetry)

	// Run owns the session goroutine. It returns when ctx is cancelled.
	go func() {
		if err := m.Run(ctx, ch); err != nil && ctx.Err() == nil {
			log.Println("session ended:", err)
		}
	}()

	// Poll events every five seconds and re-baseline every five minutes.
	// These return as soon as the scan is queued.
	if err := m.AddPeriodicScan(ctx, 5*time.Second, dnp3.Class123); err != nil {
		log.Fatal(err)
	}
	if err := m.AddPeriodicScan(ctx, 5*time.Minute, dnp3.ClassAll); err != nil {
		log.Fatal(err)
	}

	<-ctx.Done()
}
```

Three things to notice.

`Run` blocks, so it goes in its own goroutine, and cancelling the context is how
you stop it. It reconnects on its own: a dropped socket is not an error you need
to handle, it is the `Retry` policy doing its job.

**Every request method is safe to call from any goroutine.** `IntegrityPoll`,
`ScanRange`, `DirectOperate` and the rest submit a task to the session goroutine
and wait, so an HTTP handler can call them directly. They block until the
outstation answers or the context is done.

**Handler methods run on the session goroutine.** A handler that writes to a
slow database delays the next poll. If your consumer can be slow, use
`ChannelHandler` instead.

### Consuming updates from a channel

```go
h := master.NewChannelHandler(1024)
m := master.New(cfg, h)
go func() { _ = m.Run(ctx, ch) }()

for {
	select {
	case <-ctx.Done():
		return
	case u := <-h.Updates():
		switch u.Type {
		case dnp3.TypeBinary:
			save(u.Index, u.Binary.Value, u.Binary.Time)
		case dnp3.TypeAnalog:
			save(u.Index, u.Analog.Value, u.Analog.Time)
		case dnp3.TypeCounter:
			save(u.Index, u.Counter.Value, u.Counter.Time)
		}
	}
}
```

The updates channel is never closed — the handler may serve another `Run`
after this one ends — so `for range h.Updates()` would wait forever once the
session stops. Stop on the same context that stops the session.

The session never blocks on this channel. When the consumer falls behind,
updates are **dropped** and counted — a stalled UI must not stall the protocol.
If a complete record matters to you, size the buffer generously and watch
`h.Dropped()`.

### One-off requests

```go
// Re-baseline now.
if err := m.IntegrityPoll(ctx); err != nil {
	log.Println("integrity poll failed:", err)
}

// Read one group over one index range. Variation zero lets the outstation
// choose its default encoding, which is usually what you want.
_ = m.ScanRange(ctx, 30, 0, 0, 15) // analog inputs 0..15

// Only class 1 and 2.
_ = m.ScanClasses(ctx, dnp3.Class1|dnp3.Class2)
```

### Classifying failures

```go
err := m.IntegrityPoll(ctx)
switch {
case err == nil:
case errors.Is(err, dnp3.ErrTimeout):
	// the outstation did not answer within ResponseTimeout
case errors.Is(err, dnp3.ErrTaskFailed):
	// dropped before it ran, e.g. the outstation restarted
case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
	// we gave up, not the device
}
```

### Watching the session's health

```go
st := m.Stats()
log.Printf("connected=%v tasks=%d failed=%d timeouts=%d restarts=%d",
	m.Connected(), st.TasksRun, st.TasksFailed, st.ResponseTimeout, st.RestartsSeen)

if iin := m.LastIIN(); iin.HasError() {
	log.Println("outstation reports:", iin)
}
```

`RestartsSeen` climbing steadily means a device that keeps rebooting — worth an
alarm, because each restart throws away its event buffer.

### Cancelling a request

Cancelling the context, or letting its deadline pass, stops the request: if it
has not been sent it never will be, and no later step of a sequence follows.
It cannot undo what is already on the wire, so after a cancelled or timed-out
control, read the status point before trying again. The full rules are in the
[API reference](api.md#cancellation-and-concurrency).

### Freezing, classes and device management

```go
// Freeze the first four counters at midnight and hourly after, unanswered.
err := m.Freeze(ctx, master.FreezeRequest{
	Points:   []master.PointSet{master.PointRange(20, 0, 3)},
	At:       midnight,
	Interval: time.Hour, // whole milliseconds
	NoReply:  true,
})

// Move analog inputs 0..9 to event class 2.
err = m.AssignClass(ctx, dnp3.Class2, master.PointRange(30, 0, 9))

// What these do is the device's to define; many support none of them.
err = m.StopApplication(ctx, "logic")
err = m.SaveConfiguration(ctx)
result, err := m.ActivateConfiguration(ctx, "/config/new.ini")
if errors.Is(err, dnp3.ErrNotSupported) {
	// the device has no such function
}
```

---

## Building an outstation

An outstation is a database plus two hooks: an `Application` for the things the
stack cannot decide (the clock, restarts) and a `CommandHandler` for controls.

```go
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/channel"
	"github.com/dscsystems/go-dnp3/outstation"
)

// commands executes controls. It holds the session so that operating an output
// can also update the database, which is what makes the plant appear to react.
type commands struct {
	sess *outstation.Session
}

// SelectCROB must not operate anything. It answers whether we *would* accept.
func (c *commands) SelectCROB(index uint16, crob dnp3.ControlRelayOutputBlock) dnp3.CommandStatus {
	if index >= 4 {
		return dnp3.CommandNotSupported
	}
	return dnp3.CommandSuccess
}

func (c *commands) OperateCROB(index uint16, crob dnp3.ControlRelayOutputBlock, op outstation.OperateType) dnp3.CommandStatus {
	if index >= 4 {
		return dnp3.CommandNotSupported
	}

	on := crob.Code.IsClose() || crob.Code.OpType() == dnp3.ControlLatchOn
	now := dnp3.Now(time.Now())

	// Close the loop: the output moves, and so does the status point the
	// master reads back. Both changes in one Update, so they are reported as
	// one consistent set.
	c.sess.Update(func(db *outstation.Database) {
		db.UpdateBinaryOutputStatus(index, dnp3.BinaryOutputStatus{Value: on, Flags: dnp3.Online, Time: now})
		db.UpdateBinary(index, dnp3.Binary{Value: on, Flags: dnp3.Online, Time: now})
	})
	return dnp3.CommandSuccess
}

func (c *commands) SelectAnalog(index uint16, v outstation.AnalogOutput) dnp3.CommandStatus {
	if index >= 2 {
		return dnp3.CommandNotSupported
	}
	return dnp3.CommandSuccess
}

func (c *commands) OperateAnalog(index uint16, v outstation.AnalogOutput, op outstation.OperateType) dnp3.CommandStatus {
	if index >= 2 {
		return dnp3.CommandNotSupported
	}
	c.sess.Update(func(db *outstation.Database) {
		db.UpdateAnalogOutputStatus(index, dnp3.AnalogOutputStatus{
			Value: v.Value, Flags: dnp3.Online, Time: dnp3.Now(time.Now()),
		})
	})
	return dnp3.CommandSuccess
}

// app supplies the clock and the restart behaviour. Embedding NopApplication
// gives working defaults for anything we leave out.
//
// Accepting a clock write tells the master the outstation is now synchronized,
// so the write has to take effect: here it is kept as an offset from the host
// clock, which an outstation process should not be changing.
type app struct {
	outstation.NopApplication

	mu     sync.Mutex
	offset time.Duration
}

func (a *app) Now() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Add(a.offset)
}

func (a *app) WriteAbsoluteTime(t time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.offset = time.Until(t)
	return true
}

func (*app) SupportsWriteTime() bool    { return true }
func (*app) ColdRestart() time.Duration { return 30 * time.Second }
func (*app) WarmRestart() time.Duration { return 2 * time.Second }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cmds := &commands{}

	out := outstation.New(outstation.Config{
		LocalAddr:  10, // our link address
		RemoteAddr: 1,  // the master's

		Database: outstation.DatabaseConfig{
			Binary:             8,
			Analog:             4,
			Counter:            2,
			BinaryOutputStatus: 4,
			AnalogOutputStatus: 2,
			DefaultClass:       dnp3.Class1, // every point's events go to class 1
		},
		Events: outstation.EventBufferConfig{MaxEvents: 5000},

		// Push events rather than waiting to be polled. The master still has
		// to send ENABLE_UNSOLICITED for the classes it wants.
		Unsolicited: outstation.UnsolicitedConfig{
			Enabled:   true,
			HoldTime:  200 * time.Millisecond, // coalesce a burst into one response
			MaxEvents: 20,
		},
	}, &app{}, cmds)
	cmds.sess = out // the handler needs the session to write back

	// Point configuration, before Run: analog 0 carries fractions, so give it
	// a float variation, and a deadband so it does not chatter.
	if _, cfg, ok := out.Database().Analog(0); ok {
		cfg.StaticVariation = 5 // g30v5, single precision with flags
		cfg.EventVariation = 7  // g32v7, single precision with time
		cfg.Deadband = 0.1
		out.Database().Configure(dnp3.TypeAnalog, 0, cfg)
	}

	go func() {
		if err := out.Run(ctx, channel.TCPServer(":20000")); err != nil && ctx.Err() == nil {
			log.Println("outstation ended:", err)
		}
	}()

	// Feed the database from wherever the real measurements come from.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			v := 0.0 // replace with your own measurement
			out.Update(func(db *outstation.Database) {
				db.UpdateAnalog(0, dnp3.Analog{Value: v, Flags: dnp3.Online, Time: dnp3.Now(time.Now())})
			})
		}
	}
}
```

### Gapped indexes and freeze events

A count gives points `0..n-1`. A device whose indexes have gaps lists them:

```go
Database: outstation.DatabaseConfig{
	Binary:  8,
	Indexes: map[dnp3.PointType][]uint16{dnp3.TypeAnalog: {0, 1, 100, 2000}},

	// A freeze raises events only for the values it changed.
	FrozenEventsOnChange: true,
},
```

### Observing link status and broadcasts

The `Application` may also implement either of these. Both run on the session
goroutine and must not block.

```go
// app embeds outstation.NopApplication.
func (a *app) LinkStatusRequested(source uint16) { a.lastHeard.Store(time.Now().Unix()) }

func (a *app) BroadcastReceived(b outstation.Broadcast) {
	log.Printf("broadcast %v from %d", b.Function, b.Source)
}
```

### The rules that matter

**Update from `Session.Update`, not from `Database()` directly.** The database is
accessed under a lock, so a stray call will not corrupt it, but `Update` applies
your function as one batch — on the session goroutine, between requests, while
a master is connected — in the order the batches were submitted. That
serialises it against the protocol and keeps related changes together. Touching
`Database()` directly is fine *before* `Run` starts — that is where point
configuration belongs — but afterwards a change made outside `Update` can be
reported as a torn set of events. Do not call `Update` from inside an `Update`
function.

**Batch related changes into one `Update`.** A breaker opening and its alarm
asserting should be one call, so they become one consistent set of events rather
than a torn read.

**Set `Time` on your updates.** An event with no timestamp is an event a
sequence-of-events record cannot order. Use `dnp3.Now(t)` when your clock is
synchronised and `dnp3.Unsynchronized(t)` when it is not — do not claim
synchronisation you do not have.

**Set `Flags`.** A value with no `Online` bit reads as untrustworthy to every
master. When a source goes away, say so: `dnp3.CommLost` rather than a stale
value left in place, and rather than zero.

**A nil `CommandHandler` refuses everything.** `outstation.New(cfg, nil, nil)`
gives you `RejectingCommandHandler`, which answers `NOT_SUPPORTED` to every
control. That is deliberate: an outstation whose controls are not wired up must
say so, not silently report that a breaker operated.

**`Select` must not operate anything.** It answers whether the outstation would
accept the command. The stack holds the reservation for `SelectTimeout` (five
seconds by default) and calls `Operate` when the master follows through. Only
the master that selected may operate, and the reservation ends with the
connection.

**Command handlers run on the session goroutine.** Slow work there stalls the
protocol — but returning success before the operation completes is a claim you
cannot take back. If the plant takes ten seconds to move, the honest answer is
usually to return success on *accepting* the command and report the actual
movement through the status point, which is what the example above does.

---

## Transports

Every transport is a `channel.Channel`, and sessions do not care which one they
were given.

```go
// TCP client — a master dialling out.
ch := channel.TCPClient("10.0.0.5:20000", channel.DefaultRetry)

// TCP server — an outstation listening. One master at a time.
ch := channel.TCPServer(":20000")

// Serial. USB adapters disappear and come back; the retry policy handles it.
ch := channel.SerialChannel(channel.SerialConfig{
	Device:   "/dev/ttyUSB0",
	Baud:     9600,
	DataBits: 8,
	Parity:   channel.ParityNone,
	StopBits: channel.StopBits1,
}, channel.DefaultRetry)

// UDP. Empty RemoteAddr means "reply to whoever wrote last", which is what an
// outstation wants; a master sets it. PinPeer keeps to one peer.
ch := channel.UDPChannel(channel.UDPConfig{RemoteAddr: "10.0.0.5:20000"})

// In-process, for tests and demos.
masterSide, outstationSide := channel.Pipe()
```

`DefaultRetry` backs off from half a second to a minute with 20% jitter. The
jitter is not decoration: a substation that loses a switch brings every master's
connection down at the same instant, and without jitter they all retry in
lockstep and keep colliding. Use `channel.NoRetry` in tests and one-shot tools,
where a single failed attempt should be an error rather than a loop.

### Serial specifics

Over serial you almost certainly want link-layer confirmation, which is normally
off over TCP:

```go
master.Config{
	UseLinkConfirms: true,
	LinkRetries:     3,
	LinkTimeout:     2 * time.Second, // scale with the baud rate
}
```

And use `SyncTimeWithDelay` rather than `SyncTime` — see
[Time synchronisation](#time-synchronisation).

### Several stations on one line

A session owns its channel, and a serial port cannot be opened twice. So a
multi-drop line — one RS-485 pair with several outstations on it — needs
something between the sessions and the port. That is `multidrop.Bus`: it opens
the port once and hands each session a channel of its own.

```go
port := channel.SerialChannel(channel.SerialConfig{Device: "/dev/ttyUSB0", Baud: 9600},
	channel.DefaultRetry)

bus := multidrop.New(port, multidrop.Config{})
defer bus.Close()

for _, addr := range []uint16{10, 11, 12} {
	ch, err := bus.Add(multidrop.Station{LocalAddr: 1, RemoteAddr: addr, Master: true})
	if err != nil {
		log.Fatal(err) // two sessions the bus cannot tell apart
	}
	m := master.New(master.Config{
		LocalAddr:       1,
		RemoteAddr:      addr,
		UseLinkConfirms: true,
	}, handler)
	go func() { _ = m.Run(ctx, ch) }()
}
```

Nothing above the bus changes: each session still connects, reconnects and owns
its own stack, and it cannot tell the difference between its channel and a
socket. Set `Master: false` for an outstation session — the bus routes a master
by source address and an outstation by destination, and only masters wait their
turn to transmit.

The line is half duplex, so the bus lets one master's exchange finish before the
next one starts; `Config.Turnaround` bounds how long a silent outstation holds
everyone else up. What the bus does not do is pace the polls: three masters
asking for a class 0 poll every second on a 9600 baud line will queue behind
each other no matter what sits underneath them.

The same applies to a terminal server — several RTUs behind one TCP connection
to a serial gateway is the same line with a longer wire. Give the bus a
`channel.TCPClient` instead of a serial port.

#### When two callers don't know about each other

The example above works because one piece of code builds the `Bus` once and
hands out channels from it. That breaks down when two independent parts of a
program each reach for the same device without knowing the other exists — a
poller in one package, a diagnostic tool in another, both configured with
`/dev/ttyUSB0` — because each doing the right thing on its own reproduces the
exact problem multidrop solves, one layer up: two `Bus`es, two opens, the
second refused.

`multidrop.Registry` is where such callers meet:

```go
reg := multidrop.NewRegistry() // one per process, shared by whoever needs it

port := channel.SerialChannel(channel.SerialConfig{Device: "/dev/ttyUSB0", Baud: 9600},
	channel.DefaultRetry)
bus := reg.Open(port, multidrop.Config{})
defer reg.Release(bus)

ch, err := bus.Add(multidrop.Station{LocalAddr: 1, RemoteAddr: addr, Master: true})
```

Two calls to `reg.Open` for channels describing the same device — same serial
port at the same baud, same host and port for TCP — get the same `Bus` back;
the second caller's own channel object, now redundant, is closed automatically.
Neither caller has to know the other called `Open` first. Release the bus
through the registry rather than calling `bus.Close()` directly: the registry
counts how many callers are using it and only closes the line once the last one
lets go, so an early `Close()` from one caller cannot drop the line out from
under another still polling on it.

### TLS

```go
tlsCfg := channel.TLSConfig{
	CertFile: "master.crt",
	KeyFile:  "master.key",
	CAFile:   "ca.crt", // the authority that signed the outstation's certificate
}
ch, err := channel.TLSClient("10.0.0.5:20000", tlsCfg, channel.DefaultRetry)
if err != nil {
	log.Fatal(err) // bad certificate paths fail here, not at connect time
}
```

**Mutual authentication is mandatory and cannot be turned off.** DNP3 carries
controls that operate plant; a channel that authenticates only the server lets
anyone who can reach the port issue them. IEC 62351-3 requires both ends to
present certificates, and these constructors refuse to build a configuration
that does not. `MinVersion` defaults to TLS 1.2, the floor IEC 62351 sets.

TLS provides transport confidentiality and certificate authentication. DNP3
Secure Authentication is configured separately using `SecureAuthentication`
on both session configurations. The implemented symmetric subset uses locally
provisioned update keys and challenge/reply; see the
[device profile](device-profile.md#known-gaps) for its limits.

---

## Variations and precision

A *variation* is the encoding a point is reported in. It decides how many bits
the value gets, whether flags come with it, and whether a timestamp does.

The defaults are the widest **lossless** encoding for each type — but "lossless"
is about the wire format, not about your data. **The analog defaults are 32-bit
integers**, so an outstation configured by default reports `123.5` as `123`:

| Type | Static default | Event default |
| --- | --- | --- |
| Binary | g1v2 (with flags) | g2v2 (absolute time) |
| DoubleBitBinary | g3v2 | g4v2 |
| Counter | g20v1 (32-bit, flags) | g22v5 (with time) |
| FrozenCounter | g21v1 | g23v5 |
| Analog | **g30v1 (32-bit integer, flags)** | **g32v3 (32-bit integer, time)** |
| BinaryOutputStatus | g10v2 | g11v2 |
| AnalogOutputStatus | g40v1 | g42v3 |

If a point carries fractions, configure it:

```go
_, cfg, ok := db.Analog(0)
if ok {
	cfg.StaticVariation = 5 // g30v5, single precision with flags
	cfg.EventVariation = 7  // g32v7, single precision with time
	db.Configure(dnp3.TypeAnalog, 0, cfg)
}
```

**Read the current config back before changing one field.** `Configure` replaces
the whole `PointConfig`. A zero `StaticVariation` or `EventVariation` falls back
to what was there, but a zero `Class` means `ClassNone` — so passing a fresh
struct with only a variation set silently switches that point's events off.

On the master side, `ScanRange` takes a variation too. Pass zero and let the
outstation choose: it knows which encoding carries its points without loss.

`dnp3.AnalogFitsIn16` and `AnalogFitsIn32` are there for an outstation deciding
whether a requested narrow variation can carry a reading.

---

## Events, classes and deadbands

An event is generated when a point's value or quality changes **and** the point
is assigned to an event class. `dnp3.ClassNone` suppresses a point's events
entirely, which is what you want for a noisy point nobody watches.

For analogs and counters, a *deadband* says how far the value must move before
the change is worth an event:

```go
_, cfg, _ := db.Analog(0)
cfg.Deadband = 0.5
db.Configure(dnp3.TypeAnalog, 0, cfg)
```

The comparison is against the value last **reported**, not the value last
stored. That distinction is the difference between a working deadband and the
classic bug: comparing against the stored value lets a point drift indefinitely
in deadband-sized steps without ever reporting, hiding a slow ramp toward a
limit.

A master can set deadbands remotely, which is the usual answer to an analog that
chatters:

```go
_ = m.WriteDeadband(ctx, map[uint16]float32{0: 0.5, 4: 10})
```

At most 255 points per request — the limit of the one-octet count.

### The event buffer

Events are queued, **selected** when they go into a response, and only
**removed** when the master confirms that response. If the confirmation never
arrives they go back on the queue and are re-sent. An outstation that dropped
events at transmission would lose exactly the data a sequence-of-events record
exists to preserve, and lose it silently.

Size the buffer for the worst burst you expect, not the average:

```go
Events: outstation.EventBufferConfig{MaxEvents: 5000}, // default is 1000
```

On overflow the **oldest** events are discarded and the overflow is latched into
the internal indications, which is the only way the master learns there is a
hole in its record. Watch for it:

```go
if out.Events().Overflowed() {
	log.Println("event buffer overflowed: the master's record has a gap")
}
```

### Unsolicited reporting

Two switches, one at each end:

```go
// Outstation: the device-level capability.
Unsolicited: outstation.UnsolicitedConfig{
	Enabled:        true,
	HoldTime:       200 * time.Millisecond, // a burst becomes one response
	MaxEvents:      20,                     // ...or send at 20 queued, whichever first
	ConfirmTimeout: 5 * time.Second,
	MaxRetries:     3,
},

// Master: the classes it actually wants.
UnsolClassMask: dnp3.Class123,   // enabled automatically after the integrity poll
// or, at any time:
_ = m.EnableUnsolicited(ctx, dnp3.Class123)
_ = m.DisableUnsolicited(ctx, dnp3.Class123)
```

Setting `HoldTime` to zero sends as soon as an event appears, which turns a
100-point plant trip into 100 responses.

An unconfirmed response is re-sent unchanged after each `ConfirmTimeout`, up to
`MaxRetries` times. Once those run out the outstation puts the events back in
the queue, where the next poll collects them, waits one more `ConfirmTimeout`,
and then starts again with a fresh response carrying whatever is queued. It
never stops for good: against a master that has gone away, expect
`MaxRetries + 1` transmissions every `(MaxRetries + 2) × ConfirmTimeout` while
events are pending — with the defaults, four every 25 seconds. **Keep polling
even when you use unsolicited reporting**: until a response is confirmed, a poll
is the only way the events are guaranteed to arrive. Unsolicited is an
optimisation, not a substitute for a poll schedule.

---

## Controls

```go
// Select-before-operate: the outstation gets a chance to refuse before
// anything in the substation moves.
res, err := m.SelectAndOperate(ctx, master.Trip(3, 1000))
if err != nil {
	log.Println("trip failed:", err) // includes the per-point status
}

// Direct operate: one pass, no reservation.
res, err = m.DirectOperate(ctx, master.AnalogOutputFloat32(7, 13.75))

// Several points in one request.
res, err = m.DirectOperate(ctx,
	master.LatchOn(1),
	master.LatchOff(2),
	master.Close(3, 1000),
)
```

The constructors:

| Constructor | What it sends |
| --- | --- |
| `master.Trip(index, pulseMillis)` | CROB, pulse-on with the trip coil |
| `master.Close(index, pulseMillis)` | CROB, pulse-on with the close coil |
| `master.LatchOn(index)` / `LatchOff(index)` | CROB, latch |
| `master.CROB(index, crob)` | any control relay output block you build |
| `master.AnalogOutputInt16/Int32/Float32/Float64(index, v)` | g41 setpoints |

The `index` these take is 16-bit, but measurements arrive with the full 32-bit
index the outstation reported (`dnp3.Indexed.Index`). The two are usually the
same number; when you command a point you found by reading it, check that its
index fits rather than converting it, because `uint16(70000)` is point 4464:

```go
if v.Index > math.MaxUint16 {
	return fmt.Errorf("point %d is beyond the 16-bit command index", v.Index)
}
res, err := m.SelectAndOperate(ctx, master.LatchOn(uint16(v.Index)))
```

**Use `SelectAndOperate` for operator-initiated controls on plant that matters.**
The select is not a formality: it is the outstation's opportunity to say "not
that point, not right now" before anything moves, and a failed select is never
followed by an operate. `DirectOperate` is the right choice for automated
action, where there is no operator to protect.

The two requests of a select-and-operate are chained internally so nothing can
be scheduled between them — the standard requires the OPERATE to carry the
sequence number one above the SELECT, and a periodic poll landing in the middle
would make the outstation reject the operate with `NO_SELECT`.

### Checking the outcome

A multi-command request can partially succeed, so check per point:

```go
res, err := m.DirectOperate(ctx, master.LatchOn(1), master.LatchOn(2))
if err != nil {
	for i, st := range res.Statuses {
		if !st.OK() {
			log.Printf("point %d: %s", res.Commands[i].Index, st)
		}
	}
}
```

`err` is non-nil when any command failed, and `res` is populated either way.
`res.OK()` is false unless every status is `SUCCESS`, because treating a partial
success as success would tell an operator a breaker operated when it did not.
The echo must also account for every command sent, with the same point and
values; one it does not is reported `UNDEFINED`.

`DirectOperateNoReply` exists for the cases where no answer is wanted. Nothing
comes back, so nothing can be checked — it returns as soon as the request is on
the wire.

---

## Time synchronisation

An outstation asserts `NEED_TIME` when its clock wants setting. Which procedure
you use depends on the link:

```go
// Ethernet: write the time directly. Transit delay is negligible against the
// outstation's timestamp resolution.
_ = m.SyncTime(ctx)

// Serial, or any slow link: measure the turnaround first, then write a time
// already corrected for the one-way transit.
_ = m.SyncTimeWithDelay(ctx)

// Or set an explicit time.
_ = m.WriteTime(ctx, someTime)
```

Over a 1200 baud link the one-way transit is easily tens of milliseconds.
Without the correction the outstation's clock lands late by that amount, and
every event it stamps goes into the past.

On the outstation side, `Application.SupportsWriteTime` decides whether clock
writes are accepted at all, and `WriteAbsoluteTime` can reject an individual
one. A device with a GPS clock should refuse.

A clock set once drifts from then on. `Config.Clock.SyncInterval` makes the
outstation ask for the time again that long after each write, and
`Config.Clock.Holdover` is how much longer it trusts its clock if the master
does not answer; after that it reports its time as unsynchronized. The zero
value trusts one write forever, which suits a device whose clock is
disciplined by something else.

---

## Device attributes

Group 0 is the device's own answer to "what are you?" — vendor, model, firmware
version, serial number, and how many points of each kind it has. Reading them is
one request, and it is the first thing worth doing against an unfamiliar panel:
a drawing describes the device that was specified, and this describes the one
that is actually on the end of the wire.

```go
attrs, err := m.ReadAttributes(ctx)     // the standard set, in one request
for _, a := range attrs {
	fmt.Println(a.Name(), a.Value())     // product name and model  RTU-9000
}

a, err := m.ReadAttribute(ctx, 0, 250)  // or one, by number

list, err := m.ReadAttribute(ctx, 0, dnp3.AttrList) // or which ones it has
fmt.Println(list.Value())               // the variations, e.g. 239 240 241 250
```

The last form asks what a set holds without reading the values: the answer is a
single attribute whose `List()` gives each variation the device implements and
whether a master may write it.

`dnp3.ErrNotSupported` means the device implements no attributes at all, which
is worth telling apart from a device that implements them and has none to
report.

The variation *is* the attribute — 250 is the product name, not "the product
name encoded one way" — so there is no codec table, and an attribute a vendor
invented for itself decodes exactly as well as one the standard named. Its value
carries its own type and length. This library prints names for the standard
set's variations, numbered as in IEEE 1815-2012's set 0; anything else comes
back numbered, because guessing what a vendor calls something it invented is
worse than saying `attribute 17`.

### Serving them from an outstation

```go
cfg.Attributes = []dnp3.Attribute{
	objects.StringAttribute(252, "DSC Systems"),
	objects.StringAttribute(250, "RTU-9000"),
	objects.StringAttribute(242, "2.1.0"),
	objects.StringAttribute(248, "SN-00042"),
}
```

The point counts and the fragment sizes are **not** in that list: the outstation
derives them from the same configuration that sizes its database — variations
221, 224, 229, 233, 236 and 239 for the counts, 240 and 241 for the fragment
sizes. A count configured by hand is a count that drifts from the database it
describes the first time somebody adds a point.

An attribute the device does not have is refused with the object-unknown
indication rather than answered with something else. Variation 255 — "which
attributes do you have" — is answered with the list of everything the set
holds, derived and configured alike, each marked writable if it is listed in
`Config.WritableAttributes`.

A write to group 0 is accepted for an attribute listed in
`Config.WritableAttributes`, provided the value has the same type as the one
configured; `Config.AttributeWrite`, if set, may persist or reject it. Every
other attribute is read-only.

`Config.DisableAttributes` makes the outstation a device without attributes:
group 0 is refused with OBJECT_UNKNOWN, the derived counts included.

---

## File transfer

Group 70 moves files: configuration, firmware, event logs, and the directory
listings that say what is on the device. It is unlike the rest of DNP3 — no
point indexes, no measurements, just a path, a handle and numbered blocks.

### Reading and writing from a master

```go
// Into memory, capped at master.MaxFileSize.
data, err := m.ReadFileBytes(ctx, "/config/settings.xml")

// Or streamed, for anything large.
f, err := os.Create("settings.xml")
n, err := m.ReadFile(ctx, "/config/settings.xml", f)

// Writing declares the size up front, because the open command carries it.
err = m.WriteFileBytes(ctx, "/config/settings.xml", data)
err = m.WriteFile(ctx, "/firmware.bin", file, uint32(size))

entries, err := m.ReadDirectory(ctx, "/")
for _, e := range entries {
	fmt.Println(e) // drwxr-xr-x     4096 logs
}

err = m.DeleteFile(ctx, "/logs/old.log")
info, err := m.FileInfo(ctx, "/config/settings.xml")
```

Two things to know before you use these in anger.

**A transfer holds the session for its whole duration.** The steps are chained
so nothing can be scheduled between them, which means polls queued behind a
large file wait for it. Over Ethernet a megabyte is seconds; over 9600 baud
serial a firmware image is the better part of an hour, and nothing else on that
line moves meanwhile. Transfer during a maintenance window, not from the poll
loop.

**Failures come in two kinds**, and the difference decides whether retrying is
worth anything:

```go
if _, err := m.ReadFileBytes(ctx, name); err != nil {
	switch {
	case errors.Is(err, dnp3.ErrFileTransfer):
		// The outstation refused, and said why: not found, permission denied,
		// locked by another master. The message names the status.
	case errors.Is(err, dnp3.ErrNotSupported):
		// The device has no file transfer at all.
	case errors.Is(err, dnp3.ErrTimeout):
		// It did not answer.
	}
}
```

A transfer that fails or is cancelled part way through releases the handle: a
read is closed and a write aborted. An outstation left holding one refuses the
next transfer until its own timeout expires. Once the call has returned, your
writer or reader is no longer used.

`WriteFile` reads exactly `size` octets; a source that ends early is an error,
not a shorter file.

### Serving files from an outstation

File transfer is off unless you configure a handler. It hands a master authority
over a filesystem across a protocol with no authentication of its own, so it is
opt-in rather than opt-out:

```go
files, err := outstation.OpenDir("/var/lib/rtu/public")
if err != nil {
	log.Fatal(err)
}
defer files.Close()
files.ReadOnly = true // publish the files, do not accept new ones

out := outstation.New(outstation.Config{
	LocalAddr:  10,
	RemoteAddr: 1,
	Files:      outstation.FileConfig{Handler: files},
}, nil, nil)
```

`OpenDir` serves one directory and nothing above it. It is built on `os.Root`,
so a master asking for `../../etc/passwd` — or for a symlink pointing there — is
refused by the operating system rather than by string matching this library
would have to get right. Serve the narrowest directory that does the job, and
set `ReadOnly` unless the master genuinely needs to write. It writes in place,
so a write that does not complete leaves the file partly written.

For anything else — files synthesised on demand, a database behind a path, an
allowlist — implement `FileHandler` yourself:

```go
type FileHandler interface {
	Info(name string) (dnp3.FileInfo, dnp3.FileStatus)
	List(name string) ([]dnp3.FileInfo, dnp3.FileStatus)
	OpenRead(name string) (io.ReadCloser, dnp3.FileInfo, dnp3.FileStatus)
	OpenWrite(name string, mode dnp3.FileMode, size uint32) (io.WriteCloser, dnp3.FileStatus)
	Delete(name string) dnp3.FileStatus
}
```

If the writer `OpenWrite` returns also has an `Abort() error` method
(`FileAborter`), a write that does not complete calls it instead of `Close`.
Buffer what arrives, install it in `Close` and discard it in `Abort`, and a
failed upload leaves the old file as it was.

Every method returns a status rather than an error, because the status is what
goes on the wire: a master distinguishes a missing file from a denied one, and
flattening both into "failed" leaves it unable to tell whether retrying could
ever work. The session calls the handler from its own goroutine, one call at a
time, so no locking is needed — and it encodes directory listings itself, so an
implementation never sees the wire format.

An outstation serves one transfer at a time; a second open is refused with
`TOO_MANY_OPEN`. A transfer that goes quiet is closed after
`FileConfig.Timeout`, and one still open when the connection drops goes with it.

---

## Testing without hardware

`channel.Pipe` connects a full master to a full outstation in memory: the real
link, transport, application and object layers, with no socket and no hardware.
Every integration test in this repository runs over it, and it is the fastest
way to develop against a device you do not have.

```go
func TestMyMaster(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	masterSide, outstationSide := channel.Pipe()

	out := outstation.New(outstation.Config{
		LocalAddr: 10, RemoteAddr: 1,
		Database: outstation.DatabaseConfig{Binary: 4, Analog: 2, DefaultClass: dnp3.Class1},
	}, nil, nil)

	h := &myHandler{}
	m := master.New(master.Config{
		LocalAddr: 1, RemoteAddr: 10,
		ResponseTimeout: 2 * time.Second,
	}, h)

	go func() { _ = out.Run(ctx, outstationSide) }()
	go func() { _ = m.Run(ctx, masterSide) }()

	out.Update(func(db *outstation.Database) {
		db.UpdateBinary(0, dnp3.Binary{Value: true, Flags: dnp3.Online})
		db.UpdateAnalog(0, dnp3.Analog{Value: 42, Flags: dnp3.Online})
	})

	if err := m.IntegrityPoll(ctx); err != nil {
		t.Fatalf("integrity poll: %v", err)
	}
	// ...assert on what the handler received
}
```

Wait for `m.Connected()` before asserting on anything timing-sensitive.

For a more demanding target, `dnp3-outstation` simulates plant that behaves like
plant and injects the faults that break masters:

```console
$ dnp3-outstation -inject event-storm=500
$ dnp3-outstation -inject restart-after=5m
$ dnp3-outstation -inject offline-every=30s
```

Those are the conditions a master's error handling is usually wrong about, and
the hardest to arrange with real equipment.

---

## Decoding traffic

The `decoder` package turns octets into a structured tree — which is what the
terminal explorer, the logs and `dnp3-decode` all render, none of them
re-implementing any parsing.

```go
d := decoder.New(decoder.DirRx, nil)

d.Feed(bytesFromTheSocket, func(tr decoder.Trace) {
	var sb strings.Builder
	tr.Render(&sb, false) // true adds a hex dump
	log.Print(sb.String())

	// Or walk it structurally.
	if tr.App != nil {
		for i, h := range tr.App.Objects {
			for _, v := range tr.App.Values[i] {
				log.Printf("g%dv%d [%d] %s %s", h.Group, h.Variation, v.Index, v.Value, v.Flags)
			}
		}
	}
})
```

**One `Decoder` per direction per connection.** It holds link and transport
state; feeding both directions into one would interleave two independent
transport sequences and produce nonsense. Call `Reset` when the connection
comes back.

`tr.App` is nil for frames that did not complete a fragment — a fragment can
span nine frames, and only the last one finishes it. Always check.

For a single self-contained frame with no session state, use
`decoder.DecodeFrame(nil, data)`.

Decoded values are formatted strings, because every consumer of the decoder
wants text. If you need typed measurements, use the `objects` codecs or run a
real master session.

---

## The command-line tools

Four programs ship with the library. They are usable tools and also worked
examples — `cmd/dnp3-master` in particular is a reasonable model for a real
polling application.

Each has its own README with the full flag reference, configuration file format
and output shapes: [`dnp3-explorer`](../cmd/dnp3-explorer/README.md),
[`dnp3-master`](../cmd/dnp3-master/README.md),
[`dnp3-outstation`](../cmd/dnp3-outstation/README.md),
[`dnp3-decode`](../cmd/dnp3-decode/README.md). What follows is the short version.

### `dnp3-explorer` — a terminal browser for one outstation

```console
$ dnp3-explorer -demo                        # a full outstation in-process, no hardware
$ dnp3-explorer -host 10.0.0.5:20000 -remote 10 -poll 2s
```

Seven screens: session overview, the point table, the sequence of events, the
activity log, the device's files, the security events the master saw, and a key
reference. Points can be filtered on
anything in the row and sorted by value or by quality — worst first, which is how
you find the broken points in a device with a thousand good ones. `e` exports
what is on screen, after the filter and the sort, as CSV.

**Unsolicited reporting is asked for by default**, and `u` / `U` change that. The
choice is part of the connection rather than a one-off request: the master's
startup sequence asks again on every reconnect, so an operator who turned it off
and then lost the link for a moment would otherwise find it back on. The Session
panel says which it is — "asked for" rather than "on", because only the
outstation decides whether anything actually arrives. `-unsolicited=false` starts
with it off.

The Overview's **Device** panel is group 0: the tool reads the device's
attributes once, automatically, when the link comes up, and shows the nameplate
— vendor, product, version, serial — with the point counts summarised onto one
row. `a` reads them again. A device that implements none says so in the panel
rather than in the log, and the Session panel carries the identity as a single
line so it survives on a short terminal.

The Files screen is group 70 file transfer: `enter` opens a directory or reads a
file into the pane — text as text, anything else as a hex dump — `w` saves it to
local disk, `W` sends a local file up, and `D` deletes one. Devices disagree
about what their root is called, so `:` types a path and `-file-root` sets the
one the screen opens on; a listing that fails says as much. Sending and deleting
always ask first, whatever `-no-confirm` says: a control is one message and
reversible by another, while a file transfer replaces something the device may
be running on. In `-demo` the simulated device carries files of its own, so the
screen has something to browse without hardware.

Controls are deliberate: `enter` on an output opens a dialog naming exactly what
will be sent, select-before-operate by default, with a confirmation before
anything moves. `-direct` and `-no-confirm` turn that off for the situations
that need it, and while `-no-confirm` is in effect the toolbar says so.

Points are shown at whatever index the outstation reports, 32-bit ones
included. A point above 65535 can be watched but not controlled — commands carry
16-bit indexes — so the explorer refuses with a warning rather than send the
control to whichever point the narrowed index happens to name.

`C` edits the connection while it runs — address, both link addresses, timeouts,
poll interval — and applies it by tearing the session down and bringing a new one
up in place. A link address read off a drawing is a guess until something
answers, and restarting the tool to try 11 instead of 10 is how ten minutes of
commissioning becomes an afternoon.

### `dnp3-master` — poller, recorder and control tool

```console
$ dnp3-master -host 127.0.0.1:20000 -record ./data -listen :8080
$ dnp3-master -config sites.yaml -v
$ dnp3-master -host 127.0.0.1:20000 operate trip 0
```

Recording is CSV: `values.csv` for the current picture, `events.csv` for the
sequence of record, kept separate because a sequence-of-events file with poll
data mixed into it is no longer a sequence of events. Files are appended and
flushed per row — a recorder that loses the last minute of an outage to a buffer
is worse than one that writes a little more slowly.

`-listen` serves `/status`, `/points` and `/healthz`.

### `dnp3-outstation` — a simulated RTU

```console
$ dnp3-outstation                             # a default substation on :20000
$ dnp3-outstation -points                     # print the point list and exit
$ dnp3-outstation --config substation.yaml
$ dnp3-outstation --inject event-storm=500 --inject offline-every=30s
```

The points behave like plant: a breaker stays open once tripped and takes time
to travel, an analog ramps rather than jumping, and a control closes the loop.

Analog outputs are held rather than forgotten: writing a setpoint and reading
it back is how an operator confirms one landed, so the simulator assumes what it
is written, refuses values outside the configured range, and drives the analog
input at the same index to stand in for the plant.

It reports device attributes: a vendor, model, version and serial number that
say plainly that this is a simulator, plus the point counts and fragment sizes
derived from the plant it is simulating. The `device:` section of the YAML sets
them by name rather than by number, and `-no-attributes` turns them off so a
master can meet a device that reports none.

It also serves files, so a master's file transfer has something to talk to. By
default they are synthesised in memory — the device's identification, its
running configuration, a point list and an event log — and nothing on the host is
exposed. `-files DIR` serves a real directory instead and nothing above it,
`-files-read-only` refuses writes and deletes, and `-no-files` turns the feature
off so a master can be tested against a device that reports it has none.

```console
$ dnp3-outstation -files ./device-files -files-read-only
```

### `dnp3-decode` — offline frame decoder

```console
$ dnp3-decode 05 64 05 C0 0A 00 01 00 B1 AC
$ dnp3-decode -x -f capture.hex
$ cat capture.hex | dnp3-decode -s
```

It reads Wireshark hex-dump exports directly — the offset column and ASCII
gutter are recognised and dropped. `-s` reassembles fragments spanning several
frames; `-x` adds a hex dump.

---

## Logging and observability

Both sessions take an `*slog.Logger`. Nil discards everything.

```go
log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

m := master.New(master.Config{ /* … */ Log: log }, handler)
```

The master tags its logger with `role=master` and the outstation link address,
so several sessions in one process stay distinguishable. Debug level includes
per-frame protocol activity, which is verbose enough to be worth a level switch
in production.

For metrics, poll `Stats()` on either session. The fields worth alarming on:

| Field | Meaning |
| --- | --- |
| `master.Stats.ResponseTimeout` | the outstation is not answering |
| `master.Stats.TasksFailed` | polls or commands giving up after retries |
| `master.Stats.RestartsSeen` | a device that keeps rebooting; each restart loses its event buffer |
| `master.Stats.Connections` | climbing means a flapping link |
| `outstation.Stats.ConfirmTimeouts` | the master is not confirming; events are being re-sent |
| `outstation.Stats.MalformedRequests` | something on the wire is wrong |
| `outstation.Stats.CommandsRejected` | controls are being refused |

### Security events

Logs and counters tell you that something went wrong. Security events tell
you what, from where, and whether it looks hostile. Set `Config.Security` on
either session, and each connection from an unexpected address, refused
certificate, changed MAC, malformed or replayed request, control, restart,
authentication failure and flood arrives as a typed event:

```go
out := outstation.New(outstation.Config{
    // ...
    IdleTimeout:  2 * time.Minute, // free the slot from a silent client
    WriteTimeout: 10 * time.Second,
    Security: &secevent.Policy{
        Sink:         secevent.JSONLinesSink(eventsFile),
        AllowedPeers: []netip.Prefix{netip.MustParsePrefix("10.0.4.0/24")},
    },
}, appl, cmds)
```

A policy only reports unless you ask it to refuse something. Refusing covers
unlisted peers, other master addresses, functions a read-only device should
never run, and floods. See the [security guide](security.md) for the policy,
the MAC address caveats, deployment advice and the full event catalogue.

---

## Troubleshooting

**Nothing happens at all — no error, no data.**
Almost always the link addresses. Frames addressed to a station that is not
listening are dropped silently by design. Check `LocalAddr` and `RemoteAddr` on
both ends and that they are mirror images: the master's `RemoteAddr` is the
outstation's `LocalAddr`. `dnp3-explorer` lets you edit them live with `C`,
which is the fastest way to find the right pair.

**The connection establishes, but every poll times out.**
The socket is right and the addresses are not, or the outstation is answering a
different master. Run `dnp3-decode` over a capture and look at the link header:
the source and destination addresses are in plain sight.

**Analog values arrive truncated.**
The default analog variations are 32-bit integers. Configure the point for a
float variation — see [Variations and precision](#variations-and-precision).

**A point's events stopped arriving after I configured it.**
`Configure` replaces the whole `PointConfig`, and a zero `Class` is `ClassNone`.
Read the config back, change the field, write it back.

**Events arrive late or in bursts.**
That is `HoldTime` doing its job. Lower it, or lower `MaxEvents`, if latency
matters more than the frame count.

**The master's picture is missing changes.**
Either the points are not assigned to an event class, or their deadband is too
wide, or the event buffer overflowed. Check `out.Events().Overflowed()` and the
`EVENT_BUFFER_OVERFLOW` indication.

**`DEVICE_RESTART` keeps appearing.**
The device is rebooting. Its event history is gone each time, so only an
integrity poll makes the picture correct again — which `IntegrityOnStartup: true`
does automatically on every reported restart.

**Commands return `NO_SELECT`.**
The select expired, or something was scheduled between the select and the
operate. This library chains them so nothing can interleave, so on a real device
suspect a `SelectTimeout` shorter than the round trip.

**Commands return `NOT_SUPPORTED` from my own outstation.**
You passed a nil `CommandHandler`. That gives you `RejectingCommandHandler`.

**Updates from `ChannelHandler` are missing.**
The consumer is not keeping up and updates were dropped. Check `Dropped()`, and
either enlarge the buffer or make the consumer faster.

**A `-race` failure in outstation code.**
Something is touching `Database()` from outside the session goroutine after
`Run` started. Move it into `Session.Update`.

---

## Before you put it in a substation

- The API is not stable yet. Pin a commit.
- Nothing here is a certified conformance claim. Read the
  [device profile](device-profile.md), including its **known gaps** section, and
  check that what you rely on is actually implemented.
- A `TCPServer` outstation serves **one master at a time**. If two SCADA systems
  poll the device, that is a session per connection and it is not implemented.
- Self-address (0xFFFC) discovery is opt-in with outstation `Config.SelfAddress`.
  Broadcast is received and executed but never answered; authentication-enabled
  outstations refuse unauthenticated critical broadcasts.
- Turn on security events (`Config.Security`) and the outstation's
  `IdleTimeout` and `WriteTimeout`. See the [security guide](security.md).
- Use TLS with mutual authentication for anything that leaves a locked cabinet.
  TLS and DNP3 Secure Authentication are separate features; the latter currently
  implements symmetric key exchange and critical-request challenge/reply.
- Size the event buffer for the worst burst, and alarm on the overflow
  indication.
- Keep polling even with unsolicited reporting enabled.
- Set `IntegrityOnStartup` so a device restart re-baselines automatically.
- Prefer `SelectAndOperate` for anything an operator initiates.

### Deployment checklist

| Area | Check |
| --- | --- |
| UDP | Set `RemoteAddr` on the master. On the outstation use `PinPeer`, or `AllowedPeers` with `RejectUnlisted`: otherwise any host that can reach the port is served |
| TLS | Mutual authentication with a CA you control; pin the expected certificates with `TLSConfig.VerifyConnection` if it signs more; set `HandshakeTimeout`; watch `tls.cert_expiring` |
| Authentication | SAv5 where TLS cannot reach, with a provisioned update key per user and an `Authorize` callback. It is symmetric key only, without remote key management or aggressive mode |
| Controls | A `CommandHandler` whose `Select` moves nothing; `SelectAndOperate` for operators; `MaxControlsPerRequest`; `FunctionPolicy{ReadOnly: true}` for monitoring-only devices |
| Timeouts | Context deadlines on every request; `ResponseTimeout` sized to the link; `WriteTimeout` on both ends; `IdleTimeout` and `FrameAssemblyTimeout` on the outstation; `KeepAlive` on the master |
| After a failure | A cancelled or timed-out control may still have operated: verify from the status point before repeating it |
| Files | Leave file transfer off unless needed; serve a dedicated directory; require authentication |
- Run `make check` and `make fuzz-short` if you fork or modify the stack. The
  parsers face bytes from devices you do not control over links that corrupt
  them, which is why fuzzing is part of the normal gate here rather than an
  occasional extra.

---

## See also

- [API reference](api.md) — every exported type and function
- [Security events](security.md) — reporting, policy and deployment guidance
- [Device profile](device-profile.md) — supported features and known gaps
- [`SKILL.md`](../SKILL.md) — condensed reference for AI coding agents
