# Interoperability results

What was run against other implementations, when, and what that does and does
not show.

## Features against independent implementations

"Yes" means exercised in one of the two runs below. Anything else rests on this
project's own tests, where both ends are go-dnp3 or a scripted peer.

| Feature | opendnp3 3.1.2 | SCADA Data Gateway 5.2.2 |
| --- | --- | --- |
| TCP, unconfirmed link | Yes | Yes |
| TCP with link confirms, TCP with the connection reversed | No | Yes |
| UDP, TLS, serial | No | Yes (serial over pseudo terminals) |
| SAv5 | No | Yes, both directions |
| Binary, counter, analog points and events | Yes | Yes |
| Frozen counter, output status | Yes | Yes |
| Double-bit | No | Yes |
| Octet strings (g110/g111) | Yes | Outstation side of the gateway only |
| Static and event variations, floating point | Partly | Yes |
| Unsolicited, fragmentation, event overflow, quality flags | No | Yes |
| CROB and analog output, select, direct and no-reply | Partly | Yes |
| Command events (g13/g43) | No | Yes |
| Time synchronisation, restart | Yes (time) | Yes |
| Class, range and periodic reads, freeze, deadband write | Class reads | Yes |
| File transfer, device attributes | No | No |
| Data sets, virtual terminal, configuration activation | No | No |

## SCADA Data Gateway

| | |
| --- | --- |
| Date | 2026-12-22 |
| go-dnp3 | the unreleased changes listed in the [changelog](../CHANGELOG.md) |
| Peer | Triangle MicroWorks SCADA Data Gateway 5.2.2, native Linux installation |
| Directions | its master against our outstation, and our master against its outstation |
| Result | all 34 tests passed |

The suite is not part of this repository, because it needs a licensed product.
Not every row above was run in both directions: SDG's configuration decides what
each of its two ends can send. Its master has no octet string points, and its
outstation declines device attributes, files and freeze requests. It offered no
configuration for data sets, file transfer, configuration activation or virtual
terminals. The master's file response checks have therefore been tried only
against go-dnp3 and a scripted peer.

## opendnp3

The suite in `interop/` is the thing to rerun; this records one run of it.

| | |
| --- | --- |
| Date | 2026-09-30 |
| go-dnp3 | branch `claude/cool-johnson-ece4uk` at the commit that added this file |
| opendnp3 | 3.1.2 (`26b4c01`), the tag `interop/Dockerfile.opendnp3` pins |
| Run | Natively, not in a container: the machine had no Docker daemon |

## How this run differed from `make interop-build`

The Dockerfile builds opendnp3 in a container. This run built the same source
with CMake directly, and two of its dependencies came from somewhere else:

- **asio**: Debian's `libasio-dev` 1.28.1 instead of the 1.16.0 the CMake file
  downloads. The download was refused by the network policy. opendnp3 built and
  ran against it, but it is not the exact dependency the container uses.
- **ser4cpp** (`3c44973`) and **exe4cpp** (`fb878a4`): fetched with `git` at the
  exact commits the CMake files name.

The test suite starts the peer with `docker run`, so a small `docker` shim on
`PATH` ran the demo binary and forwarded the port instead. None of that touches
the protocol, but it means "passed in the container" has not been shown.

## Our master against opendnp3's outstation

`go test -tags interop -v ./interop/`: all five pass.

| Test | Result |
| --- | --- |
| `TestIntegrityPoll` | 10 binaries, 10 analogs, 10 counters; `IIN=NEED_TIME` |
| `TestControls` | select-before-operate on index 3 and a float analog output on index 1: `SUCCESS` |
| `TestClassPolls` | pass |
| `TestClockSync` | pass |
| `TestNoDecodeErrors` | 10 of each including 10 octet strings; no decode errors |

## opendnp3's master against our outstation

Following `interop/reverse.sh` by hand: integrity scan, a CROB, an event scan.
This direction is observation, not assertion: the log was read, not scripted
against. opendnp3's master parsed every object our outstation sent, with no
error, warning or malformed-data message:

g1v2, g2v2, g10v2, g11v2, g12v1, g20v1, g21v1, g22v5, g30v5, g32v7, g40v1,
g40v3, g42v3, g42v7, g80v1.

## What the opendnp3 run does not show

- **File transfer (g70) and device attributes (g0).** opendnp3 3.1.2 implements
  neither, so no run against it can cover them.
- **Anything added since.** Command events (g13/g43), `FREEZE_AT_TIME`, event
  reads by group and variation, and relative-time events with a CTO were not
  exercised against opendnp3.
- **Link-layer confirmations, serial, UDP and TLS.** The run was plain TCP with
  unconfirmed link frames.

The SDG run above covers some of this. Neither covers file transfer or device
attributes, and neither says anything about other vendors' devices.
