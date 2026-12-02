# Recorder Architecture (Implementation)

This document describes the **internal architecture** of the Recording
Server: process model, package layout, threading, hot-paths, and the
boundary between MediaMTX-inherited code and Raikada-specific code.

For higher-level orientation, see:

- [`../ARCHITECTURE.md`](../ARCHITECTURE.md) — what this repo is and is not.
- [`../../platform/docs/system-blueprint.md`](../../platform/docs/system-blueprint.md) — the
  five-tier platform picture.
- [`../../platform/docs/service-boundaries.md`](../../platform/docs/service-boundaries.md) —
  what the recorder owns, platform-wide.

---

## Status

> **Scaffold.** This document is a placeholder for the deeper internal
> architecture treatment. Content will land as the implementation
> stabilizes. Until then, treat the package layout under `internal/` and
> the high-level summary in [`../ARCHITECTURE.md`](../ARCHITECTURE.md) as
> authoritative.

## Topics planned for this document

- Process model: single binary, supervisor goroutines, signal handling.
- Package layout: where MediaMTX boundaries are vs. where Raikada code
  lives, and the rules for crossing them.
- Hot-path vs. control-path separation: media frames vs. configuration
  reconciliation, audit emission, telemetry.
- Concurrency model: per-stream goroutines, locking discipline, channel
  conventions.
- Failure isolation: how a single misbehaving camera or volume is
  prevented from taking down the recorder.
- Startup sequence: bootstrap → identity load → MS reconnect → config
  apply → ingest → playback.
- Graceful shutdown: in-flight segment seal, telemetry flush, identity
  save.

## Camera drivers (`internal/camvendor`)

Where behaviour that depends on a camera's make plugs in, so callers
never test for a manufacturer themselves.

- A **driver** (`camvendor.Driver`) is one family of cameras: `amcrest`
  (Amcrest and Dahua, one HTTP API), and `generic`, which is what any
  camera does through standards (ONVIF, RTSP) and applies to all.
- A **capability** is a small interface a driver may implement.
  Today: `camvendor.Talker` (two-way audio).
- The **registry** (`drivers.Default()`) returns the drivers that apply
  to a camera, its maker's first and the generic one last. A caller
  takes the first driver that has the capability and says the camera
  supports it; `camvendor.ErrUnsupported` means "try the next".

A camera added by its stream URL has no make on record. For those the
registry asks each vendor driver that implements `camvendor.Identifier`
whether the camera is one of its own (`Registry.Identified`), and
remembers the answer while the recorder runs. The camera's stored
record is not changed.

Adding a vendor: a package under `internal/camvendor/` implementing
`Driver` and whichever capabilities it has, listed in
`drivers.Default()`. Adding a capability: an interface in
`camvendor.go`, implemented by the drivers that can do it.

Rules for drivers: errors must be safe to log and show (no URLs, no
credentials); secrets come from the `Camera`'s closures and are not
stored.

Vendor event channels (`internal/vendorevents`) and event snapshots
(`internal/snapshots/fetch.go`) still choose Amcrest vs ONVIF in their
own code, but from the same make: the camera's record, else what the
registry learnt (`makeOf` in `internal/core/foundation_wiring.go`). The
event manager asks an unrecorded camera for its make before choosing
its channel, so an Amcrest doorbell added by stream URL gets the
Amcrest channel, which is where button presses arrive.
