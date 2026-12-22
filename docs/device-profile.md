# go-dnp3 device profile

What this implementation supports, in the shape of the DNP3 device profile a
vendor ships with a device.

**This is not a conformance claim.** Nothing here has been through the DNP
Users Group's certification. The repository contains a test suite modelled on
the Level 2 procedures (`conformance/`), which is a useful check and not the
same thing. Where this document says "supported", it means "implemented and
covered by tests in this repository".

Updated for frozen analogs, extended services, and symmetric authentication.

---

## Identification

| | |
| --- | --- |
| Implementation | go-dnp3 |
| Roles | Master and outstation |
| Object coverage | Level 2 objects, most of Level 3, parts of Level 4. Not certified, and the subset-configuration requirement (disabling out-of-subset objects) is not met: higher-level objects are emitted by default |
| DNP3 revision | IEEE Std 1815-2012 |

---

## Physical and link layer

| Item | Support |
| --- | --- |
| TCP client | Yes |
| TCP server | Yes, one session per channel |
| TLS | Yes, mutual authentication required, TLS 1.2 floor |
| UDP | Yes, one link frame per datagram |
| Serial | Yes, via `go.bug.st/serial` |
| Link addresses | Full 16-bit range |
| Broadcast addresses | Received and executed; never answered |
| Self-address (0xFFFC) | Opt-in outstation discovery via `Config.SelfAddress`; replies identify the configured address. A master addressing it adopts the first valid replier, with or without link confirms |
| Link confirmation | Yes, configurable, with retransmission |
| Link status / keep-alive | Yes |
| Frame size | 292 octets maximum, per the standard |

The **TCP server accepts one master at a time.** Serving several concurrently
needs a session per connection, which belongs above the channel layer and is
not implemented.

---

## Transport function

Fully implemented: segmentation, reassembly, the six-bit sequence, and the
discard rules. Every discard reason is counted separately, because "the link is
unreliable" is not a diagnosis.

Default maximum receive fragment: 2048 octets, configurable.

---

## Application layer

### Function codes

| Code | Name | Master | Outstation |
| --- | --- | --- | --- |
| 0 | CONFIRM | Sends | Receives |
| 1 | READ | Yes | Yes |
| 2 | WRITE | Yes | Time, indexed intervals, indications, deadbands, writable attributes, terminals, and dataset backend |
| 3 | SELECT | Yes | Yes |
| 4 | OPERATE | Yes | Yes |
| 5 | DIRECT_OPERATE | Yes | Yes |
| 6 | DIRECT_OPERATE_NR | Yes | Yes |
| 7/8 | IMMED_FREEZE(_NR) | Yes | Yes |
| 9/10 | FREEZE_CLEAR(_NR) | Yes | Yes |
| 11/12 | FREEZE_AT_TIME(_NR) | Yes | Yes; a time already past with no interval is refused with `PARAMETER_ERROR` |
| 13 | COLD_RESTART | Yes | Yes |
| 14 | WARM_RESTART | Yes | Yes |
| 15–19 | INITIALIZE_DATA / INITIALIZE_APPL / START_APPL / STOP_APPL / SAVE_CONFIG | Yes | `Config.Management` handler |
| 20/21 | ENABLE/DISABLE_UNSOLICITED | Yes | Yes |
| 22 | ASSIGN_CLASS | Yes | Yes |
| 23 | DELAY_MEASURE | Yes | Yes |
| 24 | RECORD_CURRENT_TIME | Yes (`SyncTimeRecorded`) | Yes |
| 25 | OPEN_FILE | Yes | Yes |
| 26 | CLOSE_FILE | Yes | Yes |
| 27 | DELETE_FILE | Yes | Yes |
| 28 | GET_FILE_INFO | Yes | Yes |
| 29 | AUTHENTICATE_FILE | Yes; automatic with `FileCredentials` | `Files.Authenticate` handler; session-scoped keys |
| 30 | ABORT_FILE | — | Yes |
| 31 | ACTIVATE_CONFIG | Yes | `Config.ActivateConfig` handler; g91v1 results |
| 32/33 | Authentication | Symmetric key exchange and challenge replies | Symmetric key exchange, challenge verification and authentication errors |
| 129 | RESPONSE | Receives | Sends |
| 130 | UNSOLICITED_RESPONSE | Receives | Sends |
| 131 | AUTHENTICATION_RESPONSE | Receives | Sends |

