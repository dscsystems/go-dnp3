# go-dnp3 API reference

Complete reference for the exported API of every importable package.

For a task-oriented introduction — how to build a master, how to build an
outstation, how to test either without hardware — read the
[user guide](user-guide.md) first. This document is the reference you come back
to.

```
import "github.com/dscsystems/go-dnp3"
```

**Status: the API is not yet stable.** `dnp3.Version` is `0.5.3`. Names and
signatures may change before 1.0.

## Packages

| Package | Import path | What it is |
| --- | --- | --- |
| `dnp3` | `github.com/dscsystems/go-dnp3` | Value types shared by the whole stack: measurements, quality flags, timestamps, commands, errors |
| `master` | `…/master` | The master role: polls outstations, receives events, issues controls |
| `outstation` | `…/outstation` | The outstation role: holds measurements, answers polls, executes controls |
| `channel` | `…/channel` | Transports: TCP, TLS, UDP, serial, in-process pipe |
| `multidrop` | `…/multidrop` | One channel shared by several sessions: multi-drop serial, serial gateways |
| `decoder` | `…/decoder` | Structured protocol traces for logging and tooling |
| `objects` | `…/objects` | Group/variation codecs and the object descriptor table |
| `secevent` | `…/secevent` | Security events: kinds, sinks, dispatcher, and the policy that turns reporting on |
| `netpeer` | `…/netpeer` | Peer MAC lookup and MAC/IP history, usable with any `net.Conn` |

Groups 0 and 70 are hand-written rather than generated: their objects carry
their own length, and group 0's variation is the attribute's identity rather
than an encoding, so no table could hold a row per attribute a device might
invent.

