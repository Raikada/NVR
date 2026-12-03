# Recorder Storage

How the Recording Server manages local storage: `StorageVolume`
inventory, fill order, retention pruning, and the failure modes of disks
under sustained recording.

The canonical entity is `StorageVolume` — see
[`../../platform/docs/domain-model.md`](../../platform/docs/domain-model.md). Platform
ownership of storage decisions is in
[`../../platform/docs/service-boundaries.md`](../../platform/docs/service-boundaries.md);
the recorder is the authoritative owner.

---

## Status

> **Scaffold.** Content will land as storage handling solidifies.

## Hard rules

- The recorder is the authoritative source of `StorageVolume` state.
  Cloud and Management Server hold projections.
- Pruning is governed by `RecordingPolicy.retention_duration`, not by
  hardcoded TTLs in storage code.
- A `RecordingSegment` referenced by an active `Clip` (state
  `requested` / `preparing` / `ready`) **must not be pruned**, even
  past policy retention. See
  [`../../platform/docs/domain-model.md`](../../platform/docs/domain-model.md) §Clip notes.
- Refusing writes when storage is exhausted is correct behavior, but
  the recorder must emit a high-severity `Event` so operators see it.

## Keep interesting footage longer

One switch on the Storage screen (`retention_keep_interesting`, off by
default). The design and its reasons are in
[ADR 0001](adr/0001-extensions-ai-cases.md), decision 15.

The recorder keeps a record of what was in every recorded segment and
gives it a class:

| Class | Meaning |
|---|---|
| `interesting` | a person, vehicle or animal moved in it, or a camera event other than plain motion fell in it (doorbell, line crossing, a bookmark and so on) |
| `motion` | something moved, and nothing more is known |
| `quiet` | local detection watched it and nothing happened |
| `unknown` | local detection watched less than 90% of it |

With the switch off, all footage is kept for the full
`RecordingPolicy.retention_duration`, as before.

With the switch on, under a policy that keeps footage for R:

- `interesting` and `unknown` footage, and footage with no record, is
  kept for R.
- `motion` footage is removed after R / 2, never sooner than two days.
- `quiet` footage is removed after R / 4, never sooner than one day.
- When a volume is nearly full, `quiet` footage is taken first, then
  `motion`, then the oldest of the rest.

Retention stays governed by the policy: the tiers are fixed fractions
of its retention, not separate TTLs, and they only ever remove sooner
what the policy would remove later. Under a policy of two days only
`quiet` footage goes early (after one day); a policy of one day or
less loses nothing early.

What is never removed early:

- a segment a clip or an investigation holds, as in the hard rules
  above;
- the segment being written;
- a segment whose record is missing, not yet final, unreadable, or
  says anything but `quiet` or `motion`;
- a segment that has an event or a bookmark by the time the pass
  looks, even if its record was made before.

So the switch does nothing without the Local detection extension:
with no detection every segment is `unknown`, or `interesting` when
the camera's own events say so. The Storage screen says this when the
switch is on and Local detection is off.

Each removal pass that removed something writes a
`storage.tier_cleanup` audit entry and the settings
`retention_tiers_last_run_at`,
`retention_tiers_last_removed_segments` and
`retention_tiers_last_freed_bytes`.

The classes come from what detection and camera events reported,
never from the written descriptions the AI assistant adds to the same
records.

## Topics planned for this document

- Volume types: `internal_disk`, `external_disk`, `network_share`,
  `ramdisk` — when each is appropriate and what its failure modes look
  like.
- Fill order: how the recorder picks a volume per camera, given
  multiple healthy volumes.
- Reserved bytes: the headroom that must not be filled, and the
  behavior near that limit.
- Pruning: the order in which segments are pruned, how clip pins
  override pruning, and what happens when no segments are prunable.
- Clip-export storage: separating clip artifacts from raw segments to
  prevent write contention.
- Volume disappearance: behavior when a mount goes away mid-recording.
- Health surfacing: how volume state propagates into `HealthStatus`
  heartbeats.