An unknown function code is answered with `IIN2.NO_FUNC_CODE_SUPPORT`.

### Internal indications

All fourteen defined bits are produced. `LOCAL_CONTROL`, `DEVICE_TROUBLE` and
`CONFIG_CORRUPT` depend on the device rather than the protocol, so the
application asserts them with `Session.SetIndication` (or `Config.Indications`
from the start); `ALREADY_EXECUTING` is set when a restart is requested while
the previous one is still under way and when the same `FREEZE_AT_TIME` is
requested twice.
Of note:

- `DEVICE_RESTART` is asserted on start and after a restart, and cleared only
  by a master writing g80v1 index 7.
- `EVENT_BUFFER_OVERFLOW` is latched when events are dropped, which is the only
  way a master learns its sequence-of-events record has a hole in it.
- `NEED_TIME` is asserted until a master writes the clock (or not at the start,
  with `Clock.Synchronized`), and it downgrades the quality of every timestamp the outstation reports.

### Event reads

A read of an event group (g2, g4, g11, g13, g22, g23, g32, g33, g42, g43, g88, g111, g113, g122) returns the
buffered events of that kind, whatever class they are in, in the variation named
(variation 0 keeps each point's configured one). A count qualifier limits how many; the
rest stay queued. A class read (g60 v2 to v4) takes a count the same way, and every event
in the class without one. An event read with a start-stop range or an index prefix is
refused with `PARAMETER_ERROR`, and an unknown variation with `OBJECT_UNKNOWN`.

### Fragment sizes

Transmit and receive fragment limits are configurable; both default to 2048
octets. Responses spanning several fragments are supported in both directions.

---

## Object groups

Sizes and field layouts for all of these are generated from
[`objects/spec/dnp3_objects.yaml`](../objects/spec/dnp3_objects.yaml).

| Group | Variations | Parse | Write | Notes |
| --- | --- | --- | --- | --- |
| 1 | 1, 2 | Yes | Yes | Binary input, packed and with flags |
| 2 | 1, 2, 3 | Yes | Yes | Events; v3 relative time is sent with a g51 CTO (v1 synchronised, v2 not) in every fragment that needs one, renewed past 65.535 s |
| 3 | 1, 2 | Yes | Yes | Double-bit binary input |
| 4 | 1, 2, 3 | Yes | Yes | Double-bit events |
| 10 | 1, 2 | Yes | Yes | Binary output status |
| 11 | 1, 2 | Yes | Yes | Binary output events |
| 12 | 1, 2, 3 | Yes | v1 only | CROB. The pattern control block (v2) and its mask (v3) decode, but the outstation refuses both without calling a handler: their semantics (a set of points named by a mask) are not a CROB's |
| 13 | 1, 2 | Yes | Yes | Binary output command events; raised when a control is operated on a point with a `CommandEventClass` |
| 20–23 | see spec | Yes | Yes | Counters and frozen counters |
| 30–33 | see spec | Yes | Yes | Analog inputs, frozen, and their events |
| 34 | 1, 2, 3 | Yes | Yes | Analog deadbands, writable by a master |
| 40–43 | see spec | Yes | Yes | Analog outputs, commands and events; g43 command events are raised like g13, in the width of the command unless the point names one |
| 50 | 1, 2, 3, 4 | Yes | Yes | Current-time READ v1; clock writes v1/v3; indexed time-and-interval READ/WRITE v4 |
| 51 | 1, 2 | Yes | Yes | Common time of occurrence |
| 52 | 1, 2 | Yes | Yes | Time delay |
| 60 | 1, 2, 3, 4 | Yes | Yes | Class data |
| 80 | 1 | Yes | Yes | Packed indication READ; restart indication WRITE |
| 110, 111 | any length | Yes | Yes | Octet strings, static and event |
| 112, 113 | any length | Yes | Yes | Terminal output callback, stored input, and confirmed input events |
| 0 | any | Yes | Yes | Device attributes |
| 70 | 2–8 | Yes | Yes | File transfer |
| 85–88 | v1; g86 v1–3 | Yes | Backend | Prototype/descriptor codecs, encoded storage, reads, writes, and confirmed value events; application resolves prototype-dependent values |
| 90, 91 | 1 | Yes | Yes | Application identifiers and activation results |
| 120 | 1–7, 9 framing | Yes | Yes | Symmetric SAv5 subset described below |
| 121, 122 | g121v1; g122v1/v2 | Yes | Yes | Security statistic reads and threshold events |

"Sizes only" means the framing layer can walk past the objects without
misparsing the rest of the fragment, but no codec turns them into values.

---

## Outstation behaviour

| Item | Support |
| --- | --- |
| Static data reporting | Yes, per-point configurable variation |
| Variations without flags | Used only for points whose flags are just ONLINE; any other point is reported in the matching variation with flags |
| Packed variations | g1v1, g3v1 and g10v1 reported a bit (or two) per point |
| Response order | Events first, then static data, whatever order the request named them in |
| Reads of missing points | The points that exist are reported; a range or index naming a missing one sets `PARAMETER_ERROR`, a type the device has none of sets `OBJECT_UNKNOWN` |
| Event generation | On value or quality change; analogs and counters honour a deadband |
| Freezes | Every frozen point raises an event, changed or not: the freeze is the news. With `Database.FrozenEventsOnChange`, only points whose frozen value or flags changed do |
| Deadband reference | The last **reported** value, not the last stored one |
| Event classes | 1, 2, 3 assignable per point; class 0 for static data |
| Event buffer | Configurable capacity, oldest discarded on overflow |
| Event confirmation | Events are cleared only by an application confirm |
| Class indications | IIN1.1–1.3 count only events not yet sent; the response carrying a class's last events clears its bit |
| Confirm timeout | Selected events return to the queue and are re-sent |
| A request during a confirmation wait | Ends the wait; the unconfirmed events return to the queue first |
| Unsolicited reporting | Yes, with a null response first, hold time and retries; retries repeat the objects and sequence number with the current IIN |
| Reads during an unsolicited confirmation wait | Deferred until the confirmation or its timeout; a later read replaces it, any other request discards it |
| Unsolicited while a solicited response is in progress | Held until it is finished |
| Unsolicited switched off (`Unsolicited.Enabled` false) | ENABLE and DISABLE_UNSOLICITED answered `NO_FUNC_CODE_SUPPORT` |
| Select-before-operate | Yes, with a configurable timeout; a late operate is answered `TIMEOUT` |
| Select matching | Raw object octets must match exactly |
| Controls per request | Unlimited, or capped by `MaxControlsPerRequest`; those past the cap are answered `TOO_MANY_OPS` |
| Commands to missing outputs | `NOT_SUPPORTED` and `PARAMETER_ERROR`, without reaching the handler. Which outputs exist is the `CommandHandler`'s to say through `OutputPoints`, or else the database's output status points' (with none of the type, every command goes to the handler) |
| Multi-fragment responses | Yes; the first fragment carries the request's sequence number and each later one increments it |
| Multi-fragment requests | No, see the known gaps |
| Broadcast requests | Executed, not answered; `IIN1.BROADCAST` on the next response. Sent to 0xFFFE, that response asks for confirmation and the indication clears once it is confirmed; sent to 0xFFFD or 0xFFFF, it clears once reported |
| Clock | Set by a master; the outstation reports `NEED_TIME` until then, and again `Clock.SyncInterval` after each write; `Clock.Holdover` after that, the clock is reported unsynchronized |
| Clock procedures accepted | Direct write (g50v1) and the recorded-time procedure (RECORD_CURRENT_TIME then a g50v3 write) |
| Cold and warm restart | Yes, answered with a g52v2 time delay; an Application implementing `RestartSupport` can refuse either, with `NO_FUNC_CODE_SUPPORT` |

Frozen analogs have independent storage and point configuration. Size
`Database.FrozenAnalog`, configure `TypeFrozenAnalog`, and freeze running g30
inputs with immediate, clear, or scheduled freezes. Reads route to g31 and
events to g33, including class and unsolicited reporting. Counter and analog
freeze targets may share a schedule.

`Database.TimeAndInterval` sizes indexed g50v4 storage. READ g50v1 reports the
current clock and READ g80v1 reports a packed range of current indications.
`Database.VirtualTerminal` sizes terminal inputs; `TerminalWrite` consumes
master output, and `UpdateVirtualTerminal` queues g113 input events, including
successive identical input blocks.

Application/configuration function codes 15–19 call `Management.Manage` with
a copied object section. `ActivateConfig` receives configuration-file names
from g70v8 and returns a g91v1 delay and status list. These operations require
device-specific handlers; an absent handler reports `NO_FUNC_CODE_SUPPORT`.

### Default variations

| Type | Static | Event |
| --- | --- | --- |
| Binary input | g1v2 | g2v2 |
| Double-bit | g3v2 | g4v2 |
| Binary output status | g10v2 | g11v2 |
| Counter | g20v1 | g22v5 |
| Frozen counter | g21v1 | g23v5 |
| Analog input | g30v1 | g32v3 |
| Frozen analog input | g31v1 | g33v3 |
| Analog output status | g40v1 | g42v3 |

**The analog defaults are 32-bit integers.** That is the widest lossless
*integer* encoding, but it truncates fractions: a point reporting 123.5 arrives
as 123. A point that carries fractions must be configured for g30v5 or g30v6.
This is the encoding behaving as specified, not a defect, and it is the first
thing to check when values look wrong.

---

## Master behaviour

| Item | Support |
| --- | --- |
| Startup sequence | Clear restart → disable unsolicited → integrity poll → enable unsolicited |
| Sequence integrity | The steps are chained, so nothing can be interleaved |
| Integrity poll | Classes 0, 1, 2 and 3 |
| Class polls | One-shot and periodic |
| Range reads | Yes, any group and variation |
| Point indexes received | Full 32-bit width, from four-octet ranges and index prefixes |
| Unsolicited handling | Yes, separate sequence space, duplicate detection |
| Commands | Direct operate, direct operate no-reply, select-before-operate |
| Command results | Per-point status; a partial success is reported as a failure, and so is an echo that does not account for every command as sent |
| Cancellation | An unsent request is discarded and a chain goes no further; a transmitted request cannot be recalled |
| File transfer | Responses matched by request identifier, handle and block; the declared write size is enforced; a cancelled or failed transfer releases its handle |
| Clock synchronisation | LAN (write time) and serial (delay-measure first) |
| Restart detection | Re-runs the startup sequence, guarded against re-entry |
| Deadband writes | Yes, g34v3 |
| Keep-alive | Link status request on an idle link |
| Reconnect | Exponential backoff with jitter |

---

## Security behaviour

These rows hold only when the session's `Config.Security` sets the field.
Without a policy, none of them applies. See [security.md](security.md).

| Item | Support |
| --- | --- |
| Security event reporting | Typed events for connection, TLS, peer identity, link, transport, application, authentication, control, command, flood and file anomalies. Report only by default |
| Peer allowlist | `AllowedPeers` and `RejectUnlisted`: closed before any TLS handshake |
| Master address allowlist | `AllowedMasters` and `RejectUnexpectedMaster`: dropped before the link layer acts, so an unlisted master cannot reset link state |
| Function policy | `FunctionPolicy` refuses functions for every peer. A refused function is answered `NO_FUNC_CODE_SUPPORT`, a refused control `NOT_AUTHORIZED` (configurable), and the handler is not called |
| Broadcast policy | Broadcasts outside `BroadcastAllowed` are reported, or dropped with `RejectBroadcastMisuse` |
| Flood throttling | With `FloodAction: Throttled`, controls beyond the limit are answered `TOO_MANY_OPS` (configurable) and other requests `PARAMETER_ERROR`, without executing them. Link status, link reset and SAv5 challenges are never throttled |
| Idle and write timeouts | `IdleTimeout`, `FrameAssemblyTimeout`, `WriteTimeout` (outstation), `WriteTimeout` (master). Off by default |
| Second connection while serving | Left in the backlog (default), or closed at once with `BusyReject` |
| UDP peer pinning | `UDPConfig.PinPeer` drops datagrams from anyone but the peer |
| Application certificate check | `TLSConfig.VerifyConnection` runs after standard verification; a refusal is reported as `tls.cert_rejected` |

## Interoperability

Verified against opendnp3, in both directions. The recorded run built
opendnp3 natively rather than in the container `make interop-build` produces;
[interop-results.md](interop-results.md) says how it differed, and records the
run against a commercial SCADA gateway, feature by feature:

| Peer | Version | Our master → their outstation | Their master → our outstation |
| --- | --- | --- | --- |
| [opendnp3](https://github.com/dnp3/opendnp3) | 3.1.2 (final release) | Integrity and class polls, controls, both clock procedures | All object headers parsed, no errors |

## Known gaps

Listed rather than left to be discovered:

- **Multi-fragment requests** are not reassembled. A request must arrive as one
  fragment with both FIR and FIN set; anything else is discarded, and the
  next response carries `PARAMETER_ERROR`. This bounds the size of a control,
  write or file-block request to `MaxRxFragment` (default 2048 octets), and a
  master that splits a larger request across fragments cannot be served.
  Refusing is deliberate: acting on half a control request is worse than not
  acting on it.

- **Device attributes** (group 0) support reads in any set and same-type writes
  to attributes listed in `Config.WritableAttributes`. Variation 255 reports
  the writable property. `Config.AttributeWrite` may persist or reject a write;
  persistence across process restarts belongs to the application.

  Variation numbers, both those the outstation answers with and the names this
  library prints, follow IEEE 1815-2012's set 0 (the table Wireshark's DNP3
  dissector also uses): the point counts are 221, 224, 229, 233, 236 and 239,
  the fragment sizes 240 and 241. The numbers an outstation answers with are
  listed in `outstation/attribute.go`.
- **File transfer** (group 70) is implemented for reading, writing, listing and
  deleting: `OPEN_FILE`, `CLOSE_FILE`, `DELETE_FILE`, `ABORT_FILE`,
  `GET_FILE_INFO`, and the `READ`/`WRITE` of group 70 variation 5 blocks.
  `AUTHENTICATE_FILE` validates credentials via `Files.Authenticate` and returns
  a random key bound to the requesting link source, connection, and file timeout.
  When authentication is configured, opens and deletes require that key. A master
  configured with `FileCredentials` authenticates automatically before each open
  and delete. File passwords need transport confidentiality; this handshake
  does not encrypt them. An outstation serves one transfer at a time. Blocks must
  arrive in order — the outstation cannot rewind a stream, so a master that
  re-requests an earlier block is answered with `BLOCK_SEQUENCE`.
  `GET_FILE_INFO` follows this implementation's reading of the standard, with
  the file named in a variation 7 descriptor; it has not been exercised against
  another vendor's device.
- **Point indexes above 65535** are received by a master at full width but
  cannot be commanded: the master's command constructors take 16-bit indexes.
  An outstation's database is likewise 16-bit, holding at most 65536 points of
  each type; a request naming a higher index is answered as naming no point
  (a command for one is refused with `NOT_SUPPORTED`) rather than wrapped onto
  one that exists.
- **Datasets** (groups 85–88) have encoded object storage, prototype/descriptor
  element codecs, range/all-object reads, write callbacks, class assignment,
  and confirmed event snapshots. `Config.DatasetWrite` must validate and apply
  prototype-dependent values and descriptor index mappings. Automatic prototype
  expansion, typed dataset element controls, and backend persistence are not
  provided. Master handlers may implement `master.DatasetHandler` to receive
  complete encoded objects.
- **Secure Authentication v5** implements a symmetric subset: locally provisioned
  128/256-bit AES update keys, RFC 3394 session-key wrapping, SHA-256 HMAC with
  16-byte MACs, critical-request challenge/reply, source binding, time/message
  expiry, function authorization, and security statistic reads/events. Both
  peers opt in using `Config.SecureAuthentication`. Aggressive mode, authenticated
  unsolicited traffic, remote user/update-key management, other MAC algorithms,
  and a complete certified SAv5 profile are not implemented. An outstation
  discards an aggressive mode request and answers it with error code 4,
  aggressive mode not supported (g120v7). TLS is a separate
  transport feature and does not substitute for DNP3 Secure Authentication.

  Every request that changes state is critical and is challenged: writes,
  selects and operates, restarts, application and configuration functions, file
  operations, freezes (immediate, clear and at-time), `ASSIGN_CLASS`,
  `INITIALIZE_DATA`, and the enable and disable of unsolicited reporting. Reads,
  confirms and the delay measurement are not. The primitives are checked
  against published test vectors (RFC 3394 wrapping across every key size,
  RFC 4231 HMAC-SHA-256 truncated to 16 octets) and the exchange against
  replay, expiry, wrong-MAC and wrong-request attacks. What has **not** been
  checked, for want of the standard's text and any reference implementation, is
  whether the MAC input (the whole challenge fragment followed by the original
  request) and the object layouts match what another vendor's device expects;
  until they have been, treat it as compatible with this library only.
- The **TCP server** serves one master at a time.
- **Analog output status points are not driven by analog output commands** in
  the library: a command reaches the `CommandHandler`, and it is the
  application's job to reflect it back into the database. Whether a device
  assumes a setpoint, holds it, or drives plant that only approaches it is a
  property of the device, not of the protocol, so the library does not decide.
  `cmd/dnp3-outstation` shows the usual answer — it holds what it was written
  and reports it back on the status point.