`internal/link`, `internal/transport`, `internal/app` and `internal/stack` are
not importable. See [Internal types in the public API](#internal-types-in-the-public-api)
for the one place that leaks through.

---

# Package dnp3

The root package holds the value types every other package speaks in. It has no
sessions and no I/O.

```go
const Version = "0.9.1"
```

## Measurements

Every measurement carries a value, a quality octet and a timestamp. Static
variations simply leave the timestamp invalid.

```go
type Binary struct {
    Value bool
    Flags Flags
    Time  Timestamp
}

type DoubleBitBinary struct {
    Value DoubleBit
    Flags Flags
    Time  Timestamp
}

type Counter struct {
    Value uint32   // wraps rather than saturating
    Flags Flags
    Time  Timestamp
}

type FrozenCounter struct {
    Value uint32   // a counter captured at a freeze command
    Flags Flags
    Time  Timestamp
}

type Analog struct {
    Value float64  // every analog variation is carried as float64
    Flags Flags
    Time  Timestamp
}

type BinaryOutputStatus struct {
    Value bool
    Flags Flags
    Time  Timestamp
}

type AnalogOutputStatus struct {
    Value float64
    Flags Flags
    Time  Timestamp
}

type OctetString []byte

const MaxOctetStringLen = 255
```

The stack carries every analog variation — 16-bit, 32-bit, single and double
precision — as a `float64` and narrows only at the encoding boundary. A point
configured for a 32-bit integer variation will report `123.5` as `123`; that is
the encoding doing what it says, not a bug. See
[Variations and precision](user-guide.md#variations-and-precision).

```go
type Indexed[T any] struct {
    Index uint32
    Value T
}
```

`Indexed` pairs a measurement with the point index it was reported at. Handler
methods receive `[]Indexed[T]`.

**`Index` is 32 bits** because that is what the protocol can carry: an object
header may address points with a four-octet range or index prefix. A master
reports every index exactly as the outstation sent it. It used to be 16 bits,
and narrowing to fit delivered point 70000 as point 4464 — a real measurement
attributed to the wrong point, with nothing to say so.

The receive side is the only 32-bit part of the API. Everything the library
*addresses* is still 16-bit: the outstation's [`Database`](#database), its
[`CommandHandler`](#commandhandler), and the master's
[command constructors](#building-commands). An index you received does not
always fit one you can send, so check it rather than converting it:

```go
// Not uint16(v.Index): past 65535 that addresses a different point.
if v.Index > math.MaxUint16 {
    return fmt.Errorf("point %d cannot be commanded: commands carry 16-bit indexes", v.Index)
}
cmd := master.LatchOn(uint16(v.Index))
```

*Upgrading from a release with a 16-bit `Index`:* the compiler finds every
affected line. Widen map keys and fields that store `Index` to `uint32` — the
values are unchanged for every point below 65536 — and use the check above
wherever an index goes back out to a 16-bit API.

### DoubleBit

```go
type DoubleBit uint8

const (
    DoubleBitIntermediate  DoubleBit = 0 // both contacts open: the device is moving
    DoubleBitDeterminedOff DoubleBit = 1 // open
    DoubleBitDeterminedOn  DoubleBit = 2 // closed
    DoubleBitIndeterminate DoubleBit = 3 // both contacts closed, which is impossible
)

func (d DoubleBit) String() string
```

The numeric values are the on-the-wire encoding. A double-bit input reports a
two-contact device — typically a breaker with separate open and closed auxiliary
contacts — and can therefore distinguish a device in transit or miswired from one
that is definitely open or definitely closed.

### PointType

```go
type PointType uint8

const (
    TypeUnknown PointType = iota
    TypeBinary
    TypeDoubleBitBinary
    TypeCounter
    TypeFrozenCounter
    TypeAnalog
    TypeBinaryOutputStatus
    TypeAnalogOutputStatus
    TypeOctetString
    TypeBinaryCommandEvent // event-only: a control operated on a binary output (group 13)
    TypeAnalogCommandEvent // event-only: a control operated on an analog output (group 43)
    TypeFrozenAnalog
    TypeVirtualTerminal
    TypeSecurityStatistic
    TypeDataset
)

func (p PointType) String() string
```

The two command event types have no static value: they record that a control
was operated, and exist only as events.

## Flags

```go
type Flags uint8
```

The quality octet accompanying most measurements. The low five bits mean the
same thing for every measurement type; the upper three are type-specific.

```go
// Common to every measurement type.
const (
    Online       Flags = 0x01 // the point is being read from the field
    Restart      Flags = 0x02 // not updated since the device restarted
    CommLost     Flags = 0x04 // communication with the point's source has failed
    RemoteForced Flags = 0x08 // forced by a downstream device
    LocalForced  Flags = 0x10 // forced by the outstation itself
)

// Type-specific. Each is valid only for the types named.
const (
    ChatterFilter Flags = 0x20 // binary, double-bit: toggling faster than the filter allows
    Rollover      Flags = 0x20 // counters (deprecated by the standard, still emitted)
    Discontinuity Flags = 0x40 // counters: not comparable against the previous reading
    OverRange     Flags = 0x20 // analogs: the value exceeds the point's range
    ReferenceErr  Flags = 0x40 // analogs: the digitising reference is inaccurate
    StateBit      Flags = 0x80 // binaries: carries the value itself, as in g1v2
)
```

Note that `0x20` and `0x40` are reused with different meanings per type. This is
why `Flags` stores the raw octet and leaves naming to the accessors.

```go
func (f Flags) Has(mask Flags) bool     // every bit in mask is set
func (f Flags) HasAny(mask Flags) bool  // any bit in mask is set
func (f Flags) Set(mask Flags) Flags
func (f Flags) Clear(mask Flags) Flags
func (f Flags) IsGood() bool
func (f Flags) String() string
func (f Flags) StringFor(t PointType) string
```

`IsGood` is online, not restarting, not comm-lost, and not forced from either
end. A cleared `Online` bit is the single most important quality signal in DNP3:
the value present alongside it is not trustworthy.

`String` renders the upper bits by position, since their meaning depends on the
point type. Use `StringFor` when the type is known:

```go
f := dnp3.Online | dnp3.OverRange
f.String()                        // "ONLINE|BIT5"
f.StringFor(dnp3.TypeAnalog)      // "ONLINE|OVER_RANGE"
```

An unset `Flags` renders as an em dash, not `0x00`.

## Timestamps

```go
type TimestampQuality uint8

const (
    TimestampInvalid        TimestampQuality = iota // carried no time at all
    TimestampUnsynchronized                         // the source clock was not synced
    TimestampSynchronized                           // the source clock was synced
)

type Timestamp struct {
    Time    time.Time
    Quality TimestampQuality
}

func Now(t time.Time) Timestamp            // synchronized
func Unsynchronized(t time.Time) Timestamp
func NoTime() Timestamp                    // the zero value

func (t Timestamp) IsValid() bool          // Quality != TimestampInvalid
func (t Timestamp) String() string
```

The time and its trustworthiness are kept together deliberately. A DNP3
measurement can carry a perfectly well-formed timestamp from an outstation whose
clock has never been set, and a consumer that ignores the quality will file that
event under 1970 or under whatever the drifted clock says.

```go
const MaxDNP3Time = int64(1)<<48 - 1     // year 10889

func TimeToDNP3(t time.Time) uint64      // ms since epoch, clamped to 48 bits
func DNP3ToTime(ms uint64) time.Time     // UTC; bits above the low 48 ignored
```

Times before the epoch clamp to zero.

```go
type TimeAndInterval struct {
    Time     Timestamp
    Interval uint32
    Units    uint8 // the DNP3 interval-units code
}
```

An indexed group 50 variation 4 value: a schedule, such as when a device should
next do something and how often. Writing one does not change the outstation's
clock.

## Classes

```go
type Class uint8

const (
    Class0 Class = 1 << iota // static data
    Class1                   // event class 1, conventionally the most urgent
    Class2
    Class3

    ClassNone Class = 0                        // assign a point to no class: events suppressed
    Class123        = Class1 | Class2 | Class3 // every event class
    ClassAll        = Class0 | Class123        // an integrity poll
)

func (c Class) Has(mask Class) bool
func (c Class) String() string   // "0+1+2+3", or "none"
```

Masks are how polls are expressed. An integrity poll is `ClassAll`; a routine
event poll is `Class123`.

## Controls

```go
type ControlCode uint8

// Operation types, in the low nibble.
const (
    ControlNUL      ControlCode = 0x00
    ControlPulseOn  ControlCode = 0x01
    ControlPulseOff ControlCode = 0x02
    ControlLatchOn  ControlCode = 0x03
    ControlLatchOff ControlCode = 0x04
)

// Trip/close modifiers, which pair with an operation type to drive the two
// coils of a breaker.
const (
    ControlClose ControlCode = 0x40 // trip-close code 1
    ControlTrip  ControlCode = 0x80 // trip-close code 2
)

func (c ControlCode) OpType() ControlCode
func (c ControlCode) IsTrip() bool
func (c ControlCode) IsClose() bool
func (c ControlCode) Clear() bool
func (c ControlCode) String() string   // e.g. "PULSE_ON|TRIP"
```

The trip-close code is bits 7–6 of the control code, which IEEE 1815-2012
numbers 1 for close and 2 for trip — so a pulsed close is **0x41** and a pulsed
trip **0x81**, the values opendnp3 and every conforming device use.

*Upgrading from an earlier release:* these two were transposed (close 0x80,
trip 0x40). Two ends both built on this library agreed with each other, but
against any other implementation `master.Trip` sent a close and `master.Close`
a trip, and an outstation read another vendor's trip as a close. Code that uses
the named constants, `IsTrip`/`IsClose` or `master.Trip`/`Close` needs no
change; code that wrote the octets by hand does.

```go
type ControlRelayOutputBlock struct {
    Code    ControlCode
    Count   uint8   // how many times to execute; zero is legal and means "do nothing"
    OnTime  uint32  // milliseconds, used by the pulse operations
    OffTime uint32
    Status  CommandStatus // meaningful only on a response echo
}

func (c ControlRelayOutputBlock) String() string
```

```go
type AnalogOutputInt16   struct { Value int16;   Status CommandStatus } // g41v2
type AnalogOutputInt32   struct { Value int32;   Status CommandStatus } // g41v1
type AnalogOutputFloat32 struct { Value float32; Status CommandStatus } // g41v3
type AnalogOutputFloat64 struct { Value float64; Status CommandStatus } // g41v4

type AnalogOutput interface {
    AnalogOutputInt16 | AnalogOutputInt32 | AnalogOutputFloat32 | AnalogOutputFloat64
}
```

Do not build these by hand to send. Use the [`master` command
constructors](#commands), which zero the status octet so the outstation's echo
is what fills it in.

## CommandStatus

```go
type CommandStatus uint8

const (
    CommandSuccess           CommandStatus = 0
    CommandTimeout           CommandStatus = 1
    CommandNoSelect          CommandStatus = 2
    CommandFormatError       CommandStatus = 3
    CommandNotSupported      CommandStatus = 4
    CommandAlreadyActive     CommandStatus = 5
    CommandHardwareError     CommandStatus = 6
    CommandLocal             CommandStatus = 7
    CommandTooManyOps        CommandStatus = 8
    CommandNotAuthorized     CommandStatus = 9
    CommandAutomationInhibit CommandStatus = 10
    CommandProcessingLimited CommandStatus = 11
    CommandOutOfRange        CommandStatus = 12
    CommandDownstreamLocal   CommandStatus = 13
    CommandAlreadyComplete   CommandStatus = 14
    CommandBlocked           CommandStatus = 15
    CommandCanceled          CommandStatus = 16
    CommandBlockedOtherMstr  CommandStatus = 17
    CommandDownstreamFail    CommandStatus = 18
    CommandNonParticipating  CommandStatus = 126
    CommandUndefined         CommandStatus = 127
)

func (s CommandStatus) OK() bool     // s == CommandSuccess
func (s CommandStatus) String() string
```

## Restart

```go
type RestartMode uint8

const (
    ColdRestart RestartMode = iota // reinitialise completely, as though power cycled
    WarmRestart                    // reinitialise only the communications process
)

func (m RestartMode) String() string
```

## Helpers

```go
func AnalogFitsIn16(v float64) bool // representable as int16 without loss
func AnalogFitsIn32(v float64) bool
```

An outstation needs these when a master requests a narrow variation.

## Device attributes

What a device says about itself, over group 0.

```go
type Attribute struct {
    Set       uint8         // 0 is the standard set; a device may keep its own in others
    Variation uint8         // *is* the attribute: 250 is the product name
    Type      AttributeType // AttrVisibleString, AttrUnsignedInt, AttrFloat, AttrTime, …

    Text   string           // exactly one carries the value, chosen by Type
    Number int64
    Real   float64
    Octets []byte
    Time   time.Time
}

func (a Attribute) Value() string  // the value as text, whatever its type
func (a Attribute) Name() string   // "product name and model", or "attribute 17"
func (a Attribute) List() []AttributeListItem // decodes a list; nil for any other type

func AttributeName(variation uint8) (string, bool)
```

The variation is the attribute's identity rather than an encoding, so there is
no codec table and an attribute a device invented for itself decodes as well as
one the standard named — its value carries its own type and length.

Names are display only: nothing routes on one. The numbering is IEEE
1815-2012's set 0 — the same table Wireshark's DNP3 dissector uses — so, for
example, 239 is the number of binary inputs and 240 and 241 are the transmit
and receive fragment sizes.

```go
type AttributeType uint8

const (
    AttrVisibleString AttributeType = 1
    AttrUnsignedInt   AttributeType = 2
    AttrSignedInt     AttributeType = 3
    AttrFloat         AttributeType = 4
    AttrOctetString   AttributeType = 5
    AttrBitString     AttributeType = 6
    AttrTime          AttributeType = 7
    // AttrAttributeList and AttrExtAttributeList: see Attribute lists below
)

func (t AttributeType) String() string
```

```go
const (
    AttrSetStandard uint8 = 0   // the standard's set
    AttrAll         uint8 = 254 // read this to ask for every attribute
    AttrList        uint8 = 255 // read this to ask which attributes a set holds
)
```

### Attribute lists

Reading variation 255 asks *which* attributes a set holds rather than what they
say. The answer is one attribute whose value is a list of variations, each with
a flag saying whether a master may write it:

```go
const (
    AttrAttributeList    AttributeType = 254 // the list, up to 255 octets
    AttrExtAttributeList AttributeType = 255 // the list past 255 octets
)

type AttributeListItem struct {
    Variation uint8
    Writable  bool
}
```

Each entry is two octets on the wire, the variation then a property octet whose
bit 0 marks it writable, so the plain form holds 127 entries. A longer list
uses the extended type, whose length octet counts from 256; the encoder picks
the form from the length, so a caller never chooses. `Value()` prints a list as
its variations, with `(w)` after any that are writable — `"239 240 241"`.

## File transfer

The vocabulary of group 70. The wire encodings live in `objects`, the sequencing
in `master` and `outstation`.

```go
type FileInfo struct {
    Name        string    // in a listing, the entry's own name rather than a path
    Type        FileType
    Size        uint32
    Created     time.Time // zero when the device keeps no creation time
    Permissions FilePermissions
}

func (f FileInfo) IsDir() bool
```

```go
type FileType uint16

const (
    FileTypeDirectory FileType = 0
    FileTypeSimple    FileType = 1
)

type FileMode uint16

const (
    FileModeNull   FileMode = 0 // opens nothing; what a delete carries
    FileModeRead   FileMode = 1
    FileModeWrite  FileMode = 2 // creates or truncates
    FileModeAppend FileMode = 3
)

type FileStatus uint8

const (
    FileSuccess          FileStatus = 0
    FilePermissionDenied FileStatus = 1
    FileInvalidMode      FileStatus = 2  // a mode the outstation does not allow for that file
    FileNotFound         FileStatus = 3
    FileLocked           FileStatus = 4  // another master has it open
    FileTooManyOpen      FileStatus = 5
    FileInvalidHandle    FileStatus = 6  // unknown handle, e.g. after the outstation timed the transfer out
    FileWriteBlockSize   FileStatus = 7
    FileCommLost         FileStatus = 8
    FileCannotAbort      FileStatus = 9
    FileNotOpen          FileStatus = 16
    FileHandleExpired    FileStatus = 17 // closed by the outstation after inactivity
    FileBufferOverrun    FileStatus = 18
    FileFatal            FileStatus = 19 // the file is not usable
    FileBlockSequence    FileStatus = 20 // a block arrived out of order
    FileUndefined        FileStatus = 255
)

func (s FileStatus) Err() error
func (s FileStatus) String() string

type FilePermissions uint16

const (
    PermWorldExecute FilePermissions = 0x0001
    PermWorldWrite   FilePermissions = 0x0002
    PermWorldRead    FilePermissions = 0x0004
    PermGroupExecute FilePermissions = 0x0008
    PermGroupWrite   FilePermissions = 0x0010
    PermGroupRead    FilePermissions = 0x0020
    PermOwnerExecute FilePermissions = 0x0040
    PermOwnerWrite   FilePermissions = 0x0080
    PermOwnerRead    FilePermissions = 0x0100
)

func (p FilePermissions) String() string
```

`FileType`, `FileMode` and `FileStatus` each have a `String` method.

`FileStatus` keeps the standard's numbering, gap and all, so a capture reads
against IEEE 1815 table 4-8. `Err()` returns nil for `FileSuccess` and an error
wrapping `ErrFileTransfer` otherwise:

```go
if err := status.Err(); err != nil {
    // errors.Is(err, dnp3.ErrFileTransfer), and the message names the status
}
```

`FilePermissions.String()` renders the nine bits the way `ls` does — `rw-r--r--`
— so a directory listing from a device reads like one from a filesystem.

## Errors

Layer packages define their own detailed errors and wrap them in these, so a
caller can classify a failure with `errors.Is` without importing internal
packages.

```go
var (
    ErrMalformed    = errors.New("dnp3: malformed data")
    ErrTimeout      = errors.New("dnp3: timeout")
    ErrClosed       = errors.New("dnp3: closed")
    ErrNotSupported = errors.New("dnp3: not supported by peer")
    ErrBadConfig    = errors.New("dnp3: invalid configuration")
    ErrTaskFailed   = errors.New("dnp3: task failed")
    ErrFileTransfer = errors.New("dnp3: file transfer failed")
    ErrNoConnection = errors.New("dnp3: no connection")
)
```

```go
if err := m.IntegrityPoll(ctx); err != nil {
    switch {
    case errors.Is(err, dnp3.ErrTimeout):     // the outstation did not answer
    case errors.Is(err, dnp3.ErrTaskFailed):  // dropped before it ran, e.g. the outstation restarted
    case errors.Is(err, context.Canceled):    // we gave up, not the device
    }
}
```

---

# Package channel

```go
import "github.com/dscsystems/go-dnp3/channel"
```

The physical layer beneath a session: the thing that produces a byte stream and
reproduces it after a failure.

```go
type Channel interface {
    Connect(ctx context.Context) (io.ReadWriteCloser, error)
    Close() error
    String() string
}
```

`Connect` blocks until a connection is available or the context is done. A
session calls it again after every disconnection, so implementations own their
own reconnect timing. Every transport DNP3 runs over reduces to this contract,
which is what lets the session layer be written once.

```go
var ErrClosed = errors.New("channel: closed")
```

Returned once the channel is shut down and will produce no more connections.

```go
var ErrNoPeer = errors.New("channel: no UDP peer known yet")
```

Returned by a write on a UDP channel that has no `RemoteAddr` and has not yet
heard from anyone. An outstation treats it as a lost datagram.

## Constructors

```go
func TCPClient(addr string, retry Retry) Channel
func TCPServer(addr string) Channel
func TCPServerWithOptions(addr string, opts ServerOptions) Channel

func TLSClient(addr string, tlsCfg TLSConfig, retry Retry) (Channel, error)
func TLSServer(addr string, tlsCfg TLSConfig) (Channel, error)

func UDPChannel(cfg UDPConfig) Channel
func SerialChannel(cfg SerialConfig, retry Retry) Channel

func Pipe() (a, b Channel)
```

**`TCPServer` and `TLSServer` accept one master at a time.** That is the common
field configuration; serving several concurrently needs a session per
connection, which belongs above this layer and is not implemented.

A server's `Connect` returns only a usable connection, `ErrClosed` once the
channel is closed, or the context's error. A failed accept is waited out and
retried, and a peer that fails the TLS handshake (bounded at 10 seconds) is
dropped while the server waits for the next. Sessions treat any other connect
error as fatal, so a server never hands them a passing one.

```go
type ServerOptions struct {
    Busy BusyPolicy // what to do with a connection that arrives while one is served
}

type BusyPolicy uint8

const (
    BusyBacklog BusyPolicy = iota // leave it in the listen backlog until the current one ends (default)
    BusyReject                    // accept it and close it at once
)
```

With `BusyBacklog` a second master sees its connection succeed and then hears
nothing. `BusyReject` tells it straight away that the outstation is serving
someone else.

`Pipe` returns two channels connected to each other in memory. This is what
every integration test runs over and what the explorer's demo mode uses: a full
master and outstation talking through the real link, transport and application
layers, with no socket and no hardware.

```go
func ServerAddr(c Channel) net.Addr      // bound address of a listening channel, or nil
func TCPServerAddr(c Channel) net.Addr   // same, for TCPServer specifically
func ListSerialPorts() ([]string, error) // ports the system reports
```

`ServerAddr` is how a test binds `:0` and finds out which port it got.

## Retry

```go
type Retry struct {
    Min    time.Duration
    Max    time.Duration
    Factor float64
    Jitter float64 // fraction of the delay to randomise, 0 to 1
}

var DefaultRetry = Retry{Min: 500 * time.Millisecond, Max: 60 * time.Second, Factor: 2, Jitter: 0.2}
var NoRetry      = Retry{Min: 0, Max: 0, Factor: 1}
```

`NoRetry` connects once and gives up, which is what tests and one-shot tools
want.

A `Min` of zero or less means no retry. A `Max` of zero or less caps the delay
at `DefaultRetry.Max`, and a `Factor` below 1 is taken as 1 — a constant delay —
so a zero-valued field never turns reconnection into a hot spin.

The jitter matters more than it looks. A substation that loses a switch brings
every master's connection down at the same instant; without jitter they all
retry in lockstep and keep colliding, turning one outage into a self-sustaining
thundering herd.

## TLSConfig

```go
type TLSConfig struct {
    CertFile   string // this end's certificate
    KeyFile    string // this end's private key
    CAFile     string // the authority that signs the peer's certificate
    ServerName string // name to verify against the peer's cert; for a client, defaults to the dialled host
    MinVersion uint16 // zero uses TLS 1.2, the floor IEC 62351 sets

    HandshakeTimeout time.Duration // server: how long a peer has to finish the handshake; zero uses 10s
    Busy             BusyPolicy    // server: see ServerOptions

    VerifyConnection func(tls.ConnectionState) error // extra check after standard verification
}
```

**Mutual authentication is not optional.** DNP3 carries controls that operate
plant, and a channel that authenticates only the server lets anyone who can
reach the port issue them. IEC 62351-3 requires both sides to present
certificates, and `TLSClient`/`TLSServer` refuse to build a configuration that
does not.

`VerifyConnection` adds your own check on top: pinning, a subject or
extension test, a revocation list. It runs on both ends after the chain has
verified. An error refuses the peer. The handshake then fails with a
`*secevent.VerifyError` wrapping your error, and a session with a policy
reports it as `tls.cert_rejected`.

## SerialConfig

```go
type SerialConfig struct {
    Device      string        // /dev/ttyUSB0, COM3, …
    Baud        int           // zero uses 9600, the DNP3 convention
    DataBits    int           // zero uses 8
    Parity      Parity        // defaults to none
    StopBits    StopBits      // defaults to one
    ReadTimeout time.Duration // zero uses one second
}

type Parity string
const (
    ParityNone  Parity = "none"
    ParityOdd   Parity = "odd"
    ParityEven  Parity = "even"
    ParityMark  Parity = "mark"
    ParitySpace Parity = "space"
)

type StopBits string
const (
    StopBits1       StopBits = "1"
    StopBits1Point5 StopBits = "1.5"
    StopBits2       StopBits = "2"
)
```

`ReadTimeout` bounds a blocking read so a session's context can be noticed. It
is not a protocol timeout: an idle line legitimately produces nothing for
minutes at a time, and a read returning empty is not an error.

## UDPConfig

```go
type UDPConfig struct {
    LocalAddr  string // empty binds an ephemeral port on all interfaces — what a master wants
    RemoteAddr string // empty replies to whoever wrote last — what an outstation wants
    PinPeer    bool   // drop datagrams from anyone but RemoteAddr, or whoever wrote first
}

Without `PinPeer`, a datagram socket takes requests from any host that can
reach the port. With `RemoteAddr` set, replies still go there, so such a host
operates the outstation without seeing an answer. With it empty, replies and
unsolicited responses go to whoever wrote last, so a master that comes back on
a new source port is answered. Each new sender is first put to the session's
security policy: use `AllowedPeers` with `RejectUnlisted` to say who may be
one, or `PinPeer` to keep the first. The channel has one peer at a time;
masters whose requests overlap need a channel each.
```

---

# Package multidrop

```go
import "github.com/dscsystems/go-dnp3/multidrop"
```

One channel shared by several sessions. A session owns its channel, which is
right for TCP — every outstation gets its own socket — and impossible on a
multi-drop serial line: one RS-485 pair carries every station on it, and a
serial port cannot be opened twice. The same applies to several RTUs reached
through one TCP connection to a serial gateway.

A `Bus` opens the shared channel once and hands each session a `channel.Channel`
of its own, so nothing above it changes: a session still connects, still
reconnects, still owns its stack.

## Bus

```go
func New(ch channel.Channel, cfg Config) *Bus
func (b *Bus) Add(s Station) (channel.Channel, error)
func (b *Bus) Stats() Stats
func (b *Bus) Close() error
```

The bus takes ownership of `ch`: `Close` closes it, and every session on it then
sees `channel.ErrClosed` from its next connect, which both roles treat as a
clean shutdown. Nothing is opened by `New` — the channel is connected when the
first station connects.

`Add` fails when a station cannot be told apart from one already on the bus —
two masters polling the same outstation, or two outstations at one address —
because both would match the same frames and there is no answer to which should
have them. Closing the channel `Add` returned takes that one station off the
bus and leaves the line up for the rest.

## Station

```go
type Station struct {
    LocalAddr  uint16
    RemoteAddr uint16
    Master     bool
}
```

The addresses must match the session's own configuration; they are what the bus
routes on. `Master` decides two things:

- **Routing.** Masters on one line normally share a link address, so a master is
  routed by source address — whose reply this is. An outstation is routed by
  destination and answers whichever master addressed it, so its `RemoteAddr`
  says where unsolicited responses go rather than filtering what it accepts.
- **Arbitration.** Only a master takes the line, because it is the one that
  starts an exchange. Outstations transmit when addressed and never wait.

## Config

```go
type Config struct {
    Turnaround time.Duration // 0 → DefaultTurnaround (2s); negative disables arbitration
    Queue      int           // 0 → DefaultQueue, 16 frames per station
    Log        *slog.Logger  // nil discards

    Security *secevent.Policy // line-level security events; see docs/security.md
}
```

A multi-drop line is half duplex: two masters transmitting at once means two
outstations answering at once and both replies lost. `Turnaround` is how long a
master keeps the line after transmitting, waiting for its reply. The hold ends
as soon as the reply arrives complete, so this governs only the stations that do
not answer — it bounds how long one dead outstation stalls everyone else.

What the bus does not do is schedule the sessions against each other. Each
master still polls on its own clock; the bus only stops their exchanges from
overlapping. Masters polling faster than the line can carry will spend their
time waiting for each other.

## Stats

```go
type Stats struct {
    Connections    uint64 // times the underlying channel connected
    FramesRouted   uint64
    FramesUnrouted uint64 // addressed to nobody on this bus
    FramesDropped  uint64 // a station queue was full: a session that stopped reading

    FramesDecoded   uint64
    BytesDiscarded  uint64
    HeaderCRCErrors uint64
    BodyCRCErrors   uint64
    BadLength       uint64
    Resyncs         uint64
}
```

The last group is the link parser's own, accumulated across connections. A
session's `Stats` cannot report them on a bus: the bus decodes the stream, so
the sessions never see the octets that failed to make a frame.

## Registry

```go
func NewRegistry() *Registry
func (r *Registry) Open(ch channel.Channel, cfg Config) *Bus
func (r *Registry) Release(b *Bus) error
func (r *Registry) Len() int
```

A `Bus` solves one channel opened twice by code that knows to share it.
`Registry` solves it for code that does not: two independent parts of a
program — a master built in one package, a simulator in another — each
constructing what they believe is their own channel for the same device.
`Open` reuses the bus for an equivalent channel instead of building a second
one; equivalence is `channel.Channel.String()`, so two channels built the same
way — same serial device at the same baud, same host and port — are
recognised as the same line without either caller knowing about the other.

The channel that loses — an equivalent one already existed — is closed before
`Open` returns, since nothing will ever call `Connect` on it. `cfg` takes
effect only on the first `Open` for a channel; a later `Open` for the same one
does not reconfigure a bus other callers depend on.

Every `Open` needs exactly one matching `Release`; the bus closes when the
last caller releases it, not the first. Once a bus came from a `Registry`,
release it through the `Registry`, not `Bus.Close` — that call does not know
about the other callers and would close the line out from under them.

---

# Package master

```go
import "github.com/dscsystems/go-dnp3/master"
```

The station that polls outstations, receives their events, and issues commands.

## Session

```go
func New(cfg Config, h Handler) *Session   // a nil Handler becomes NopHandler
func (s *Session) Run(ctx context.Context, ch channel.Channel) error
func (s *Session) Connected() bool
func (s *Session) Stats() Stats
func (s *Session) LastIIN() app.IIN        // see "Internal types in the public API"

func (s *Session) ReportCyberEvent(e secevent.Event)    // add an application event to the stream
func (s *Session) PeerInfo() (secevent.PeerInfo, bool)  // the far end of the current connection
func (s *Session) SecurityStats() secevent.Stats
```

`Run` connects and polls until the context is cancelled. It is the call that
starts the session goroutine; run it in its own goroutine and cancel the context
to stop it.

All protocol state lives in that goroutine. **Every request method below is safe
to call from any goroutine**: each hands a task to the session goroutine and
waits for it to finish, so no caller ever touches protocol state directly. They
all block until the outstation answers or `ctx` is done.

### Cancellation and concurrency

When `ctx` ends, the method returns `ctx.Err()` and the session gives the
request up:

- A request not yet sent is never sent, however long it has been queued.
- A sequence goes no further. No OPERATE follows a cancelled SELECT, no time
  write follows a cancelled time measurement, and no further file block is
  asked for or sent.
- Once the method has returned, the session no longer touches the results,
  writer or reader belonging to that call.
- **A request already transmitted cannot be recalled.** A control that reached
  the outstation may still operate. After cancelling one, read the status
  point to learn what happened; do not assume nothing moved.

| Methods | Effect of cancellation |
| --- | --- |
| Reads, scans, attribute, time, freeze, unsolicited, restart and management requests | The response to a request already sent is still received; data in it still reaches the `Handler`, which is not tied to any one call |
| `DirectOperate`, `SelectAndOperate`, `DirectOperateNoReply` | As above. Under SAv5 a challenge for a cancelled request is left unanswered, so the outstation does not carry it out |
| `ReadFile`, `WriteFile`, `AppendFile` and their helpers | The open handle is released (a read is closed, a write aborted). The method waits up to `ResponseTimeout` for that; past it, the release carries on in the session |
| `AddPeriodicScan` | `ctx` only bounds queueing the scan. Once queued it runs for the life of the session |

Cancellation waits for a callback already running: a `dst.Write` or `src.Read`
that blocks stalls the session, and delays the return, until it gives up. Use a
writer and reader that cannot block indefinitely.

Methods may be called concurrently. Requests run one at a time, in the order
the session takes them. `Handler` methods are called from the session
goroutine; calling a blocking request method from one deadlocks.

## Config

```go
type Config struct {
    LocalAddr  uint16 // this master's link address
    RemoteAddr uint16 // the outstation's

    ResponseTimeout time.Duration // default 5s
    TaskRetryPeriod time.Duration // reserved; currently unused

    IntegrityOnStartup    bool      // class 0+1+2+3 poll at startup and on every reported restart
    DisableUnsolOnStartup bool      // send disable-unsolicited first, the standard's startup sequence
    UnsolClassMask        dnp3.Class // classes to enable after the integrity poll; zero enables none

    MaxTxFragment int // default 2048
    MaxRxFragment int // default 2048

    FileBlockSize        uint16                      // see File transfer; zero derives one from MaxRxFragment
    FileCredentials      *FileCredentials            // non-nil sends AUTHENTICATE_FILE before opens and deletes
    SecureAuthentication *SecureAuthenticationConfig // non-nil enables SAv5 challenge/reply

    UseLinkConfirms bool          // link-layer confirmation; normally off over TCP
    LinkRetries     int           // retransmissions of a confirmed frame
    LinkTimeout     time.Duration // default 1s; matters only with UseLinkConfirms

    KeepAlive    time.Duration // probe an idle link this often; zero disables
    WriteTimeout time.Duration // bound each write (TCP, TLS); zero never times out

    Security *secevent.Policy // nil reports nothing; see docs/security.md

    Log *slog.Logger // nil discards
}
```

`KeepAlive` exists because an idle TCP connection is indistinguishable from a
peer that has gone away: both are silent. Without a probe a master notices only
when its next poll times out, which on a slow schedule can be minutes.

```go
type FileCredentials struct{ User, Password string }

type SecureAuthenticationConfig struct {
    User        uint16
    UpdateKey   []byte // must match the outstation's locally provisioned key for User
    KeyTimeout  time.Duration
    MaxMessages uint32
}
```

DNP3 file authentication sends the password on the wire, so protect the channel
when the credentials need to stay confidential. Secure authentication is the
symmetric SAv5 exchange only: remote update-key management and aggressive mode
are not supported, and it is not a certified SAv5 profile.

## Reads

```go
func (s *Session) IntegrityPoll(ctx context.Context) error
func (s *Session) ScanClasses(ctx context.Context, mask dnp3.Class) error
func (s *Session) ScanRange(ctx context.Context, group, variation uint8, start, stop uint16) error
func (s *Session) AddPeriodicScan(ctx context.Context, period time.Duration, mask dnp3.Class) error
```

`IntegrityPoll` reads every class, re-baselining the master's picture.
`ScanClasses` reads the given classes once; an empty mask is `ErrBadConfig`.

`ScanRange` reads a contiguous index range of one group and variation. **Pass
variation zero to let the outstation choose its default**, which is what a
master normally wants: the outstation knows which encoding carries its points
without loss. `start > stop` is `ErrBadConfig`.

`AddPeriodicScan` returns as soon as the scan is queued, not when it first runs;
the poll then runs for the life of the session. Failures do not stop it — a poll
that fails because the link dropped must keep trying once the link returns.

## Commands

```go
func (s *Session) DirectOperate(ctx context.Context, cmds ...Command) (CommandResult, error)
func (s *Session) SelectAndOperate(ctx context.Context, cmds ...Command) (CommandResult, error)
func (s *Session) DirectOperateNoReply(ctx context.Context, cmds ...Command) error
```

`DirectOperate` executes immediately and is the right choice for an automated
action. `SelectAndOperate` runs the two-pass sequence, and an operator-initiated
control on plant that matters should use it: the select is the outstation's
opportunity to say "not that point, not right now" before anything in the
substation moves, and a failed select is never followed by an operate.

The two requests of a select-and-operate are chained internally so nothing can
be scheduled between them. The standard requires the OPERATE to carry the
sequence number one above the SELECT, so a periodic poll landing in the middle
would make the outstation reject the operate with `NO_SELECT`.

`DirectOperateNoReply` returns as soon as the request is on the wire. Nothing
comes back, so nothing can be checked. Use it only where the outcome genuinely
does not need confirming.

All three return `ErrBadConfig` when given no commands. `DirectOperate` and
`SelectAndOperate` return a non-nil error when any individual command failed,
*and* the result, so a caller can inspect the per-point statuses either way.

### Building commands

```go
type Command struct {
    Index uint16
    // unexported: group/variation, encoded object, description
}

func (c Command) String() string

func CROB(index uint16, c dnp3.ControlRelayOutputBlock) Command
func Trip(index uint16, pulseMillis uint32) Command   // pulse the trip coil
func Close(index uint16, pulseMillis uint32) Command  // pulse the close coil
func LatchOn(index uint16) Command
func LatchOff(index uint16) Command

func AnalogOutputInt16(index uint16, v int16) Command     // g41v2
func AnalogOutputInt32(index uint16, v int32) Command     // g41v1
func AnalogOutputFloat32(index uint16, v float32) Command // g41v3
func AnalogOutputFloat64(index uint16, v float64) Command // g41v4
```

Build commands only through these constructors. The encoding differs per
variation, and the status octet must be zero on the way out so that the
outstation's echo is what fills it in.

Commands sharing a group and variation are packed into one object header with
per-object index prefixes, so a multi-point control is one request.

Commands are addressed with **16-bit** indexes, while measurements arrive with
the 32-bit [`dnp3.Indexed`](#measurements) index. A point read above 65535 can
be monitored but not commanded; check before building a command from a received
index rather than converting it, since `uint16(70000)` is point 4464.

### CommandResult

```go
type CommandResult struct {
    Statuses []dnp3.CommandStatus // one per command, in the order sent
    Commands []Command            // echo of what was sent
}

func (r CommandResult) OK() bool     // every command succeeded; false when Statuses is empty
func (r CommandResult) Err() error   // describes the failures, or nil
func (r CommandResult) String() string
```

A multi-command request can partially succeed. `OK` is false unless every status
is `CommandSuccess`, because treating a partial success as success would tell an
operator a breaker operated when it did not.

The outstation's echo is checked against the request, object by object. Each
sent command needs an echo with the same group, variation and index, and a
successful one must carry the same values. A command that is missing or does not
match is reported as `CommandUndefined`, extra echoed objects fail the request,
and `SelectAndOperate` sends no OPERATE unless the whole SELECT was confirmed.
When nothing at all was echoed, `Statuses` is empty.

## Device attributes

```go
func (s *Session) ReadAttributes(ctx context.Context) ([]dnp3.Attribute, error)
func (s *Session) ReadAttributeSet(ctx context.Context, set uint8) ([]dnp3.Attribute, error)
func (s *Session) ReadAttribute(ctx context.Context, set, variation uint8) (dnp3.Attribute, error)
func (s *Session) WriteAttribute(ctx context.Context, a dnp3.Attribute) error
```

`WriteAttribute` writes one existing attribute. The outstation must list it as
writable, and the value must keep the type the attribute already has.

One request: the master asks for variation 254 and the outstation answers with
one object header per attribute, the variation naming it and the range naming
the set. A device that does not implement attributes comes back as
`dnp3.ErrNotSupported`, which is worth distinguishing from one that implements
them and has none.

```go
attrs, err := m.ReadAttributes(ctx)
for _, a := range attrs {
    fmt.Println(a.Name(), a.Value())
}
```

To ask which attributes a set holds without reading their values, read the
list — see [Attribute lists](#attribute-lists):

```go
list, err := m.ReadAttribute(ctx, dnp3.AttrSetStandard, dnp3.AttrList)
for _, it := range list.List() {
    name, _ := dnp3.AttributeName(it.Variation)
    fmt.Println(it.Variation, name, it.Writable)
}
```

## File transfer

```go
func (s *Session) ReadFile(ctx context.Context, name string, dst io.Writer) (int64, error)
func (s *Session) ReadFileBytes(ctx context.Context, name string) ([]byte, error)
func (s *Session) WriteFile(ctx context.Context, name string, src io.Reader, size uint32) error
func (s *Session) WriteFileBytes(ctx context.Context, name string, data []byte) error
func (s *Session) ReadDirectory(ctx context.Context, name string) ([]dnp3.FileInfo, error)
func (s *Session) FileInfo(ctx context.Context, name string) (dnp3.FileInfo, error)
func (s *Session) DeleteFile(ctx context.Context, name string) error
func (s *Session) AuthenticateFile(ctx context.Context, user, password string) (uint32, error)

const MaxFileSize = 16 << 20 // the cap on reading a file into memory
```

A transfer is a conversation — open, a block at a time, close — not a request,
and the steps are chained so nothing can be scheduled between them. **A transfer
holds the session for its whole duration**: polls queued behind a large file
wait for it, which on a serial link is minutes for a firmware image.

`ReadFile` streams to a writer and returns the octet count even when the
transfer fails, so a file that arrived short is distinguishable from one that
never started. `ReadFileBytes` and `ReadDirectory` accumulate in memory and stop
at `MaxFileSize`.

`WriteFile` takes the size up front because the open command carries it: an
outstation deciding whether it has room asks before the first block, not after
the last. Exactly `size` octets are read from `src`: anything after them is left
unread, and a `src` that ends early fails with `io.ErrUnexpectedEOF` and the
transfer is aborted.

A failure or a cancellation part way through releases the handle: a read is
closed, and a write is aborted so the partial file is not committed. An
outstation left holding a handle refuses the next transfer until its own
timeout expires. The release is an attempt, not a guarantee: it cannot be sent
over a lost connection, and a lost open response leaves the master with no
handle to release. See [Cancellation and concurrency](#cancellation-and-concurrency).

Every response is matched to its request: the request identifier on open, close,
delete and file-info answers, the handle on data blocks and close, and the
handle and block number on write acknowledgements. A mismatch or an unreadable
status object fails the call with `dnp3.ErrMalformed`, as does a close or
delete answered without a status. A written block acknowledged with an empty
response is accepted, and the close reports whether the file landed.

Errors come back in two kinds. A transport failure — a timeout, a dropped link —
wraps the usual sentinels. An outstation that refused the operation wraps
`dnp3.ErrFileTransfer` and names the status it reported:

```go
if _, err := m.ReadFileBytes(ctx, "/config.xml"); err != nil {
    switch {
    case errors.Is(err, dnp3.ErrFileTransfer): // the outstation said no; the text says why
    case errors.Is(err, dnp3.ErrNotSupported): // the device has no file transfer at all
    case errors.Is(err, dnp3.ErrTimeout):      // it did not answer
    }
}
```

`Config.FileBlockSize` caps the block size the master asks for; zero derives one
from `MaxRxFragment`. The outstation may answer with something smaller, and its
answer wins.

`AuthenticateFile` exchanges credentials for the key a later open or delete
carries. With `Config.FileCredentials` set the session does this itself before
every open and delete, so a caller rarely needs it directly.

## Time and configuration

```go
func (s *Session) SyncTime(ctx context.Context) error
func (s *Session) SyncTimeWithDelay(ctx context.Context) error
func (s *Session) SyncTimeRecorded(ctx context.Context) error
func (s *Session) FreezeCounters(ctx context.Context, clear bool) error
func (s *Session) FreezeCountersNoReply(ctx context.Context, clear bool) error
func (s *Session) FreezeAtTime(ctx context.Context, at time.Time, interval time.Duration) error
func (s *Session) Freeze(ctx context.Context, req FreezeRequest) error
func (s *Session) AssignClass(ctx context.Context, class dnp3.Class, points ...PointSet) error
func (s *Session) WriteTime(ctx context.Context, t time.Time) error
func (s *Session) WriteDeadband(ctx context.Context, deadbands map[uint16]float32) error
func (s *Session) EnableUnsolicited(ctx context.Context, mask dnp3.Class) error
func (s *Session) DisableUnsolicited(ctx context.Context, mask dnp3.Class) error
func (s *Session) Restart(ctx context.Context, mode dnp3.RestartMode) error
```

`SyncTime` uses the LAN procedure, writing the time directly. It assumes the
transit delay is negligible against the outstation's timestamp resolution — true
over Ethernet, not over a slow serial link.

`SyncTimeWithDelay` is the serial procedure: measure the turnaround with
DELAY_MEASURE, then write a time already corrected by the one-way transit (the
round trip less the outstation's reported processing delay, halved). Without the
correction the outstation's clock lands late by that amount, which over a 1200
baud link is easily tens of milliseconds and puts every event it stamps into the
past.

`SyncTimeRecorded` is the LAN recorded-time procedure: RECORD_CURRENT_TIME, then
a group 50 variation 3 write of the time the master's clock read when it sent
the first request. The outstation adds how long it has held the request, so the
transit delay is measured rather than assumed.

`FreezeCounters` freezes every counter now (FREEZE_CLEAR when `clear` is true,
which also zeroes the running counters). `FreezeAtTime` freezes them at a time
and again every `interval` when that is non-zero. A refusal comes back as
`dnp3.ErrRejected`, or `dnp3.ErrNotSupported` for `NO_FUNC_CODE_SUPPORT`; a time
already past with no interval is refused. The wire carries the interval in whole
milliseconds, so a positive interval under one millisecond, a negative one or
one over 2^32-1 ms is `ErrBadConfig`, from `FreezeAtTime` and `Freeze` alike.

`Freeze` is the general form. `FreezeRequest` chooses the points — counters
(group 20), analog inputs (group 30), all of them or an index range — and
whether to clear, when to freeze, how often, and whether to ask for a response:

```go
// Every analog input and the first four counters, at midnight, unanswered.
err := m.Freeze(ctx, master.FreezeRequest{
    Points:  []master.PointSet{master.AllPoints(30), master.PointRange(20, 0, 3)},
    At:      midnight,
    NoReply: true,
})
```

`AssignClass` moves points to an event class, or to none with `dnp3.ClassNone`.
An outstation that refuses part of the request may have applied the rest.

`WriteDeadband` takes at most 255 entries — the limit of the one-octet count —
and rejects an empty map. A deadband is how a master tells an outstation how much
a point must move before it is worth an event.

`Restart` returns when the request was *accepted*, not when the device is back:
the outstation answers with how long it expects to be unavailable and then
restarts.

### Device management

```go
func (s *Session) InitializeData(ctx context.Context, points ...PointSet) error
func (s *Session) InitializeApplication(ctx context.Context, names ...string) error
func (s *Session) StartApplication(ctx context.Context, names ...string) error
func (s *Session) StopApplication(ctx context.Context, names ...string) error
func (s *Session) SaveConfiguration(ctx context.Context) error
func (s *Session) ActivateConfiguration(ctx context.Context, files ...string) (objects.ActivationResult, error)
```

What these do is the device's to define, and many devices support none of them:
that comes back as `dnp3.ErrNotSupported`. The application requests need at
least one name. `ActivateConfiguration` takes files the outstation already holds
and returns a status for each; a nil error means the request was accepted, not
that every file was.

## Handler

```go
type Handler interface {
    BeginFragment(info ResponseInfo)
    EndFragment(info ResponseInfo)

    HandleBinary(info HeaderInfo, values []dnp3.Indexed[dnp3.Binary])
    HandleDoubleBit(info HeaderInfo, values []dnp3.Indexed[dnp3.DoubleBitBinary])
    HandleCounter(info HeaderInfo, values []dnp3.Indexed[dnp3.Counter])
    HandleFrozenCounter(info HeaderInfo, values []dnp3.Indexed[dnp3.FrozenCounter])
    HandleAnalog(info HeaderInfo, values []dnp3.Indexed[dnp3.Analog])
    HandleBinaryOutputStatus(info HeaderInfo, values []dnp3.Indexed[dnp3.BinaryOutputStatus])
    HandleAnalogOutputStatus(info HeaderInfo, values []dnp3.Indexed[dnp3.AnalogOutputStatus])
    HandleOctetString(info HeaderInfo, values []dnp3.Indexed[dnp3.OctetString])
}

type NopHandler struct{} // implements Handler, discards everything
```

`BeginFragment` and `EndFragment` bracket every fragment, so a consumer that
needs a consistent set — a database transaction, a UI repaint — has somewhere to
open and close it.

**Handler methods are called from the session goroutine.** A slow handler delays
the session's polling, so anything expensive belongs behind a queue;
[`ChannelHandler`](#channelhandler) is that queue. Embed `NopHandler` and
implement only the methods you care about.

A handler that also implements `CommandEventHandler` — `HandleCommandEvent(info
HeaderInfo, values []dnp3.Indexed[dnp3.CommandEvent])` — receives the group 13
and 43 command events an outstation reports when a control was operated. It is
a separate interface so existing handlers keep compiling. On the outstation
side, give an output point a `CommandEventClass` (`Database.Configure`) to
record them; the default is none.

Two more optional interfaces work the same way:

```go
type FrozenAnalogHandler interface {
    HandleFrozenAnalog(info HeaderInfo, values []dnp3.Indexed[dnp3.Analog])
}

type DatasetHandler interface {
    HandleDataset(info HeaderInfo, data []byte)
}
```

A handler without `FrozenAnalogHandler` receives frozen analogs (groups 31 and
33) through `HandleAnalog`, mixed with the running values; implement it to tell
them apart. `HandleDataset` receives each complete dataset object, including its
encoded identifier, and interpreting the values against their prototype is the
application's job.

`HandleOctetString` receives groups 110 and 111: the point names, firmware
versions and serial numbers a device reports as text rather than as
measurements.

Each value's `Index` is the full 32-bit index the outstation reported — see
[`Indexed`](#measurements) for why, and for what that means when a handler
passes an index on to a 16-bit API.

```go
type ResponseInfo struct {
    IIN         app.IIN   // internal indications the outstation reported
    Unsolicited bool      // arrived unprompted rather than in answer to a poll
    Sequence    uint8     // application sequence number
    Received    time.Time // when the fragment was decoded
}

type HeaderInfo struct {
    GV    objects.GroupVar // the group and variation it arrived under
    Kind  objects.Kind     // static or event
    Class dnp3.Class       // the event class, when it came from a class poll
}

func (h HeaderInfo) IsEvent() bool
```

Consumers need `HeaderInfo` more often than it looks: the same analog point read
as a static value and received as an event mean different things to a historian,
and only the group tells them apart.

## ChannelHandler

```go
type ChannelHandler struct{ NopHandler }

func NewChannelHandler(buffer int) *ChannelHandler // buffer <= 0 uses 256
func (h *ChannelHandler) Updates() <-chan Update
func (h *ChannelHandler) Dropped() uint64

type Update struct {
    Info     HeaderInfo
    Fragment ResponseInfo

    Type  dnp3.PointType // selects which measurement field below is meaningful
    Index uint32         // as received; see dnp3.Indexed

    Binary        dnp3.Binary
    DoubleBit     dnp3.DoubleBitBinary
    Counter       dnp3.Counter
    FrozenCounter dnp3.FrozenCounter
    Analog        dnp3.Analog
    FrozenAnalog  dnp3.Analog
    BinaryOutput  dnp3.BinaryOutputStatus
    AnalogOutput  dnp3.AnalogOutputStatus
    OctetString   dnp3.OctetString
    CommandEvent  dnp3.CommandEvent // for the two command event types
}
```

`ChannelHandler` implements `CommandEventHandler` and `FrozenAnalogHandler`, so
both arrive as updates.

This is what a terminal UI or a recorder consumes: the session goroutine stays
responsive because it only ever does a non-blocking send, and the consumer reads
at its own pace.

**Updates are dropped rather than blocking the session when the consumer falls
behind**, and the drop is counted — a stalled UI must not stall the protocol.
Check `Dropped()` if you care whether you have a complete picture.

## Stats

```go
type Stats struct {
    TasksRun        uint64
    TasksSucceeded  uint64
    TasksFailed     uint64
    ResponseTimeout    uint64
    FragmentsRx        uint64
    FragmentsDiscarded uint64 // repeats and fragments that did not continue the series
    Unsolicited        uint64
    Connections        uint64
    RestartsSeen       uint64
}
```

---

# Package outstation

```go
import "github.com/dscsystems/go-dnp3/outstation"
```

The device that holds measurements, answers a master's polls, and executes its
commands.

## Session

```go
func New(cfg Config, appl Application, cmds CommandHandler) *Session
func (s *Session) Run(ctx context.Context, ch channel.Channel) error
func (s *Session) Update(fn func(*Database))
func (s *Session) Database() *Database
func (s *Session) Events() *EventBuffer
func (s *Session) Restart()
func (s *Session) SetIndication(ind Indication, on bool)
func (s *Session) Stats() Stats

func (s *Session) ReportCyberEvent(e secevent.Event)    // add an application event to the stream
func (s *Session) PeerInfo() (secevent.PeerInfo, bool)  // the far end of the current connection
func (s *Session) SecurityStats() secevent.Stats
```

`SetIndication` asserts or clears `IndicationLocalControl`,
`IndicationDeviceTrouble` and `IndicationConfigCorrupt` in every response, from
any goroutine. They describe the device, not the protocol, so the library cannot
know them; `Config.Indications` sets them from the start.

A nil `Application` uses `NopApplication`'s defaults with a clock a master can
set: a clock write is kept as an offset from the host clock and `Now` includes
it. `NopApplication` itself, for embedding, accepts a clock write and discards
it, so an embedder that accepts writes must override `Now` and
`WriteAbsoluteTime` together — accepting one tells the master the outstation is
synchronized. **A nil `CommandHandler` uses
`RejectingCommandHandler`, which refuses every control** — an outstation whose
controls are not wired up must say so rather than silently report success.

`Update` applies `fn` as one batch and is safe to call from anywhere. Batching
related changes in one call is what makes a breaker opening and its alarm
asserting produce one consistent set of events rather than a torn read. Batches
apply in the order they were submitted, however many are waiting, and never
while a request is being answered.

While a connection is being served, `fn` runs on the session goroutine between
requests and `Update` returns without waiting; a request that arrives after it
returns is answered with the batch applied. With no connection — before `Run`,
while reconnecting, after it returns — `Update` applies `fn` itself before
returning, so changes made before `Run` are in place when it starts. `fn` must
not call `Update`.

```go
out.Update(func(db *outstation.Database) {
    db.UpdateBinary(0, dnp3.Binary{Value: true, Flags: dnp3.Online, Time: dnp3.Now(time.Now())})
    db.UpdateAnalog(3, dnp3.Analog{Value: 11.2, Flags: dnp3.Online, Time: dnp3.Now(time.Now())})
})
```

`Database()` returns the database directly. Every method takes the database's
own lock, so calling them from any goroutine is safe; prefer `Update` for
modifications once the session is running, because it applies a batch of
changes as one step on the session goroutine — a breaker and its alarm change
together rather than in a torn read.

`Restart()` makes the outstation report a restart to its master. It is what a
device calls when it has genuinely restarted and what a simulator calls to
produce the condition on demand. The restart indication is the only signal that
tells a master its whole picture is stale: the event history is gone, so no
incremental poll can recover it and only a full re-baseline will do.

## Config

```go
type Config struct {
    LocalAddr  uint16 // this outstation's link address
    RemoteAddr uint16 // the master's

    Database DatabaseConfig
    Events   EventBufferConfig

    MaxTxFragment int // default 2048
    MaxRxFragment int // default 2048

    ConfirmTimeout time.Duration // default 5s; wait for an application confirm before requeueing events
    SelectTimeout  time.Duration // default 5s; how long a select reservation stays valid

    MaxControlsPerRequest int // zero means no cap; past it, controls are answered TOO_MANY_OPS

    Unsolicited UnsolicitedConfig
    Clock       ClockConfig // when to ask for the time again; the zero value never does

    Files FileConfig // see File transfer

    Attributes         []dnp3.Attribute       // see Device attributes
    DisableAttributes  bool                   // answer group 0 like a device without attributes
    WritableAttributes []AttributeID          // attributes that accept same-type writes
    AttributeWrite     func(dnp3.Attribute) bool // may persist or reject a write

    SelfAddress bool // answer the self address 0xFFFC, for discovery

    Management     ManagementHandler                         // nil reports the operations unsupported
    ActivateConfig func([]string) objects.ActivationResult   // applies named configuration files

    SecureAuthentication *SecureAuthenticationConfig // non-nil enables SAv5 challenge/reply

    TerminalWrite func(index uint16, data []byte) bool // master output to a virtual terminal; nil refuses
    Datasets      []DatasetObject                      // prototypes, descriptors and present values
    DatasetWrite  func(group, variation uint8, object []byte) bool

    UseLinkConfirms bool
    LinkRetries     int
    LinkTimeout     time.Duration // default 1s

    Indications Indication // device indications asserted from the start; see SetIndication

    IdleTimeout          time.Duration // probe, then close, a connection silent this long; zero never
    FrameAssemblyTimeout time.Duration // close a connection that leaves a link frame half sent
    WriteTimeout         time.Duration // bound each write (TCP, TLS); zero never times out

    Security *secevent.Policy // nil reports nothing; see docs/security.md

    Log *slog.Logger // nil discards
}

The three timeouts default to off. An outstation reachable over TCP should set
`IdleTimeout` and `WriteTimeout`: a server channel serves one connection at a
time, so a peer that connects and then says nothing, or stops reading, holds
the only slot for good.
```

### Extended services

```go
type AttributeID struct{ Set, Variation uint8 }

type ManagementOperation uint8

const (
    InitializeData        ManagementOperation = 15
    InitializeApplication ManagementOperation = 16
    StartApplication      ManagementOperation = 17
    StopApplication       ManagementOperation = 18
    SaveConfiguration     ManagementOperation = 19
    ActivateConfiguration ManagementOperation = 31
)

type ManagementHandler interface {
    Manage(op ManagementOperation, payload []byte) bool
}
```

`Manage` receives a copy of the request's whole object section. Returning false
refuses the operation with PARAMETER_ERROR. With `Config.Management` nil the
outstation reports the function codes unsupported. When
`Config.ActivateConfig` is set, ACTIVATE_CONFIG goes to it instead, with the
names the request carried, and the group 91 result it returns is the answer.

```go
type DatasetObject struct {
    Group, Variation uint8
    Index            uint16
    Data             []byte // the object encoding, without its size prefix
}

func (db *Database) UpdateDataset(v DatasetObject, class dnp3.Class) error
```

`Config.Datasets` loads prototypes (group 85), descriptors (group 86) and present
values (group 87) at startup. `UpdateDataset` replaces one later, and for a
present value queues a group 88 event when `class` is an event class. The data is
copied. Expanding prototypes and interpreting application-defined element types
are the application's responsibility. `DatasetWrite` validates a master's write
of a prototype-dependent object; nil refuses them.

```go
type SecureAuthenticationConfig struct {
    Users               map[uint16][]byte // user number → 16- or 32-octet AES update key
    ReplyTimeout        time.Duration
    KeyTimeout          time.Duration
    MaxMessages         uint32
    StatisticsClass     dnp3.Class
    StatisticsThreshold uint32
    Authorize           func(user uint16, function uint8) bool // nil grants configured users everything
}
```

The symmetric SAv5 challenge/reply path, separate from TLS. Update keys are
provisioned locally. Remote user and update-key management and aggressive mode
are not supported, and this is not a certified SAv5 profile. Security statistics
are reported as group 121/122 points.

```go
type UnsolicitedConfig struct {
    Enabled        bool          // the device-level switch: the outstation is capable of it at all
    HoldTime       time.Duration // wait this long after an event so a burst becomes one response
    MaxEvents      int           // transmit at this many queued events regardless of hold time; zero means no threshold
    ConfirmTimeout time.Duration // default 5s
    MaxRetries     int           // default 3
}
```

`Enabled` alone does not start unsolicited reporting: the master still has to
enable the individual classes with ENABLE_UNSOLICITED; with `Enabled` false,
ENABLE and DISABLE_UNSOLICITED are answered NO_FUNC_CODE_SUPPORT. An
unconfirmed response is re-sent, with the same objects and sequence number and
the IIN as they are then, up to `MaxRetries` times, one `ConfirmTimeout` apart. Then
its events go back in the queue for a poll to collect, and after one more
`ConfirmTimeout` the outstation starts again with a fresh response — so on a
dead link it sends `MaxRetries + 1` responses every `(MaxRetries + 2) ×
ConfirmTimeout` while events are pending.

```go
type ClockConfig struct {
    Synchronized bool          // the device keeps its own time; no NEED_TIME at the start
    SyncInterval time.Duration // NEED_TIME again this long after each clock write; zero never
    Holdover     time.Duration // then this much longer before timestamps are unsynchronized
}
```

A clock drifts from the moment it is set. With a `SyncInterval`, the outstation
asserts NEED_TIME that long after each write, and if the master has not set the
clock again within the `Holdover` after that, reports its time as
unsynchronized: relative-time events are then measured from g51v2.

Set `Synchronized` for a device whose clock comes from GPS or NTP. It then does
not ask for the time when it starts or restarts, and its timestamps are reported
as synchronized. A `SyncInterval` still applies, counted from the start.

## Database

```go
func NewDatabase(cfg DatabaseConfig, events *EventBuffer) *Database

type DatabaseConfig struct {
    Binary             int
    DoubleBitBinary    int
    Counter            int
    FrozenCounter      int
    Analog             int
    FrozenAnalog       int
    TimeAndInterval    int
    VirtualTerminal    int
    BinaryOutputStatus int
    AnalogOutputStatus int
    OctetString        int

    DefaultClass dnp3.Class // applied to every point at construction

    Indexes              map[dnp3.PointType][]uint16 // the points of a type whose indexes have gaps
    FrozenEventsOnChange bool                        // a freeze raises events only for values it changed
}
```

A count gives the points from zero up. For a device whose indexes have gaps,
list them instead; the type's count is then ignored:

```go
outstation.DatabaseConfig{
    Binary:  8, // 0 to 7
    Indexes: map[dnp3.PointType][]uint16{dnp3.TypeAnalog: {0, 1, 100, 2000}},
}
```

A read naming points that do not exist, whether a gap or past the end, reports
the ones that do and sets `PARAMETER_ERROR`; this covers static, deadband
(group 34) and virtual terminal (group 112) reads. A command for a missing
output is refused.

**Migrating:** because `Indexes` is a map, `DatabaseConfig` (and so `Config`)
cannot be compared with `==` or used as a map key. Compare the fields you care
about, or use `reflect.DeepEqual`.
Storage is kept up to the highest index of each type. `TimeAndInterval` cannot
be listed.

Each count is the number of points of that type, indexed `0..n-1`.

```go
func (db *Database) UpdateBinary(index uint16, v dnp3.Binary)
func (db *Database) UpdateDoubleBit(index uint16, v dnp3.DoubleBitBinary)
func (db *Database) UpdateCounter(index uint16, v dnp3.Counter)
func (db *Database) UpdateFrozenCounter(index uint16, v dnp3.FrozenCounter)
func (db *Database) UpdateAnalog(index uint16, v dnp3.Analog)
func (db *Database) UpdateBinaryOutputStatus(index uint16, v dnp3.BinaryOutputStatus)
func (db *Database) UpdateAnalogOutputStatus(index uint16, v dnp3.AnalogOutputStatus)
func (db *Database) UpdateOctetString(index uint16, v dnp3.OctetString)
```

An update generates an event when the value or its quality changed and the point
is assigned to an event class. For analogs and counters the deadband applies —
**and the comparison is against the value last *reported*, not the value last
stored.** Comparing against the stored value lets a point drift indefinitely in
deadband-sized steps without ever reporting, which is the classic implementation
bug and one that hides a slow ramp toward a limit.

Octet strings are unusual: the variation number *is* the length, so changing the
string's length changes the variation the outstation reports it in. That is
legal, and masters must cope with it.

```go
func (db *Database) UpdateFrozenAnalog(index uint16, v dnp3.Analog)
func (db *Database) FreezeAnalogs()
func (db *Database) UpdateTimeAndInterval(index uint16, v dnp3.TimeAndInterval) bool
func (db *Database) UpdateVirtualTerminal(index uint16, v []byte)
func (db *Database) RaiseBinaryCommandEvent(index uint16, state bool, status dnp3.CommandStatus, at time.Time)
func (db *Database) RaiseAnalogCommandEvent(index uint16, value float64, commandVariation uint8, status dnp3.CommandStatus, at time.Time)
```

A frozen analog is a snapshot kept apart from the running input, with its own
deadband; `FreezeAnalogs` snapshots every analog that has a frozen counterpart.
Time-and-interval values generate no events, and `UpdateTimeAndInterval` reports
false for an index the database does not have. `UpdateVirtualTerminal` queues
terminal output as a group 113 event.

The session raises command events itself when a control is operated, so the two
`Raise` methods are for an application that operates outputs some other way.
Each records an event only if the point has a `CommandEventClass`.
`commandVariation` is the group 41 variation the command arrived in, which
decides the event's width when the point does not name one.

```go
func (db *Database) Binary(index uint16) (dnp3.Binary, PointConfig, bool)
func (db *Database) DoubleBit(index uint16) (dnp3.DoubleBitBinary, PointConfig, bool)
func (db *Database) Counter(index uint16) (dnp3.Counter, PointConfig, bool)
func (db *Database) FrozenCounter(index uint16) (dnp3.FrozenCounter, PointConfig, bool)
func (db *Database) Analog(index uint16) (dnp3.Analog, PointConfig, bool)
func (db *Database) BinaryOutputStatus(index uint16) (dnp3.BinaryOutputStatus, PointConfig, bool)
func (db *Database) AnalogOutputStatus(index uint16) (dnp3.AnalogOutputStatus, PointConfig, bool)
func (db *Database) OctetString(index uint16) (dnp3.OctetString, PointConfig, bool)
func (db *Database) FrozenAnalog(index uint16) (dnp3.Analog, PointConfig, bool)
func (db *Database) TimeAndInterval(index uint16) (dnp3.TimeAndInterval, bool)
```

The bool reports whether the index exists.

```go
func (db *Database) Configure(pt dnp3.PointType, index uint16, cfg PointConfig) bool
func (db *Database) AssignClass(pt dnp3.PointType, class dnp3.Class)
func (db *Database) FreezeCounters()
func (db *Database) Counts() DatabaseConfig
```

`Configure` is a no-op returning false for an index the database does not have,
so a configuration file listing a removed point does not panic the outstation at
startup. It also returns false, changing nothing, for an `EventVariation`
the outstation has no encoding for, since every event the point raised would
otherwise be impossible to report. `AssignClass` sets the class of every point of a type, which is what
the ASSIGN_CLASS function code does. `FreezeCounters` copies every counter into
its frozen counterpart.

### PointConfig

```go
type PointConfig struct {
    Class           dnp3.Class // ClassNone suppresses the point's events entirely
    StaticVariation uint8      // used when reported in a class 0 or range read
    EventVariation  uint8      // used when the point's events are reported
    Deadband        float64    // ignored for binaries, which event on any change

    CommandEventClass     dnp3.Class // output points only: class of the group 13/43 events; ClassNone records none
    CommandEventVariation uint8      // zero mirrors the command: the timed variation of the command's width
}
```

**`Configure` replaces the whole `PointConfig`.** A zero `StaticVariation` or
`EventVariation` falls back to the point's existing value, but a zero `Class` is
`ClassNone` and a zero `Deadband` is zero — so setting one field by passing a
fresh struct silently switches the point's events off. Read the current config
back first:

```go
_, cfg, ok := db.Analog(0)
if ok {
    cfg.StaticVariation = 5   // g30v5, single precision with flags
    cfg.Deadband = 0.5
    db.Configure(dnp3.TypeAnalog, 0, cfg)
}
```

Defaults, chosen as the widest lossless encoding for each type:

| Type | Static | Event |
| --- | --- | --- |
| Binary | g1v2 (with flags) | g2v2 (absolute time) |
| DoubleBitBinary | g3v2 | g4v2 |
| Counter | g20v1 (32-bit, flags) | g22v5 (with time) |
| FrozenCounter | g21v1 | g23v5 |
| Analog | g30v1 (32-bit, flags) | g32v3 (32-bit, time) |
| BinaryOutputStatus | g10v2 | g11v2 |
| AnalogOutputStatus | g40v1 | g42v3 |

The analog defaults are 32-bit **integer** variations. A point that needs
fractions must be configured for a float variation — see
[Variations and precision](user-guide.md#variations-and-precision).

## Device attributes

```go
// Config
Attributes []dnp3.Attribute
```

What the device says about itself. The point counts and the fragment sizes are
**derived** from the same configuration and need not be listed — deriving them
is what stops them drifting from the database they describe — and an entry here
overrides a derived one.

```go
cfg.Attributes = []dnp3.Attribute{
    objects.StringAttribute(252, "DSC Systems"),
    objects.StringAttribute(250, "RTU-9000"),
    objects.StringAttribute(248, "SN-00042"),
}
```

The variations this package answers with are named in `outstation/attribute.go`
— `AttrBinaryInputCount`, `AttrMaxRxFragment` and the rest — because a number
used to answer a request is not a label. They follow IEEE 1815-2012's set 0:

| Constant | Variation |
| --- | --- |
| `AttrAnalogOutputCount` | 221 |
| `AttrBinaryOutputCount` | 224 |
| `AttrCounterCount` | 229 |
| `AttrAnalogInputCount` | 233 |
| `AttrDoubleBitInputCount` | 236 |
| `AttrBinaryInputCount` | 239 |
| `AttrMaxTxFragment` | 240 |
| `AttrMaxRxFragment` | 241 |

*Upgrading from an earlier release:* these numbers changed (they were 208–228)
when the table was aligned with the standard. A master that read point counts or
fragment sizes by number from an outstation built on this library needs the
new ones; one that reads them by name is unaffected.

An attribute the device does not have is refused with OBJECT_UNKNOWN rather
than answered with something else.

Variation 255, "which attributes do you have", is answered with a single
[attribute list](#attribute-lists) naming every variation the set holds —
the derived ones and anything in `Config.Attributes` — each marked writable if
it is listed in `Config.WritableAttributes`. A set with nothing in it has no
list either, and is refused with OBJECT_UNKNOWN.

A write to an attribute in `Config.WritableAttributes` is accepted when the
value has the same type as the configured one, and `Config.AttributeWrite`, if
set, may persist or reject it. Every other attribute is read-only.

`Config.DisableAttributes` turns group 0 off: every read and write of it is
refused with OBJECT_UNKNOWN, configured and derived attributes alike, which is
what a master sees from a device that does not implement attributes.

## File transfer

```go
type FileConfig struct {
    Handler      FileHandler       // nil answers the file function codes with NO_FUNC_CODE_SUPPORT
    Authenticate FileAuthenticator // non-nil requires AUTHENTICATE_FILE before an open or delete
    MaxBlockSize uint16            // 0 → DefaultFileBlockSize (1024)
    Timeout      time.Duration // 0 → DefaultFileTimeout (60s), closing an idle transfer
}

type FileHandler interface {
    Info(name string) (dnp3.FileInfo, dnp3.FileStatus)
    List(name string) ([]dnp3.FileInfo, dnp3.FileStatus)
    OpenRead(name string) (io.ReadCloser, dnp3.FileInfo, dnp3.FileStatus)
    OpenWrite(name string, mode dnp3.FileMode, size uint32) (io.WriteCloser, dnp3.FileStatus)
    Delete(name string) dnp3.FileStatus
}

// Optional, on the writer OpenWrite returns.
type FileAborter interface {
    Abort() error
}
```

A write that ends without completing — aborted by the master, closed short,
timed out or cut off with the connection — calls `Abort` instead of `Close`
when the writer has one, so that it can discard what arrived. Without it
`Close` is called either way.

```go
type FileAuthenticator func(user, password string) bool
```

`FileAuthenticator` checks the credentials a master sends. The session generates
and tracks the key it hands back, so the authenticator only says yes or no — and
must never log the password.

Set `Config.Files.Handler` to serve files; leave it nil and the outstation
answers the way a device without a filesystem does. Every method returns a
status rather than an error because the status is what goes on the wire: a
master distinguishes a missing file from a denied one, and flattening both into
"failed" leaves it unable to tell whether retrying could ever work.

The session calls the handler from its own goroutine, one call at a time, so an
implementation needs no locking. It also encodes directory listings itself — a
handler returns `[]dnp3.FileInfo` from `List` and never sees the wire format.

Two implementations ship:

```go
type RejectingFileHandler struct{}   // refuses everything, with PERMISSION_DENIED

func OpenDir(dir string) (*DirFileHandler, error)
func (h *DirFileHandler) Close() error
type DirFileHandler struct { ReadOnly bool }
```

`DirFileHandler` serves one directory and nothing above it. It is built on
`os.Root`, so a master asking for `../../etc/passwd` — or for a symlink pointing
there — is refused by the operating system rather than by string matching this
package would have to get right. It writes files in place: a file being
replaced is truncated when it is opened, so a write that does not complete
leaves it partly written.

An outstation serves **one transfer at a time**; a second open is answered with
`TOO_MANY_OPEN`. Blocks must arrive in order, because the handler's reader and
writer are streams that cannot rewind; out-of-order blocks get
`BLOCK_SEQUENCE`. A transfer that goes quiet for `Timeout` is closed, and one
still open when the connection drops is closed with it.

`Stats` counts `FilesOpened`, `FileBlocksSent`, `FileBlocksReceived`,
`FileErrors`, `FileTimeouts` and `FilesAborted`.

## Application

```go
type Application interface {
    Now() time.Time                     // the outstation's idea of now; tests inject a virtual clock here
    WriteAbsoluteTime(t time.Time) bool // a master set the clock; false rejects
    ColdRestart() time.Duration         // how long the device expects to be unavailable
    WarmRestart() time.Duration
    SupportsWriteTime() bool            // whether clock writes are accepted at all
}

type NopApplication struct{} // defaults for embedding; WriteAbsoluteTime accepts and discards
```

The returned restart duration is reported back to the master in a group 52 time
delay.

```go
type RestartSupport interface { // optional, on the Application
    SupportsColdRestart() bool
    SupportsWarmRestart() bool
}
```

An Application that implements `RestartSupport` can refuse either restart: the
request is answered NO_FUNC_CODE_SUPPORT and nothing restarts. It is asked on
every request, so support can change while the outstation runs. Without it,
both are supported.

```go
type LinkStatusObserver interface { // optional, on the Application
    LinkStatusRequested(source uint16)
}

type BroadcastObserver interface { // optional, on the Application
    BroadcastReceived(b Broadcast) // Source, Dest, Function
}
```

An Application that implements these is told of each link status request, which
masters use as a keep-alive, and of each well-formed broadcast request before it
is acted on, including one the outstation then refuses. Both are called on the
session goroutine and must not block.

## CommandHandler

```go
type CommandHandler interface {
    SelectCROB(index uint16, c dnp3.ControlRelayOutputBlock) dnp3.CommandStatus
    OperateCROB(index uint16, c dnp3.ControlRelayOutputBlock, op OperateType) dnp3.CommandStatus

    SelectAnalog(index uint16, v AnalogOutput) dnp3.CommandStatus
    OperateAnalog(index uint16, v AnalogOutput, op OperateType) dnp3.CommandStatus
}

type RejectingCommandHandler struct{} // refuses everything with NOT_SUPPORTED
```

```go
type OutputPoints interface { // optional, on the CommandHandler
    HasOutput(pt dnp3.PointType, index uint16) bool // TypeBinaryOutputStatus for g12, TypeAnalogOutputStatus for g41
}
```

A command for an output the device does not have is answered NOT_SUPPORTED
with PARAMETER_ERROR and never reaches the handler. A handler implementing
`OutputPoints` says which outputs exist. Without it, the database's output
status points stand for them (`BinaryOutputStatus` for g12,
`AnalogOutputStatus` for g41); a database with none of the type leaves every
command to the handler.

**Select must not operate anything.** It reports whether the outstation *would*
accept the command. Operate is called for OPERATE, DIRECT_OPERATE and
DIRECT_OPERATE_NR, and is the call that actually moves the plant.

Both are called from the session goroutine, so a slow handler stalls the
protocol. Anything slow belongs behind a queue — but note that returning success
before the operation completes is a claim the outstation cannot take back.

```go
type OperateType uint8

const (
    OperateDirect      OperateType = iota // DIRECT_OPERATE: no prior select, answer with the outcome
    OperateDirectNoAck                    // DIRECT_OPERATE_NR: no response at all
    OperateSelected                       // OPERATE following a successful SELECT
)

func (o OperateType) String() string

type AnalogOutput struct {
    Value     float64
    Variation uint8 // 1: int32, 2: int16, 3: float32, 4: float64
}
```

The distinction matters to an implementation that logs or authorises controls: a
direct operate arrived with nothing reserved, and a no-reply operate will get no
acknowledgement whatever the outcome. A handler that does not care can read
`Value` and ignore `Variation`.

## EventBuffer

```go
const DefaultMaxEvents = 1000

type EventBufferConfig struct {
    MaxEvents int // total capacity across all classes; zero uses DefaultMaxEvents
}

func NewEventBuffer(cfg EventBufferConfig) *EventBuffer

func (b *EventBuffer) Add(e Event)
func (b *EventBuffer) Select(mask dnp3.Class, limit int) []Event
func (b *EventBuffer) SelectType(pt dnp3.PointType, limit int) []Event
func (b *EventBuffer) Confirm() int
func (b *EventBuffer) Unselect() int
func (b *EventBuffer) Release(events []Event) int
func (b *EventBuffer) Discard(events []Event) int
func (b *EventBuffer) Count(mask dnp3.Class) int
func (b *EventBuffer) Total() int
func (b *EventBuffer) SelectedCount() int
func (b *EventBuffer) Classes() dnp3.Class
func (b *EventBuffer) Overflowed() bool
func (b *EventBuffer) ClearOverflow()
func (b *EventBuffer) Reset()
```

The lifecycle is the part that matters and the part implementations get wrong:
an event is queued, then **selected** when it goes into a response, and only
**removed** when the master confirms that response. An outstation that drops
events at transmission loses exactly the data a sequence-of-events record exists
to preserve — and loses it silently, because the master has no way to know an
event it never saw was sent. `Unselect` is what happens when a confirmation does
not arrive: the events go back on the queue and are re-sent.

`SelectType` selects by point type rather than class, for a read of one kind of
event. `Release` returns some selected events to the queue — the ones that did
not fit the fragment being sent. `Discard` removes selected events that can never
be reported, because no encoding exists for them or one alone is larger than a
fragment, and counts them as lost so the overflow indication tells the master.

On overflow the **oldest** event is discarded, not the newest: after an overflow
the master's picture is already incomplete, and the recent past is what an
operator needs. The overflow is latched so it can be reported in the internal
indications, which is the only way the master learns there is a hole in its
record.

The session drives all of this. You normally only read the counters.

```go
type Event struct {
    Type      dnp3.PointType // selects which measurement field is meaningful
    Index     uint16
    Class     dnp3.Class
    Variation uint8
    Time      dnp3.Timestamp

    Binary        dnp3.Binary
    DoubleBit     dnp3.DoubleBitBinary
    Counter       dnp3.Counter
    FrozenCounter     dnp3.FrozenCounter
    Dataset           []byte
    SecurityStatistic uint32
    FrozenAnalog      dnp3.Analog
    Analog            dnp3.Analog
    BinaryOutput      dnp3.BinaryOutputStatus
    AnalogOutput      dnp3.AnalogOutputStatus
    OctetString       dnp3.OctetString

    // For TypeBinaryCommandEvent and TypeAnalogCommandEvent.
    CommandStatus dnp3.CommandStatus
    CommandState  bool    // the state a binary output was commanded to
    CommandValue  float64 // the value an analog output was commanded to
}
```

A tagged union rather than an interface keeps events allocation-free in the
buffer, which matters when a storm queues thousands per second.

## Stats

```go
type Stats struct {
    RequestsReceived  uint64
    ResponsesSent     uint64
    FragmentsSent     uint64
    ConfirmsReceived  uint64
    ConfirmTimeouts   uint64
    UnknownFunction    uint64
    RepeatedRequests   uint64 // a request repeated after a lost response, answered from the cache
    IncompleteRequests uint64 // a multi-fragment request, which is refused
    MalformedRequests  uint64
    Connections        uint64

    CommandsExecuted    uint64
    CommandsRejected    uint64
    UnsolicitedSent     uint64
    UnsolicitedTimeouts uint64

    AttributesRead uint64 // group 0 reads answered

    FilesOpened        uint64 // see File transfer
    FileBlocksSent     uint64
    FileBlocksReceived uint64
    FileErrors         uint64
    FileTimeouts       uint64
    FilesAborted       uint64

    ScheduledFreezes uint64 // FREEZE_AT_TIME freezes performed
}
```

---

# Package decoder

```go
import "github.com/dscsystems/go-dnp3/decoder"
```

Turns DNP3 octets into a structured trace. It produces a tree, not log strings:
one consumer renders it to a log, one to a terminal UI, one to text for the
command-line decoder, and none of them re-implement any parsing.

```go
func New(dir Direction, sizer app.ObjectSizer) *Decoder // pass nil for the default sizer

func (d *Decoder) Feed(data []byte, fn func(Trace))
func (d *Decoder) Reset()
func (d *Decoder) SetSynchronized(v bool)
func (d *Decoder) Stats() (link.Stats, transport.Stats)
```

`Feed` invokes `fn` for each frame found; octets that do not yet form a complete
frame are buffered until they do.

**One `Decoder` belongs to one direction of one connection.** It holds link and
transport state, and feeding both directions into a single decoder would
interleave two independent transport sequences and produce nonsense. `Reset`
clears that state, as when a connection is re-established.

`SetSynchronized` records whether the outstation's clock is set, which decides
the quality stamped on decoded timestamps. Timestamps are treated as
synchronized until told otherwise; call this from a session that has seen
NEED_TIME. An offline tool has no way to know, and marking every timestamp in a
capture as unsynchronized would be a claim the octets do not support either way.

```go
func DecodeFrame(sizer app.ObjectSizer, data []byte) (Trace, int, error)
func HexDump(data []byte) string
```

`DecodeFrame` is the one-shot form for offline tools: a frame pasted from a
capture is assumed to carry a complete fragment, which is true for the
single-frame messages that make up most DNP3 traffic. Multi-frame fragments need
a `Decoder`. Pass `nil` for the sizer to use the default.

```go
type Direction uint8
const (
    DirUnknown Direction = iota
    DirTx
    DirRx
)

type Trace struct {
    Direction Direction
    Link      LinkInfo
    Transport *TransportInfo
    App       *AppInfo

    Raw []byte // the frame's octets as they appeared on the wire
    Err error  // set when the frame itself could not be decoded
}

func (t Trace) Render(b *strings.Builder, showHex bool)
```

A frame always yields link and transport information. It yields application
information only when it completed a fragment, since a fragment can span nine
frames and only the last one finishes it — so **check `t.App != nil`**.

`Render` writes the layer tree, indented, so an operator can see at a glance
which layer a problem lives in.

```go
type LinkInfo struct {
    Control    link.Control
    Dest       uint16
    Src        uint16
    Length     uint8
    PayloadLen int // user data the frame carried
    FrameSize  int // total octets on the wire
}

type AppInfo struct {
    Header  app.Header
    Objects []app.ObjectHeader
    Values  [][]Value // decoded measurements, indexed to match Objects; nil for headers carrying none
    Err     error     // the fragment header parsed but the object headers did not
}
```

When `AppInfo.Err` is set, the headers decoded before the failure are still in
`Objects`: showing an operator what was understood before the corruption beats
showing nothing.

```go
type Value struct {
    Index uint32 // exactly as the header carried it, 32-bit ranges and prefixes included
    Type  dnp3.PointType
    Value string // formatted, not typed
    Flags dnp3.Flags
    Time  dnp3.Timestamp
}

func DecodeValues(h app.ObjectHeader, ctx objects.Context) ([]Value, bool)
func (v Value) String() string
```

The value is held as a formatted string because every consumer of this package —
a log line, a terminal table, a text dump — wants text. **Callers that need typed
measurements should use the object codecs directly**, or run a real `master`
session.

---

# Package objects

```go
import "github.com/dscsystems/go-dnp3/objects"
```

The group and variation codecs. Most of this package is generated from
`objects/spec/dnp3_objects.yaml`, the single source of truth for every group,
variation, size and field layout. Regenerate with `make generate`; the output is
committed, so consumers never run the generator.

Hand-written code covers what the table cannot express: bit-packed objects,
whose objects share octets, and commands, whose fields map onto purpose-built
structs.

## Identifying an object

```go
type GroupVar struct {
    Group     uint8
    Variation uint8
}

func GV(group, variation uint8) GroupVar
func (gv GroupVar) Key() uint16   // packed form used as a map key
func (gv GroupVar) String() string // "g30v5"
```

```go
type Descriptor struct {
    GV          GroupVar
    Name        string
    Level       int
    Kind        Kind
    Measurement dnp3.PointType

    SizeBits int  // under eight means bit-packed: objects share octets across a range
    Packed   bool

    HasFlags     bool
    HasTime      bool
    RelativeTime bool // timestamp is an offset from a preceding g51 CTO object

    ValueBits  int
    FloatValue bool // IEEE 754 rather than an integer
}

func Lookup(gv GroupVar) (Descriptor, bool)
func All() map[GroupVar]Descriptor // must not be modified
func (d Descriptor) SizeOctets() (int, bool)
func (d Descriptor) String() string
```

`ValueBits` and `FloatValue` are recorded rather than inferred from the variation
number, because the mapping is not consistent across groups: variation 3 is a
32-bit integer in group 30 and a single-precision float in group 40. An
outstation choosing which variation can carry a reading needs the real answer,
not a rule that happens to hold for one group.

`SizeOctets` reports false for packed objects: they are measured per range, not
per object.

```go
type Kind uint8
const (
    KindUnknown Kind = iota
    KindStatic
    KindEvent
    KindCommand
    KindCommandEvent
    KindTime
    KindClass
    KindIndication
    KindDeadband
    KindString
    KindFile
    KindAttribute
)
```

`Kind` is what lets a master decide whether a header names data, a command, or a
class to poll.

## Codecs

```go
type Codec[T any] struct {
    Parse func(buf []byte, ctx Context) T
    Write func(dst []byte, v T, ctx Context) []byte
}

func BinaryCodec(gv GroupVar)       (Codec[dnp3.Binary], bool)
func DoubleBitCodec(gv GroupVar)    (Codec[dnp3.DoubleBitBinary], bool)
func CounterCodec(gv GroupVar)      (Codec[dnp3.Counter], bool)
func AnalogCodec(gv GroupVar)       (Codec[dnp3.Analog], bool)
func BinaryOutputCodec(gv GroupVar) (Codec[dnp3.BinaryOutputStatus], bool)
func AnalogOutputCodec(gv GroupVar) (Codec[dnp3.AnalogOutputStatus], bool)
```

`Parse` assumes `buf` holds at least the object's size. Callers get that
guarantee from the framing layer, which has already validated the header's
length arithmetic against the fragment — if you call a codec on bytes of your
own, you must check the length yourself.

```go
type Context struct {
    Synchronized bool      // the outstation's clock was synchronised
    CTO          time.Time // common time of occurrence from the most recent g51 object
    HasCTO       bool
    CTOSynchronized bool // the clock that took the CTO was synchronised (g51v1, not g51v2)
}

func (c Context) WithCTO(t time.Time) Context
func (c Context) WithGroup51(t time.Time, variation uint8) Context
func (c Context) RelativeTime(offsetMillis uint16) dnp3.Timestamp
func (c Context) RelativeOffset(t dnp3.Timestamp) uint16
func (c Context) TimeQuality() dnp3.TimestampQuality
```

`Context` carries what a decoder needs that is not in the object itself. Both
things in it are properties of the session rather than of the octets.

## Commands and times

```go
const CROBSize = 11
const (
    AnalogOutput32Size    = 5 // g41v1
    AnalogOutput16Size    = 3 // g41v2
    AnalogOutputFloatSize = 5 // g41v3
    AnalogOutputDblSize   = 9 // g41v4
)
const Time48Size = 6

func AppendCROB(dst []byte, c dnp3.ControlRelayOutputBlock) []byte
func ParseCROB(buf []byte) dnp3.ControlRelayOutputBlock

func AppendAnalogOutputInt16(dst []byte, v dnp3.AnalogOutputInt16) []byte
func AppendAnalogOutputInt32(dst []byte, v dnp3.AnalogOutputInt32) []byte
func AppendAnalogOutputFloat32(dst []byte, v dnp3.AnalogOutputFloat32) []byte
func AppendAnalogOutputFloat64(dst []byte, v dnp3.AnalogOutputFloat64) []byte
func ParseAnalogOutputInt16(buf []byte) dnp3.AnalogOutputInt16
func ParseAnalogOutputInt32(buf []byte) dnp3.AnalogOutputInt32
func ParseAnalogOutputFloat32(buf []byte) dnp3.AnalogOutputFloat32
func ParseAnalogOutputFloat64(buf []byte) dnp3.AnalogOutputFloat64

func AppendTime48(dst []byte, t dnp3.Timestamp) []byte
func ParseTime48(buf []byte) dnp3.Timestamp
func ParseTimeDelay(variation uint8, buf []byte) uint32 // always milliseconds
```

`ParseTimeDelay` handles group 52: variation 1 counts seconds and variation 2
counts milliseconds, and both are returned in milliseconds so callers need not
care — which is the whole reason the two variations exist separately on the wire.

## File transfer objects

Group 70 is the one group whose objects are variable length, so these are the
only codecs here that can fail: the object measures itself, and a device that
declares a name longer than the object holding it has to be refused rather than
sliced. Errors wrap `dnp3.ErrMalformed`.

```go
func ParseFileCommand(buf []byte) (FileCommand, error)             // g70v3: open, delete
func ParseFileCommandStatus(buf []byte) (FileCommandStatus, error) // g70v4: the answer
func ParseFileTransport(buf []byte) (FileTransport, error)         // g70v5: one block
func ParseFileTransportStatus(buf []byte) (FileTransportStatus, error) // g70v6
func ParseFileDescriptor(buf []byte) (FileDescriptor, error)       // g70v7: what a file is
func ParseFileAuth(buf []byte) (FileAuth, error)                   // g70v2
```

```go
const (
    FileAuthSize            = 12 // g70v2
    FileCommandSize         = 26 // g70v3
    FileCommandStatusSize   = 13 // g70v4
    FileTransportSize       = 8  // g70v5
    FileTransportStatusSize = 9  // g70v6
    FileDescriptorSize      = 20 // g70v7
)
```

The fixed portion of each object, which is also where its variable part — a
name, a password, a block of data — begins.

```go
func AppendFileCommand(dst []byte, c FileCommand) []byte
func AppendFileCommandStatus(dst []byte, s FileCommandStatus) []byte
func AppendFileTransport(dst []byte, t FileTransport) []byte
func AppendFileTransportStatus(dst []byte, s FileTransportStatus) []byte
func AppendFileDescriptor(dst []byte, d FileDescriptor) []byte
func AppendFileAuth(dst []byte, a FileAuth) []byte
```

`FileTransport.Last` is the top bit of the
block number on the wire, unpacked into a field, because it is the only thing
that says a transfer has ended.

```go
func ParseDirectory(data []byte) ([]dnp3.FileInfo, error)
func DescriptorFor(info dnp3.FileInfo, requestID uint16) FileDescriptor
```

Reading a directory is reading a file: what comes back is a run of descriptors
laid end to end, each saying how long it is. That is why a descriptor carries a
name offset at all — it is what makes the run walkable.

## Attribute, command event and extended-service objects

```go
const AttributeHeaderSize = 2   // data type and length
const MaxAttributeValue   = 255

func ParseAttribute(set, variation uint8, buf []byte) (dnp3.Attribute, int, error)
func AppendAttribute(dst []byte, a dnp3.Attribute) ([]byte, error)

func StringAttribute(variation uint8, text string) dnp3.Attribute
func IntAttribute(variation uint8, v int64) dnp3.Attribute
func UintAttribute(variation uint8, v uint64) dnp3.Attribute
func ListAttribute(items []dnp3.AttributeListItem) dnp3.Attribute
```

`ParseAttribute` returns the octets it consumed. `AppendAttribute` picks the
plain or extended list form from the length, as described under
[Attribute lists](#attribute-lists).

```go
func CommandEventSize(group, variation uint8) (int, bool)
func ParseCommandEvent(group, variation uint8, buf []byte) (dnp3.CommandEvent, bool)
func AppendCommandEvent(dst []byte, group, variation uint8, e dnp3.CommandEvent) []byte
```

Groups 13 and 43, whose encodings differ in ways the generated table does not
capture: a binary command event packs the commanded state into the status
octet.

```go
type DatasetElement struct {
    Code, DataType, MaxLength uint8
    Ancillary                 []byte
}

func ParseDatasetDescriptor(data []byte) ([]DatasetElement, error)
func AppendDatasetDescriptor(dst []byte, elements []DatasetElement) ([]byte, error)

type ActivationStatus struct {
    Code uint8
    Text string
}

type ActivationResult struct {
    Delay    time.Duration
    Statuses []ActivationStatus
}

func ParseActivationResult(data []byte) (ActivationResult, error)
func AppendActivationResult(dst []byte, v ActivationResult) ([]byte, error)
```

Group 86 dataset descriptors and the group 91 result of ACTIVATE_CONFIG.

```go
type AuthChallenge struct {
    Sequence          uint32
    User              uint16
    Algorithm, Reason uint8
    Data              []byte
}

type AuthReply struct {
    Sequence uint32
    User     uint16
    MAC      []byte
}

type AuthKeyStatus struct {
    Sequence                         uint32
    User                             uint16
    WrapAlgorithm, Status, Algorithm uint8
    Challenge, MAC                   []byte
}

type AuthKeyChange struct {
    Sequence uint32
    User     uint16
    Wrapped  []byte
}
```

```go
func ParseAuthChallenge(data []byte) (AuthChallenge, error)  // g120v1
func ParseAuthReply(data []byte) (AuthReply, error)          // g120v2
func ParseAuthKeyStatus(data []byte) (AuthKeyStatus, error)  // g120v5
func ParseAuthKeyChange(data []byte) (AuthKeyChange, error)  // g120v6

func AppendAuthChallenge(dst []byte, v AuthChallenge) []byte
func AppendAuthReply(dst []byte, v AuthReply) []byte
func AppendAuthKeyStatus(dst []byte, v AuthKeyStatus) []byte
func AppendAuthKeyChange(dst []byte, v AuthKeyChange) []byte
```

The group 120 objects of secure authentication.

```go
var (
    ErrAttribute            // wraps dnp3.ErrMalformed
    ErrAuthenticationObject // wraps dnp3.ErrMalformed
    ErrFileObject           // wraps dnp3.ErrMalformed
)
```

The errors the variable-length parsers return, so a caller can tell which kind
of object was malformed and still classify it with `errors.Is(err,
dnp3.ErrMalformed)`.

## Packed objects

```go
func AppendPackedBinary(dst []byte, values []bool) []byte
func AppendPackedDoubleBit(dst []byte, values []dnp3.DoubleBit) []byte
func ParsePackedBinary(buf []byte, count int, out []dnp3.Binary) []dnp3.Binary
func ParsePackedBinaryOutput(buf []byte, count int, out []dnp3.BinaryOutputStatus) []dnp3.BinaryOutputStatus
func ParsePackedDoubleBit(buf []byte, count int, out []dnp3.DoubleBitBinary) []dnp3.DoubleBitBinary
func PackedOctets(count int, bitsPerObject int) int
```

`ParsePackedBinary` serves group 1 variation 1, group 10 variation 1 and group
80 variation 1, which share an encoding. **Packed variations carry no quality
information, so every value comes back online** — the encoding has nowhere to say
otherwise.

---

# Package secevent

```go
import "github.com/dscsystems/go-dnp3/secevent"
```

Security events. The [security guide](security.md) explains the model and the
policy and lists every event kind. This section is the reference.

## Policy

```go
type Policy struct {
    // Delivery
    Sink            Sink        // receives events; ignored when Dispatcher is set
    Dispatcher      *Dispatcher // shared between sessions; the session does not close it
    QueueSize       int         // own dispatcher: queue bound (default 1024)
    AggregateWindow time.Duration // own dispatcher: fold repeats within this (default 1s)
    MaxAggregates   int         // own dispatcher: aggregates kept at once (default 4096)
    MaxRaw          int         // frame octets kept on an event; 0 → 64, negative → none
    DisableAudit    bool        // drop audit events for successful state changes

    // Peers and connections
    DisableMACLookup      bool
    Resolver              netpeer.Resolver // nil → netpeer.DefaultResolver()
    MACCache              *netpeer.Cache   // nil → netpeer.DefaultCache()
    MACLookupTimeout      time.Duration    // 0 → 200ms
    MACRecheckInterval    time.Duration    // re-check while open; 0 → never
    DisconnectOnMACChange bool             // needs MACRecheckInterval
    PeerBindings          map[netip.Addr]net.HardwareAddr
    RejectBindingMismatch bool
    AllowedPeers          []netip.Prefix   // nil allows any
    RejectUnlisted        bool
    AcceptRate            Rate             // per IP; 0 → 10 per 10s
    GlobalAcceptRate      Rate             // 0 → 50 per 10s
    RejectOverRate        bool
    CertExpiryWarning     time.Duration    // 0 → 30 days; negative → off

    // Link layer
    LinkTopology           LinkTopology // TopologyAuto, PointToPoint, SharedBus
    AllowedMasters         []uint16     // nil checks nothing
    RejectUnexpectedMaster bool         // needs AllowedMasters

    // Application layer (outstation)
    Functions             *FunctionPolicy
    BroadcastAllowed      []uint8 // nil → DefaultBroadcastAllowed
    RejectBroadcastMisuse bool
    ScanThreshold         int           // 0 → 20; negative → off
    ScanWindow            time.Duration // 0 → 1 minute
    CommandGuard          CommandGuard
    DuplicateWindow       time.Duration // 0 → 10 minutes; negative → off
    ClockStepThreshold    time.Duration // 0 → 1 minute; negative → off
    AuthFailureRate       Rate          // 0 → 5 per minute

    // Floods
    Limits               Limits             // zero rates → DefaultLimits
    FloodAction          Action             // Observed (default), Throttled, Disconnected
    ThrottleStatus       dnp3.CommandStatus // 0 → TOO_MANY_OPS
    ConfirmWithheldAfter int                // 0 → 3; negative → off

    // Files
    MaxFileSize int64 // 0 → not checked
}

func DefaultPolicy(sink Sink) *Policy
func (p *Policy) Valid() error

type Rate struct {
    N   int
    Per time.Duration
}

type CommandGuard func(peer PeerInfo, fc uint8, group uint8, index uint16,
    code dnp3.ControlCode) dnp3.CommandStatus
```

A nil `*Policy` turns reporting off. A policy only reports unless one of the
settings listed in [the guide](security.md#3-the-policy) says to refuse
traffic. A policy that refuses traffic does so even without a sink.

```go
type FunctionPolicy struct {
    Deny           []uint8 // function codes
    ReadOnly       bool    // everything that changes the outstation
    AllowTimeWrite bool    // except the clock

    DenyRestart, DenyApplicationControl, DenyFileWrite, DenyFileDelete bool
    DenyAssignClass, DenyDeadbandWrite, DenyTerminal, DenyUnsolDisable bool

    DenyStatus dnp3.CommandStatus // refused controls; 0 → NOT_AUTHORIZED
}

type Limits struct {
    Commands, Integrity, EventPolls, Restart, TimeWrite, AppControl Rate
    LinkStatus, LinkReset, AuthChallenges, FileOps, Frames          Rate
    Octets, Unsolicited                                             Rate
    FCBRepeats, Repeats, CommandRejects                             Rate
}

var DefaultLimits Limits // see the guide for the values
```

## Event

```go
type Event struct {
    Time      time.Time
    Kind      Kind
    Category  Category
    Severity  Severity
    Action    Action
    Protocol  string // "dnp3"
    Role      string // "master", "outstation", "bus"
    Transport string // "tcp", "tls", "udp", "serial", "pipe", "multidrop"
    ConnID    uint64
    Peer      PeerInfo
    Local     string

    Fields        FieldMask // which of the protocol fields below are set
    LinkSrc, LinkDest uint16
    LinkFunc, TransportSeq, AppFunc, AppSeq, ExpectedSeq uint8
    IIN           uint16
    Group, Variation, Qualifier uint8
    Index         uint32
    CommandStatus dnp3.CommandStatus
    ControlCode   dnp3.ControlCode
    User          uint16
    FileStatus    dnp3.FileStatus
    FileName      string
    Value         string

    Count     int
    FirstSeen time.Time
    Detail    string
    Err       error
    Raw       []byte
    Technique string
}

type Kind string

func (k Kind) Category() Category
func (k Kind) DefaultSeverity() Severity
func (k Kind) Technique() string
func (k Kind) AlwaysDeliver() bool
func (k Kind) Known() bool
func Kinds() []Kind
```

Severities, from lowest to highest: `Info`, `Notice`, `Warning`, `Alert`,
`Critical`. The actions are `Observed`, `Ignored`, `Rejected`, `Throttled`,
`Disconnected` and `Blocked`.

`Event` marshals to JSON with stable snake_case names. An application
reporting its own event through `ReportCyberEvent` sets `Kind` and whatever
context it has. The session fills in the rest.

## Delivery

```go
type Sink interface{ HandleEvent(Event) }
type SinkFunc func(Event)

func JSONLinesSink(w io.Writer) *JSONSink
func SlogSink(l *slog.Logger) Sink
func NewChannelSink(c chan<- Event) *ChannelSink
func MultiSink(sinks ...Sink) Sink
func FilterSink(min Severity, cats []Category, s Sink) Sink
func SyncSink(s Sink) Sink // deliver on the emitting goroutine

type DispatcherOptions struct {
    QueueSize       int
    AggregateWindow time.Duration // negative turns aggregation off
    MaxAggregates   int
}

func NewDispatcher(sink Sink, opts DispatcherOptions) *Dispatcher
func (d *Dispatcher) Submit(e Event) bool // never blocks; false when dropped
func (d *Dispatcher) Stats() Stats
func (d *Dispatcher) Close() error        // flushes, then stops

type Stats struct {
    ByKind     map[Kind]uint64
    ByCategory map[Category]uint64
    Delivered, Aggregated, Dropped, SinkPanics uint64
}
```

`Submit` takes an event as it is. Sessions fill in the kind's defaults before
submitting, and so do emitters (`NewEmitter`, `Emitter.Emit`) built by code
that reports its own events outside a session.

## Peers

```go
type PeerInfo struct {
    Network     string
    RemoteAddr  netip.AddrPort
    LocalAddr   netip.AddrPort
    MAC         net.HardwareAddr
    MACSource   MACSource // none, neighbor, gateway, static, custom
    OnLink      bool
    Interface   string
    TLS         *TLSPeer
    ConnectedAt time.Time
    SerialPort  string
    LinkAddr    uint16
}

func ClassifyTLS(err error) (Event, bool) // map a handshake error to a tls.* event

type VerifyError struct { // TLSConfig.VerifyConnection refused the peer
    Leaf *x509.Certificate
    Err  error
}
```

---

# Package netpeer

```go
import "github.com/dscsystems/go-dnp3/netpeer"
```

Finds the MAC address behind a peer's IP, and remembers which MAC, DNP3 link
address and certificate each IP has shown, so that a change is noticed. It
depends on nothing else in go-dnp3 and works with any `net.Conn`.

```go
func Lookup(ctx context.Context, r Resolver, ip netip.Addr) (Result, error)
func OnLink(ip netip.Addr) (iface string, ok bool)

type Result struct {
    MAC       net.HardwareAddr
    Source    Source // SourceNone, SourceNeighbor, SourceGateway, SourceStatic, SourceCustom
    OnLink    bool
    Interface string
    Gateway   netip.Addr // for SourceGateway: the next hop whose MAC this is
    Local     bool       // our own address
}

type Resolver interface {
    Lookup(ctx context.Context, ip netip.Addr) (Neighbor, error)
}
type ResolverFunc func(ctx context.Context, ip netip.Addr) (Neighbor, error)
type Authoritative interface { Resolver; Authoritative() bool }

func DefaultResolver() Resolver
func SetDefaultResolver(r Resolver) // nil restores the platform's

var ErrUnsupported, ErrNotFound error
```

`Lookup` decides whether the peer is on-link before asking the resolver. For
a peer off-link it reports the gateway's MAC as `SourceGateway`, never as the
peer's. Not finding a MAC is not an error. The platform resolvers are
netlink on Linux, `GetIpNetTable2` on Windows and the routing socket on
macOS and the BSDs. Other platforms return `ErrUnsupported`.

```go
func NewCache(ttl time.Duration, max int) *Cache // 0 → 30 days, 4096 entries
func DefaultCache() *Cache

func (c *Cache) Observe(o Observation) []Change
func (c *Cache) Len() int
func (c *Cache) Save(w io.Writer) error
func (c *Cache) Load(r io.Reader) error

type Observation struct {
    IP          netip.Addr
    MAC         net.HardwareAddr
    Source      Source
    LinkAddr    uint16
    HasLinkAddr bool
    CertSHA256  string
    Time        time.Time
}

type Change struct {
    Kind ChangeKind // MACChanged, IPChanged, MACShared, LinkAddrChanged, CertChanged
    IP, OldIP netip.Addr
    OldMAC, NewMAC net.HardwareAddr
    OldLinkAddr, NewLinkAddr uint16
    OldCert, NewCert string
    LastSeen time.Time
}
```

---

# Internal types in the public API

Two exported signatures name types from `internal/app`, which external modules
cannot import:

```go
func (s *master.Session) LastIIN() app.IIN
type master.ResponseInfo struct { IIN app.IIN; … }
```

Values of these types are still fully usable from outside — you just cannot write
the type name:

```go
func (h *myHandler) BeginFragment(info master.ResponseInfo) {
    iin := info.IIN            // type inference: fine
    if iin.HasError() {        // methods: fine
        log.Println("outstation reports", iin) // String(): fine
    }
}

// var x app.IIN     ← will not compile: internal package
// func f(i app.IIN) ← same
```

If you need to store or pass one across your own function boundaries, keep it in
an inferred local, convert it with `.String()`, or extract the octets with
`.Octets()`.

The methods available on an IIN value are:

```go
func (i IIN) Octets() (iin1, iin2 byte)
func (i IIN) Has(mask IIN) bool
func (i IIN) HasAny(mask IIN) bool
func (i IIN) Set(mask IIN) IIN
func (i IIN) Clear(mask IIN) IIN
func (i IIN) HasEvents() bool     // any of the three event-class bits
func (i IIN) HasError() bool      // any of the error bits
func (i IIN) EventClasses() IIN
func (i IIN) String() string      // "CLASS_1_EVENTS|DEVICE_RESTART", or "—" when clear
```

The bits themselves are named `IINClass1Events`, `IINNeedTime`,
`IINDeviceRestart`, `IINEventBufferOverflow`, `IINNoFuncCodeSupport`,
`IINObjectUnknown`, `IINParameterError`, `IINDeviceTrouble`, `IINLocalControl`,
`IINBroadcast`, `IINAlreadyExecuting`, `IINConfigCorrupt` — but since you cannot
name the constants either, test them through `HasError`, `HasEvents`, or the
string.

`decoder`'s `New`, `DecodeFrame` and `DecodeValues` also mention
`app.ObjectSizer`, `app.Header` and `app.ObjectHeader`. `nil` satisfies the
sizer parameters, and the header values are reachable through `Trace.App`.

---

## See also

- [User guide](user-guide.md) — how to build things with this
- [Device profile](device-profile.md) — what is and is not supported, including the gaps
- [`SKILL.md`](../SKILL.md) — condensed reference for AI coding agents
