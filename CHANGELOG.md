# Changelog

The API is not stable yet: a minor version may change it. Pin a version.

## Unreleased

### Added

- Master: `ScanAll`, `FreezeCountersNoReply`, `AppendFile`, `FreezeAtTime`,
  `Freeze`, `AssignClass`, `InitializeData`, `InitializeApplication`,
  `StartApplication`, `StopApplication`, `SaveConfiguration` and
  `ActivateConfiguration`.
- Master: delivery of time-and-interval (g50v4), analog deadbands (g34),
  security statistics (g121/g122) and the restart delay.
- Outstation: gapped point indexes (`DatabaseConfig.Indexes`), clock
  configuration (`Config.Clock`), `DatabaseConfig.FrozenEventsOnChange`, link
  status and broadcast observers, and reads of analog deadbands (group 34).

### Changed

- **Command results are checked against the request.** A command the echo does
  not account for is `CommandUndefined` and the request fails; no OPERATE
  follows such a SELECT.
- **Cancelling a request's context now withdraws the request.** It is not sent
  if still queued, and no later step of it is sent. A transfer's handle is
  released and its reader or writer is left alone once the call returns. A
  transmitted command still cannot be recalled.
- **`WriteFile` and `AppendFile` read exactly the declared size.** A source that
  ends early is now an error (`io.ErrUnexpectedEOF`) and the transfer is
  aborted; it used to send a short file.
- File responses must match the request identifier, handle and block. A close
  or delete answered without a status is now `dnp3.ErrMalformed`.
- `FreezeAtTime` and `Freeze` reject an interval that is not a whole number of
  milliseconds. A part of one used to be dropped, so an interval under one
  millisecond was sent as "do not repeat".
- Reads of deadbands and virtual terminals naming missing points now set
  `PARAMETER_ERROR`, or `OBJECT_UNKNOWN` where the device has none of the type.

### Fixed

- UDP datagrams are answered to the endpoint that sent them, after the security
  policy has checked it.
- SAv5: the master answers challenges with fewer than 32 octets of challenge
  data; the outstation refuses aggressive mode requests with error 4.
- A confirmed link no longer rejects the next request while the previous frame
  is unacknowledged.
- Outstation: three freeze defects; GET_FILE_INFO answers with the requested
  name; large deadband responses are split across fragments.

### Migrating

- `DatabaseConfig` now holds a map, so it and `outstation.Config` can no longer
  be compared with `==` or used as map keys.
- Code that passed `WriteFile` a size larger than its source, relying on a short
  upload, must pass the true size.

## 0.9.1 — 2026-12-07

- Fixed a command count that wrapped past 255 objects in one header.

## 0.9.0 — 2026-11-21

- Security event reporting (package `secevent`) with connection, link,
  transport, application, command, file, authentication and flood events, and
  a policy that can refuse or throttle traffic.
- MAC lookup and peer identity history (package `netpeer`).
- Opt-in idle, write and handshake timeouts.

## 0.8.2 — 2026-10-28

- Interoperability tests against the otfabric/dnp3-interop images.

## 0.8.1 — 2026-10-18

- Events are confirmed as soon as the confirmation arrives.

## 0.8.0 — 2026-10-18

- Fixed outstation answers that failed the IED certification procedures; added
  conformance tests.

## 0.7.0 — 2026-10-17

- Fixed `Session.Update` ordering, clock synchronisation defaults and the
  findings of a code and documentation review.

## 0.6.0 — 2026-09-30

- Extended outstation services and symmetric SAv5 authentication.
- Event reads by group and variation; CTOs for relative-time events.
- Fixed pattern controls being operated as CROBs, and split UDP datagrams.

## 0.5.x and earlier

See the Git history and tags: 32-bit point indexes on the master (0.5.0), device
attributes (0.4.0), file transfer (0.3.0) and multidrop (0.2.0).
