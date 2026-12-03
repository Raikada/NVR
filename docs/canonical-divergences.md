# Canonical Divergences

This document lists every place the recorder's current HTTP API
implementation — described faithfully in
[`../api/openapi.yaml`](../api/openapi.yaml) — diverges from the
canonical domain model in
[`../../platform/docs/domain-model.md`](../../platform/docs/domain-model.md).

Each entry is **tracked debt**, not a unilateral repair. Resolutions
are out of scope for this run. Each one will be resolved either by a
code change (PR), a canonical-model change (ADR), or — most often —
both, coordinated. Until then, the spec describes the divergent
reality and this document tracks the gap.

The authoritative spec is the OpenAPI document. This file is the
running list of "things the spec describes truthfully but should
eventually not have to describe at all."

Entries are grouped by severity:

1. **Canonical-rule violations** — exposing internal types at the
   public boundary, missing required canonical context like
   `tenant_id`, security-shape divergences. These are the worst.
2. **Name / shape mismatches** — string identifiers where canonical
   expects UUIDs, schemas that are subsets of their canonical
   counterparts.
3. **Data-classification gaps** — fields that aren't redacted or
   masked correctly relative to `../../platform/docs/data-classification.md`.
4. **Cosmetic / structural** — tracked for completeness but not
   blocking anything.

---

## 1. Canonical-rule violations

### D1. No `tenant_id` anywhere on the API surface

> **Status: resolved.** Closed by the D1 commit on 2026-04-26. See
> the Resolved section at the bottom of this document.

- **Where.** Every endpoint, every list and detail response, every
  request body.
- **What.** Per ADR 0001 cross-cutting rule 3, every canonical
  entity carries `tenant_id`. The recorder's API surface omits it
  entirely. Today the recorder is single-tenant per appliance so
  the field is implicit, but the moment cross-tier consumers (MS,
  Cloud) project from this surface the missing field becomes a
  silent translation gap.
- **Spec today.** No `tenant_id` field on any schema.
- **Canonical.** Mandatory `tenant_id: id` on every entity.
- **Proposed resolution.** Add `tenant_id` to every list and detail
  response. Recorder populates from a per-appliance value bound at
  pairing time per ADR 0002 (`PairingToken` carries `tenant_id`).
  Additive — no consumer-breaking change.

### D2. `/v3/config/paths/*` exposes `conf.Path` directly at the public surface

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.**
  `/v3/config/paths/{list,get,add,patch,replace,delete}`,
  `/v3/config/pathdefaults/{get,patch}`. Schema `PathConf`.
- **What.** ADR 0001 R5 forbids exposing MediaMTX-internal types as
  Raikada canonical types. `conf.Path` is a MediaMTX-internal type
  with ~80 fields whose vocabulary (`source`, `sourceFingerprint`,
  `record`, `runOnReady`, etc.) has no canonical equivalent. The
  canonical replacement is `Camera` plus `RecordingPolicy`.
- **Spec today.** `PathConf` exposed in full.
- **Canonical.** `Camera` + `RecordingPolicy` per `domain-model.md`.
- **Proposed resolution.** **ADR 0009 (Recorder configuration:
  `conf.Path` to canonical `Camera` + `RecordingPolicy`).** The
  translation is non-trivial: not all `conf.Path` fields map cleanly
  (`sourceOnDemand`, `runOnReady*`, segmenting knobs); some
  canonical fields (`Camera.tenant_id`, `Camera.site_id`,
  `RecordingPolicy.id`) have no `conf.Path` equivalent. ADR 0009
  must propose the migration path, the deprecation window for the
  current `/v3/config/paths/*` endpoints, and whether the new
  endpoints (`/v3/cameras/*`, `/v3/recording-policies/*`) live
  alongside the old ones during transition. D3, D4, D7, D8, D9,
  D10, and D13 are bundled under the same ADR because they share
  the same translation mechanism.

### D3. `/v3/paths/{list,get}` runtime view exposes MediaMTX vocabulary

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** `/v3/paths/list`, `/v3/paths/get/*name`. Schemas
  `Path`, `PathSource`, `PathReader`, `PathSourceType`,
  `PathReaderType`.
- **What.** `PathSource.type` (15 values) and `PathReader.type`
  (10 values) carry MediaMTX runtime concepts (`rtmpSource`,
  `webRTCSession`, `rpiCameraSource`, etc.) with no canonical
  analog. The canonical analog is `Camera.transport` (one enum
  value) plus `Stream` as a separate runtime entity.
- **Spec today.** `Path` schema with full MediaMTX vocabulary.
- **Canonical.** `Camera.transport: enum<rtsp, rtsps, rtmp, srt,
  webrtc, hls, file>` + `Stream` (separate canonical entity for
  runtime instances).
- **Proposed resolution.** Bundled under **ADR 0009**. Introduce
  `/v3/cameras/{list,get}` returning canonical `Camera`, plus
  `/v3/streams/{list,get}` for active streams. Keep
  `/v3/paths/{list,get}` as deprecated alongside until consumers
  migrate.

### D4. `PathConf.source` may contain embedded camera credentials in cleartext

> **Status: response-side mitigation resolved.** Closed by the D4
> commit on 2026-04-26. The full canonical split (`Camera.source_url`
> + `Camera.credentials_ref`) still requires ADR 0009; this entry
> now tracks only the canonical-shape gap, not the cleartext-leak
> risk. See the Resolved section.

- **Where.** `/v3/config/paths/{list,get,add,patch,replace}`,
  `/v3/config/pathdefaults/{get,patch}`. Schema `PathConf.source`.
- **What.** The `source` URL accepts the form
  `rtsp://user:pass@host/path`. The canonical model splits this
  into `Camera.source_url` (Sensitive, credential-free) plus
  `Camera.credentials_ref` (Operational pointer into a
  Credential-classified secret store). The recorder currently
  returns the credential-bearing URL in API responses without
  redaction.
- **Spec today.** `PathConf.source: string`, annotated
  `x-classification: credential` (Phase 3) but still returned in
  raw form.
- **Canonical.** `Camera.source_url` + `Camera.credentials_ref`.
- **Proposed resolution.** Even before ADR 0009 lands, redact the
  userinfo portion of `source` URLs in responses
  (`rtsp://redacted:redacted@host/path`). Full split arrives with
  ADR 0009. This is the only entry in this section recommended for
  short-term mitigation independent of the ADR.

### D5. `remoteAddr` (PII) returned to every authorized session viewer without masking

> **Status: resolved 2026-04-27.** Closed by the PII-unmasking-gate
> commit on `main`, Change-Id `2026-04-27-adr-0010-pii-gate`. ADR
> 0010 (Accepted) defines `session.pii.read`; ADR 0011 (Accepted)
> defines the JWT `scope` claim that carries it. See the Resolved
> section at the bottom of this document.

- **Where.** `RTSPConn.remoteAddr`, `RTSPSession.remoteAddr`,
  `RTMPConn.remoteAddr`, `WebRTCSession.remoteAddr`,
  `SRTConn.remoteAddr`, `HLSSession.remoteAddr`.
- **What.** Per `data-classification.md` (the cross-cutting rule
  for IP-with-session and the `AuthSession.source_ip` precedent),
  an IP address paired with an authenticated session is PII. The
  recorder currently returns full `remoteAddr` to any caller
  authorized to read sessions, regardless of whether they have an
  explicit PII-read permission.
- **Spec today.** Annotated `x-classification: pii` (Phase 3) but
  returned in cleartext to all viewers.
- **Canonical.** PII handling per `data-classification.md`, gated
  by a fine-grained role permission.
- **Proposed resolution.** Add a viewer-permission check; mask
  `remoteAddr` (last-octet redaction or `/24` aggregation) for
  callers without `session.pii.read`. **Dependency:** the canonical
  `Role` permission catalog (per ADR 0002 OQ and the broader
  identity workstream) must define `session.pii.read` as an
  explicit permission first. Until then, the spec is honest about
  what's exposed; the recorder cannot enforce a permission the
  catalog does not define.

### D6. Non-standard `Authorization: Bearer user:pass` accepted

> **Status: resolved.** Closed by the D6 commit on 2026-04-26. The
> code path is removed; the spec's `bearerUserPass` security scheme
> is gone; clients that relied on the non-standard form must use
> HTTP Basic. See the Resolved section.

- **Where.** `internal/protocols/httpp/credentials.go`; spec
  security scheme `bearerUserPass`.
- **What.** The recorder accepts `Authorization: Bearer user:pass`
  (literal colon-separated credentials inside a Bearer token).
  Inherited from upstream MediaMTX. Conflicts with the OAuth /
  RFC 6750 meaning of `Bearer` (opaque token), risks tokens being
  mishandled by middleware that assumes JWT-shaped bearers, and
  broadens the credential-extraction surface for no functional
  gain — `basicAuth` covers the same use case in a standards-
  compliant way.
- **Spec today.** Documented as `bearerUserPass` security scheme
  with a description noting it is non-standard.
- **Canonical.** ADR 0002 OQ10 (concrete credential mechanism,
  deferred). The mechanism eventually selected — JWT/JWKS, mTLS,
  opaque-bearer-with-introspection, short-lived service tokens, or
  a hybrid — does not include `Bearer user:pass`.
- **Proposed resolution.** Three-step deprecation, sequenced and
  bounded so the divergence does not linger:
  1. **Now:** mark `bearerUserPass` deprecated in
     [`../api/openapi.yaml`](../api/openapi.yaml); have the
     recorder emit a `Deprecation` HTTP response header on
     requests authenticated via the scheme.
  2. **At the moment ADR 0002 OQ10 is decided:** add a server-
     side log warning on every `bearerUserPass` use, with the
     intent that the chosen successor (JWT, mTLS, …) is the
     migration target.
  3. **One release after OQ10's mechanism ships in production:**
     remove `bearerUserPass` acceptance from
     `internal/protocols/httpp/credentials.go`. Step 3 is the only
     step that touches code; steps 1 and 2 are doc / config.
  Migration guidance for clients: move to `basicAuth` (same
  primitive, standards-compliant) immediately, then to whatever
  OQ10's successor lands.

## 2. Name / shape mismatches

All entries below are bundled under the same migration —
**ADR 0009** — because they share the canonical-translation
mechanism with D2 / D3. They are listed individually so each can
be tracked, but they will resolve together.

### D7. String path-name identifiers where canonical expects UUIDs

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** `*name` route params on `/v3/config/paths/*`,
  `/v3/paths/*`, `/v3/recordings/*`, `/v3/hlsmuxers/*`. Fields
  `Path.name`, `Recording.name`, `PathConf.name`,
  `HLSMuxer.path`.
- **What.** Routes use recorder-local string identifiers; canonical
  entities use UUIDs (`Camera.id`, `RecordingSegment.id`).
  Cross-tier consumers cannot project recorder-local strings into
  the canonical id space.
- **Spec today.** `*name` wildcard params with string values.
- **Canonical.** UUID identifiers per ADR 0001.
- **Proposed resolution.** Under ADR 0009: introduce UUID-keyed
  endpoints; recorder maintains a string-path → `Camera.id`
  translation table. String routes deprecated.

### D8. `RecordingSegment` schema is a 2-field stub (`{ start }`)

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** Schema `RecordingSegment`; endpoints
  `/v3/recordings/{list,get}`.
- **What.** Canonical `RecordingSegment` has 17 fields. The spec
  returns only `start`. Missing: `id`, `tenant_id`, `site_id`,
  `recording_server_id`, `volume_id`, `policy_id`, `started_at`
  (vs the current `start`), `ended_at`, `duration`, `container`,
  `size_bytes`, `tracks`, `checksum`, `state`, `created_at`. The
  canonical `path` field is recorder-local and per
  `data-classification.md` correctly should *not* appear in
  client-facing responses.
- **Spec today.** `RecordingSegment { start: string }`.
- **Canonical.** Full 17-field shape.
- **Proposed resolution.** Under ADR 0009: expand additively, then
  rename `start` → `started_at` in a separate non-additive change
  once consumers migrate.

### D9. `user` field on sessions is a free-form login string, not a `User.id`

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** `RTSPSession.user`, `WebRTCSession.user`,
  `RTMPConn.user`, `SRTConn.user`, `HLSSession.user`.
- **What.** Carries the username from credentials, not a canonical
  UUID reference. Cross-tier consumers cannot join sessions to
  identity.
- **Canonical.** `user_id: ref<User>` (or `LocalUser`) per
  `domain-model.md`.
- **Proposed resolution.** Under ADR 0009: add `user_id: uuid`
  alongside; deprecate `user` as a display-name alias.

### D10. `path` field on sessions is a string path-name, not a `camera_id`

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** `RTSPSession.path`, `WebRTCSession.path`,
  `RTMPConn.path`, `SRTConn.path`, `HLSSession.path`,
  `HLSMuxer.path`.
- **What.** Same root cause as D7. Cross-tier consumers cannot
  join sessions to a canonical `Camera`.
- **Canonical.** `camera_id: ref<Camera>`.
- **Proposed resolution.** Under ADR 0009: add `camera_id: uuid`
  alongside; deprecate `path` as an alias.

## 3. Data-classification gaps

### D11. SRT statistics fields carry no per-field classification annotation

> **Convention adopted, applied to the spec already.** Operational
> is the default; schemas and fields without an explicit
> `x-classification` are Operational. Only divergent classifications
> (PII, Sensitive, Credential, Restricted) are annotated. The spec's
> `info.description` declares this convention; this divergence is
> already discharged by adopting it.

- **Where.** Schema `SRTConn`, ~50 statistics fields after `user`.
- **What.** Uniformly Operational. Under the convention above, no
  annotation is required. This entry stays in the document to
  record the decision, not as outstanding debt.

### D12. `query` field on sessions may carry Sensitive / PII / Credential content

> **Status: resolved.** Closed by the D12 commit on 2026-04-26. See
> the Resolved section.

- **Where.** `RTSPSession.query`, `WebRTCSession.query`,
  `RTMPConn.query`, `SRTConn.query`, `HLSSession.query`.
- **What.** Annotated `x-classification: sensitive` (Phase 3) — but
  a customer who passes `?token=...` or `?password=...` in their
  stream URL has those values land in API responses. The recorder
  does not currently redact.
- **Spec today.** Annotated Sensitive; values returned raw.
- **Proposed resolution.** Redact known credential patterns
  (`token=`, `password=`, `key=`, `secret=`) in `query` before
  returning. Optionally return a hash or `has_query: true` marker
  rather than the full contents. Independent of ADR 0009 — can
  ship as a small recorder-side change.

### D13. No upgrade path for Restricted-classification fields when canonical `Camera` / `Site` arrive

> **Status: closed by ADR 0009 implementation on 2026-04-26.** See
> the Resolved section at the bottom of this document.

- **Where.** Forward-looking; applies when ADR 0009 lands.
- **What.** `data-classification.md` upgrades `Site.coordinates`
  and `Camera.position` to Restricted at residential precision.
  The current spec has no facility for the upgrade rule.
- **Proposed resolution.** Bundle the upgrade rule and its storage
  / transmission constraints into ADR 0009.

### D16. `motion_config` is recorder-local in v1; not on canonical Camera

> **Status: open. Lives at `/v1/recorder/cameras/{id}/motion-config`
> (Wave 4 escape hatch); future slice elevates to canonical
> `Camera.motion_config` when MS canonical Camera (slice 4-B) gains
> support.**

- **Where.** New endpoint tree
  `/v1/recorder/cameras/{id}/motion-config` (`GET` / `PATCH`) plus the
  synthetic-event helper `POST .../motion-config/test`. New conf-package
  shape `MotionConfigConfig`; persisted in `mediamtx.yml` under a
  top-level `motionConfigs:` map keyed by canonical Camera UUID.
- **What.** Motion detection is a per-camera concern that, in the
  fullness of the canonical model, would live as
  `Camera.motion_config` (sensitivity, ROI, schedule, source). v1
  ships it as a recorder-local escape hatch because:
  1. The MS canonical Camera shape is itself in motion (slice 4-B
     just landed; further fields are additive future work).
  2. ONVIF source-dispatch + the recorder-side controller are
     recorder-local concerns by nature; the operator's "configure
     motion" experience is the recorder UI for now.
  3. Persisting on `Camera` would force every recorder to honor an
     MS-issued motion_config even when the recorder has no source for
     it (e.g., RPi-camera publisher with no analytics subsystem).
- **Spec today.** `MotionConfig` schema scoped under `/v1/recorder/...`,
  not surfaced on `Camera`.
- **Canonical (proposed future slice).** `Camera.motion_config` of the
  same shape, with the recorder importing once at first start
  (mirroring slice 4-B's auto-import for Camera state) and treating
  MS-side updates as authoritative thereafter.
- **Proposed resolution.** Lift the field to canonical `Camera` when
  the MS Camera surface is comfortable carrying additive fields. The
  existing recorder-local persistence becomes a write-through cache;
  the canonical-source flag (slice 4-B's `canonical_source`) gates
  whether the recorder accepts local PATCH or only mirrors MS
  pushes.

### D17. Motion-mode recording is "always-on + annotations"; not true on-demand pipeline start/stop

> **Status: open. Wave 4 ships motion-event lifecycle
> (`recording.motion_started` / `recording.motion_ended` emissions);
> recording-pipeline start/stop on motion is deferred to a future
> engineering swing.**

- **Where.** `internal/motion/controller.go`; the v1 `RecordingPolicy.mode = motion`
  behavior on `recording_policy_translate.ApplyPolicyToPath` (sets
  `Record=true` whenever `mode != off`).
- **What.** The canonical RecordingPolicy `mode` enum includes
  `motion` per `domain-model.md`, with the implication that the
  recorder writes segments only while motion is active. The v1
  recorder treats `motion` mode the same as `continuous` for the
  pipeline: segments record continuously. The motion controller
  emits `recording.motion_started` and `recording.motion_ended` into
  the canonical Event stream so downstream consumers (clip
  extraction, MS rollups, UI timelines) can identify motion-active
  intervals.
- **Why deferred.** Driving recording pipeline start/stop on a per-
  camera basis touches the load-bearing media pipeline (`recorder` /
  `recordstore` / `stream` packages), which AGENTS.md §7 forbids
  without an explicit request. The "always on + annotations" model is
  the conservative path: motion observers (clip extraction,
  retention-aware deletion, rollups) get the lifecycle markers they
  need; the disk-cost regression is the same as `continuous` mode,
  not worse.
- **Proposed resolution.** A future engineering swing: introduce a
  per-camera "armed/idle" gate in the recorder pipeline that the
  motion controller flips via callback. Pre-event buffer continues
  via a circular frame buffer; post-event buffer overlaps with the
  controller's cooldown_ms. The change crosses a clear ADR threshold
  (segment-write-on-demand semantics, retention behavior on partial
  motion-active days, disk-IO profile) and warrants its own
  proposal.

### D18. Pre-pairing operator authentication: recorder-local LocalUser + JWT (slice 2026-05-06)

- **Where.** `internal/store/`, `internal/localauth/`, `internal/auth/manager.go`
  (LocalJWT hook), `internal/api/api_v1_recorder_login.go`, `mediamtx.yml`
  (`authInternalUsers` block).
- **What.** Pre-this-slice the recorder gated `/v1/*` (api/metrics/pprof
  actions) via an `authInternalUsers` grant restricted to `127.0.0.1/32 +
  ::1/128`. That meant: localhost browsers had unauthenticated access;
  every LAN browser was rejected before the SPA could even render. The
  intended integrator flow — download → install → open browser to LAN
  IP → log in → configure → pair to MS — was therefore broken in the
  default config.

  Post-slice posture:
  - The recorder embeds a SQLite store (`<identityDir>/recorder.db`)
    holding `LocalUser` rows (mirrors management's pattern: argon2id
    PHC-format hashes via `golang.org/x/crypto/argon2`, modernc.org/sqlite,
    pressly/goose v3 migrations).
  - On first start with an empty `local_users` table, the recorder
    auto-generates a 24-char URL-safe random password and creates a
    bootstrap admin user (`username: admin`, `is_admin: true`,
    `must_change_password: true`). The password is printed to startup
    logs as a loud banner and written to
    `<identityDir>/initial-admin-password.txt` (mode 0600). The file
    is removed on first successful password rotation.
  - `POST /v1/recorder/login` returns a recorder-local JWT signed
    with an ES256 key persisted at `<identityDir>/recorder-local-jwt.key`
    (mode 0600). The token's claim shape mirrors what the MS produces
    for operator JWTs (`mediamtx_permissions` action list, `principal_kind:
    "local_user"`, `scope: [...ADR 0010 admin permissions...]`,
    `tenant_id`, `iss: "recorder/<id>"`, `aud: "recording_server/<id>"`,
    `exp: now + 15min`).
  - The auth manager (`internal/auth/manager.go`) gains a `LocalJWT`
    hook that validates locally-issued JWTs **alongside** the MS-issued
    JWTs introduced by slice 4-D. Recorder-local + MS-issued tokens
    are both accepted on a paired recorder; on an unpaired recorder
    only recorder-local tokens validate.
  - `mediamtx.yml`'s `authInternalUsers` no longer carries a
    127.0.0.1-restricted grant for api/metrics/pprof. Internal auth
    now covers media-pipeline access only (publish/read/playback);
    every `/v1` caller authenticates via JWT.
  - `POST /v1/recorder/login` and the SPA static assets are on a
    pre-auth bypass list in `middlewareAuth` so the login screen can
    render before the operator has a token. Every other path
    (including pairing endpoints) goes through normal authentication.

- **Why a divergence and not just a feature.** The platform's
  `service-boundaries.md` and ADR 0010 / ADR 0011 ground the recorder
  as a token-validator, not a token-issuer — the MS issues operator
  JWTs in the paired profile. v1 needs a recorder-local issuance
  path to make first-run and disconnected-MS workflows work; this is
  authority that doesn't strictly belong to the recorder by the
  authoritative model. Documented here so a future ADR can replace
  the recorder-local issuer with a Cloud-tier or MS-tier flow when
  one exists (e.g., a one-time-use pre-pairing token that the
  recorder accepts in lieu of a bootstrap password).

- **Proposed resolution.** Recorder-local issuance stays useful as a
  break-glass path even after pairing (operator can log in directly
  if the MS is unreachable). The forced-rotation flow + per-account
  lockout cover the obvious risks. Future ADR may scope it more
  narrowly (e.g., recorder-local users limited to a specific
  permission subset) once Cloud-tier identity flows land.

- **Bind-posture change.** The recorder's API listener still binds
  `:9997` (all interfaces) and uses HTTPS by default — no change
  there. What changed is the auth gate: pre-slice the IP restriction
  was the gate; post-slice the JWT path is the gate. Operators that
  want loopback-only confine the bind to `127.0.0.1:9997` in
  `mediamtx.yml` (the same option as before).

## 4. Cosmetic / structural

### D14. `APIInfo` is the one parallel-shape suffix grandfathered in the `canonicalnames` lint baseline

> Renumbered from earlier draft; the original D14 (`deprecated`
> field tags missing from spec) was investigated and confirmed
> already correct in the spec — no fix needed.

- **Where.** Schema `Info` (Go type `APIInfo` in
  `internal/defs/api.go`).
- **What.** Per ADR 0001 the `*Info` suffix is forbidden as a
  parallel-shape pattern; this one predates the lint and is
  grandfathered in
  `internal/linters/canonicalnames/grandfathered.txt`.
- **Proposed resolution.** Rename in a future cleanup; until then,
  grandfathered.

### D15. `OK` / `Error` envelopes are an in-house `{status, error}` shape, not RFC 7807

- **Where.** Schemas `OK`, `Error`; every endpoint that uses them.
- **What.** Cross-tier consumers must recognize the in-house
  envelope. Differs from `application/problem+json` (RFC 7807) and
  from common industry conventions.
- **Proposed resolution.** Keep as-is for v1 to avoid breaking
  existing clients. **Forward reference: a future platform-API-
  contracts ADR will decide whether to migrate the entire platform
  to RFC 7807 or to standardize on the in-house shape across
  tiers.** Until then, this stays as-is and the recorder's idiom
  is documented in the cross-tier API contract.

---

## Out of scope for this document

Operational hardening items surfaced during the audit but not
canonical-model divergences:

- **CORS allow-list defaults.** `internal/api/api.go`'s
  `middlewarePreflightRequests` and `httpp.Server.AllowOrigins`
  control which origins can reach the API. This is a deployment-
  configuration concern, not a divergence between the API surface
  and the canonical domain model. Production deployment guidance
  lives in the recorder's deployment notes (TBD).

---

## Resolution tracking

Resolution of each entry is **out of scope for this run**. Each
entry above will be closed by:

- a code change (small, mechanical fixes — D4 redaction, D6 step 1,
  D12 redaction);
- an ADR (D2 / D3 / D7 / D8 / D9 / D10 / D13 → **ADR 0009**;
  D5 → **ADR 0010** role catalog; D6 step 3 → coordinated with
  **ADR 0011** which resolved ADR 0002 OQ10 by selecting JWT/JWKS
  for users + mTLS for service-to-service);
- a future platform-API-contracts ADR (D15 forward reference).

When an entry is closed, this document updates: the entry stays
for the historical record, with a `**Status: closed by <ADR / PR>
on <date>**` line at the top of its body.

---

## Resolved

### D5. `remoteAddr` PII gated on `session.pii.read`

**Resolved 2026-04-27.** Closed by the PII-unmasking-gate commit on
`main`, Change-Id `2026-04-27-adr-0010-pii-gate`.

The fix gates Stream-level PII redaction on the per-request
Principal's scope claim per ADR 0011 D2 / D7. The Principal-on-context
plumbing landed earlier with the JWT-middleware commit; this commit
wires its `HasPermission(PermSessionPIIRead)` check into
`internal/api/api_v1_streams.go`'s `redactStream`. Callers without the
permission see the existing redaction (`remote_addr` →
`"redacted"`, RTSP `transport_connections[].remote_addr` → `"redacted"`,
WebRTC `local_candidates[]` and `remote_candidates[]` → `"redacted"`);
callers with the permission see the raw values. Sensitive
`query_string` redaction (D12 closure) remains unconditional —
Sensitive is value-pattern redaction, not principal-gated.

Pre-OQ10 deployments using the recorder's HTTP Basic / static
authentication paths produce a service-account Principal with empty
Scope, so they fail-closed by default. A new bootstrap-config flag
`globalPIIReadGrant: bool` (default false) is the operator escape
hatch: when set, `principalFromAuthClaims` injects
`session.pii.read` into the static-auth Principal so legacy admin UIs
continue to see unmasked Stream PII without requiring an immediate
JWT migration. JWT-authed requests carry their own scope claim and
ignore the flag.

Files touched:

- `internal/conf/conf.go` — adds `GlobalPIIReadGrant` to `Conf`.
- `internal/api/principal.go` — adds `PermSessionPIIRead` constant;
  threads `globalPIIReadGrant bool` through `principalFromAuthClaims`.
- `internal/api/tenant.go` — adds `globalPIIReadGrant()` accessor
  alongside `tenantID()`, mutex-protected like its sibling.
- `internal/api/api.go` — passes the conf flag into the principal
  builder at middleware time.
- `internal/api/api_v1_streams.go` — `redactStream` takes a
  `*Principal` and skips PII rewrites when the permission is held;
  list / get handlers fetch the Principal once and pass it through.
- `internal/api/api_v1_streams_test.go` — four new test cases:
  unauthenticated, service-account-without-permission,
  principal-with-permission, and globalPIIReadGrant escape-hatch.
- `internal/api/principal_test.go` — adds the
  `globalPIIReadGrant` injection test; existing call sites updated
  for the new signature.

### D12. `query` field credential-pattern redaction

**Resolved 2026-04-26.** Closed by the D12 commit on `main`.

The fix adds `redactQueryString` in `internal/api/redact.go` and
applies it in every handler that returns a session / connection type
with a `query` field: `onHLSSessionsList/Get`,
`onRTSPSessionsList/Get` and `onRTSPSSessionsList/Get`,
`onRTMPConnsList/Get` and `onRTMPSConnsList/Get`,
`onSRTConnsList/Get`, `onWebRTCSessionsList/Get`.

The helper parses the query string, walks the keys, and replaces
values for any key whose name contains `token`, `password`, `key`,
or `secret` (case-insensitive substring match) with the literal
`redacted`. Other keys pass through unchanged. The keys themselves
remain visible so a reviewer can see that a sensitive parameter was
present without seeing what it was — defense-in-depth, not a
guarantee.

Unit tests cover empty input, non-sensitive passthrough, each of the
four trigger keywords individually, all four together, mixed
sensitive / non-sensitive, case-insensitive matching, substring
match (`access_token`, `apikey`), and an unparseable-fallback case.
Existing handler tests had query fixtures using `key=val` and
`token=abc` — those collided with the new redaction patterns, so
the fixtures were renamed to `q=val` and `p=abc` (non-trigger keys)
to keep the round-trip semantics of those tests unchanged.

OpenAPI spec gains a top-level `query` field redaction note in
`info.description`, alongside the `tenantId` convention.

### D6. Non-standard `Authorization: Bearer user:pass` removed

**Resolved 2026-04-26.** Closed by the D6 commit on `main`.

`internal/protocols/httpp/credentials.go` no longer interprets
`Authorization: Bearer user:pass` as colon-separated credentials.
Anything after `Bearer ` is now treated opaquely as a token, validated
downstream per the platform's chosen credential mechanism (ADR 0011
selected JWT/JWKS for the user-facing surface). Clients that previously
relied on the non-standard form must switch to HTTP Basic — same
primitive, standards-compliant.

OpenAPI spec changes:
- The `bearerUserPass` security scheme is removed from
  `components.securitySchemes`.
- Top-level `security` lists only `basicAuth` and `bearerJWT`.
- The `bearerJWT` description gains a note explaining that a
  colon-containing bearer is now opaque, with a back-reference to
  this entry.

The unit test `TestCredentials/user_and_pass_in_bearer` was renamed
to `TestCredentials/colon-separated_bearer_is_now_opaque_(D6)` and
flipped to assert the new behavior (the input becomes
`Token: "myuser:mypass"`, not `User`/`Pass`).

This closes step 1 of the three-step deprecation plan in the
original D6 entry. Steps 2 and 3 (server-side log warnings and final
removal coordinated with the chosen credential mechanism — now
resolved by ADR 0011) are now moot: the path is already gone.

### D4. `PathConf.source` userinfo leaked in cleartext on responses

**Resolved 2026-04-26 (response-side mitigation).** Closed by the D4
commit on `main`.

The fix adds `redactSourceURL` in `internal/api/redact.go` and applies
it in three handlers: `onConfigPathsList`, `onConfigPathsGet`, and
`onConfigPathDefaultsGet`. URLs of the form
`scheme://user:pass@host/path` are returned as
`scheme://redacted:redacted@host/path`; URLs without userinfo and
empty / unparseable strings pass through unchanged.

The recorder **still accepts** full credential-bearing source URLs in
PATCH / POST bodies — write-side parsing is unchanged. The full
canonical split (`Camera.source_url` + `Camera.credentials_ref`) is
the subject of ADR 0009 and remains a separate workstream; this fix
addresses only the response-side cleartext-leak risk.

OpenAPI spec `PathConf.source.description` updated to document the
asymmetric input/output behavior. Unit tests for the helper cover
empty input, no-scheme input, no-userinfo URL, with-userinfo URL,
userinfo-with-port, variant scheme (`udp+rtp`), and the
unparseable-fallback case.

### D1. No `tenant_id` anywhere on the API surface

**Resolved 2026-04-26.** Closed by the D1 commit on `main`.

The fix added `tenantId` to:

- `conf.Conf` (the recorder's bootstrap config struct), required by
  `Conf.Validate()` — the recorder will not start without it.
- `mediamtx.yml` — the bootstrap config file gains a `tenantId:`
  example with a comment about the ADR 0002 pairing path.
- Every detail-level API response type
  (`APIInfo`, `APIPath`, `APIRecording`, `APIHLSMuxer`,
  `APIHLSSession`, `APIRTSPConn`, `APIRTSPSession`, `APIRTMPConn`,
  `APISRTConn`, `APIWebRTCSession`).
- `conf.Path` (per-path configuration shape returned by
  `/v3/config/paths/get/*name`) — auto-flows into `OptionalPath`
  via the existing reflection-derived patch shape.
- The OpenAPI spec at `recorder/api/openapi.yaml`.

Handlers stamp `tenantId` on responses at the API boundary using a
small `tenantID()` helper in `internal/api/tenant.go`, which reads
the recorder's `Conf.TenantID` under the existing config mutex. The
producer packages (core, servers/{hls,rtsp,rtmp,srt,webrtc}) were
not modified — the field is filled at the API boundary.

Patch / add / replace bodies on `/v3/config/*` endpoints validate an
incoming `tenantId` (if present) against the recorder's bound tenant
via the same helper file's `readTenantScopedBody` shim; mismatches
return 403, omissions are accepted (the recorder uses its own
implicitly).

Test fixtures that loaded `Conf` outside the production path were
updated to inject a sentinel `tenantId`: `tempConf` in
`internal/api/api_test.go`, `createTempFile` and a new `TestMain` in
`internal/conf/conf_test.go`, and `newInstance` in
`internal/core/core_test.go`. The last is a one-line test-helper
edit outside the trio originally scoped, surfaced explicitly in the
commit message.

### D2. `/v3/config/paths/*` exposed `conf.Path` directly

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` (canonical types + translation layer) and
Phase 2 commit `78de5d5f` (handlers, escape hatch, deletion of old
endpoints).

The MediaMTX-lineage `/v3/config/paths/*` surface is gone. Camera
configuration now lives at `/v1/cameras` returning canonical
`defs.Camera` (in `internal/defs/camera.go`), with the conf↔canonical
translation in `internal/defs/camera_translate.go`. Recording rules
were carved out into a separate canonical `RecordingPolicy` entity
exposed at `/v1/recording-policies`. The `conf.Path` shape still
lives internally as the recorder's persistence layer, but is no
longer exposed at the API boundary; the handlers in
`internal/api/api_v1_cameras.go` translate at the edge.

The four `conf.Path` content categories that did not fit cleanly
into canonical `Camera` were carved out into the recorder-localized
escape hatch per ADR 0009 §D6: operational/global config under
`/v1/recorder/config`, camera-creation defaults (with recording-
policy fields explicitly stripped) under
`/v1/recorder/camera-defaults`, the ~30-field RPi-camera sub-shape
under `/v1/recorder/cameras/{id}/source-config`, and the per-camera
shell hooks under `/v1/recorder/cameras/{id}/hooks`. Wire shapes for
those four are documented in `recorder/api/openapi.yaml` and live in
`internal/api/escape_hatch_shapes.go`,
`internal/api/api_v1_recorder_camera_source_config.go`, and
`internal/api/api_v1_recorder_camera_hooks.go`.

There is no deprecation window — the `/v3` surface is removed
outright per ADR 0009 §D1. The legacy handlers and tests were
deleted in commit `78de5d5f`.

### D3. `/v3/paths/{list,get}` MediaMTX vocabulary in runtime view

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

The MediaMTX `Path` runtime aggregate is split per ADR 0009 §D5:
configuration lives on `Camera` (with the small `runtime` block per
§D3 of the ADR — `online`, `available`, `last_online_at`), and active
runtime sessions live on the new canonical `Stream` entity at
`/v1/streams`. The `Stream` entity (`internal/defs/stream.go`) folds
in 25 protocol-specific endpoints from the legacy /v3 surface — the
seven session/conn lists, the seven session/conn gets, the seven
session/conn kicks, plus the four RTSP/RTSPS conn endpoints — into
three canonical endpoints (`GET /v1/streams`, `GET /v1/streams/{id}`,
`DELETE /v1/streams/{id}`).

Per-protocol detail is preserved on the response in
`Stream.protocol_specific`, a discriminated union by `Stream.protocol`
covering RTSP/RTSPS, RTMP/RTMPS, SRT, WebRTC, and HLS variants
(`internal/defs/stream_protocol_specific.go`). The RTSP-only
conn-vs-session split is preserved in
`protocol_specific.transport_connections[]`. The unified handlers in
`internal/api/api_v1_streams.go` walk every protocol cluster, run the
Phase 1 translators, apply optional filters
(`protocol`, `camera_id`, `direction`, `state`), paginate, and redact
PII / Sensitive fields before responding.

`MediaMTX-vocabulary` enums (`PathSourceType` with its 15 values,
`PathReaderType` with its 10 values) are gone from the OpenAPI
spec; only canonical `StreamProtocol`, `StreamDirection`, and
`StreamState` remain.

### D7. String path-name identifiers replaced by UUIDs

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

Every `/v1` route keys on a canonical UUID per ADR 0009 §D4. For
on-disk paths that already exist (which key by string-name in the
recorder's persistence layer), a deterministic UUIDv5 in the OID
namespace is derived from the path-name, giving a stable id across
recorder restarts (see `cameraIDFromPathName` in
`internal/api/api_v1_camera_id.go`). The recorder maintains a
forward (uuid → name) and reverse (name → uuid) lookup that the
handlers use to round-trip between canonical and persistence
identifiers.

The same scheme is applied to `RecordingSegment.id` (UUIDv5 from
`(camera_id, segment_path)`), `Recording.id` (UUIDv5 from
`(camera_id, started_at)`), and `StorageVolume.id` (UUIDv5 from the
absolute mount path). All identifiers are stable across recorder
restarts as long as the underlying tuple does not change.

Limitation: per ADR 0009 §D4, UUID provisioning is recorder-issued
in the pre-MS phase. Once the Management Server pairs and starts
issuing identifiers authoritatively, the recorder must re-key its
in-memory tables to match; that handoff is tracked separately.

### D8. `RecordingSegment` 2-field stub replaced by canonical 17-field shape

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

The MediaMTX-lineage two-field `Recording` schema is gone. In its
place:

- `defs.RecordingSegment` (`internal/defs/recording_segment.go`)
  carries the full canonical 17 fields including the new
  `recording_id` link added by ADR 0009. The recorder-local on-disk
  `path` field is held internally but scrubbed from API responses
  (`scrubSegmentForResponse` in
  `internal/api/api_v1_recordings.go`).
- `defs.Recording` (`internal/defs/recording.go`) is a new canonical
  entity introduced inline by ADR 0009 — a continuous span of
  recorded footage on one camera, composed of one or more
  RecordingSegments. The list endpoint (`GET /v1/recordings`) omits
  the embedded segments array; the GET-by-id endpoint
  (`GET /v1/recordings/{id}`) includes it.
- `GET /v1/recordings/{id}/playback` returns a canonical
  `PlaybackHandle` (URL + token + expires_at).

The recorder synthesizes Recordings lazily on first
`/v1/recordings*` request by walking `recordstore` and grouping
contiguous segments by a 60-second gap heuristic
(`recordingGapThreshold`); the registry is in-memory and
re-synthesizes on recorder restart per ADR 0009 §D8 closure notes.

Limitations / Phase-2 follow-ups:

- The playback handle no longer carries a `token` field. ADR 0009
  §D5 originally specified `{ url, token, expires_at }`; ADR 0011
  established that the recorder is purely a token validator and does
  not issue tokens. Clients reuse the user JWT they already hold
  from Cloud/MS when fetching the URL — the recorder's playback
  `/get` endpoint authenticates via the existing `auth.Manager`.
  The wire shape is now `{ url, expires_at }`. Reconciled in ADR
  0009's 2026-04-27 in-place amendment (see its Revision history).
- `RecordingSegment.ended_at` is left zero pre-Phase-2-followup;
  `recordstore`'s public surface doesn't expose per-segment end
  timestamps, and using the next segment's `started_at` as a
  stand-in would collapse the gap-detection heuristic.
- `RecordingSegment.volume_id`, `policy_id`, `recording_server_id`,
  and `site_id` are emitted as empty strings pre-MS; storage volumes
  Phase 2D and policies Phase 2A wire them up, but the cross-tier
  pairing to MS-issued identifiers waits for ADR 0002.

### D9. `user` free-form string replaced by `user_id` UUID

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

The canonical `Stream` entity carries `user_id: ref<User>?`
(UUID-formatted) per ADR 0009 §"Stream amendments"; the legacy
free-form `user` login-string field is gone from the /v1 surface
along with its parent per-protocol session/conn endpoints (D3).
Stream translators (`internal/defs/stream_translate.go`) populate
`user_id` when an authenticated user is associated with the
session.

Limitation: pre-MS the recorder doesn't have a canonical `User`
catalog wired up yet — `user_id` is populated when present but the
upstream sources don't always have one to give. ADR 0011 specifies
the JWT `sub` claim as the canonical user UUID for JWT-authed
flows; cross-tier joins to identity unblock once the recorder is
emitting Streams whose user_id is sourced from the validated JWT
Principal. The wiring follow-up is small: thread the per-request
Principal through to the Stream translator at session-start.

### D10. `path` string replaced by `camera_id` UUID on streams

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

Every canonical `Stream` carries `camera_id: ref<Camera>` per
ADR 0009 §D2. The translators in
`internal/defs/stream_translate.go` map MediaMTX session/conn
path-name strings to canonical Camera UUIDs via the same
deterministic UUIDv5-from-path-name scheme used for
`Camera.id` (D7). Same approach for `RecordingSegment.camera_id`,
`Recording.camera_id`, and Event subject references.

The legacy `path` string field is gone from all /v1 response
shapes. The HLS muxer escape-hatch endpoint
(`/v1/recorder/hls-muxers/{id}`) keys on canonical Camera UUID and
internally resolves it back to the recorder-internal path-name to
call into the existing HLS server.

### D13. Restricted-classification upgrade path documented

**Resolved 2026-04-26.** Closed by the ADR 0009 implementation —
Phase 1 commit `9c7bac3e` and Phase 2 commit `78de5d5f`.

ADR 0009 lands the canonical `Camera` and `Site` references
(through `Camera.tenant_id` / `Camera.site_id`); per the inline
canonical model amendments in §"Canonical model amendments" the
recorder now models the Restricted-upgrade fields the canonical
data-classification rules call for:

- `Camera` carries `position` (Sensitive → Restricted at
  residential precision) per `domain-model.md`. The Phase 1
  `defs.Camera` shape does not yet expose `position` directly (the
  recorder doesn't compute camera position today), but the field
  has a documented home in canonical `Camera` and lands when the MS
  starts issuing it. The OpenAPI spec annotates `Camera.name` and
  `Camera.source_url` as Sensitive, which is the upgrade-eligible
  classification per `data-classification.md`.
- `Site.coordinates` and `Site.address` upgrade rules are now
  documented in `data-classification.md`; the recorder doesn't
  surface Site directly (Site is MS-owned), but the per-recorder
  `tenant_id` + `site_id` references land on every canonical
  entity the recorder emits.

Limitations / follow-ups:

- The full `Camera.position` field arrives at the recorder when MS
  pairing lands per ADR 0002; the recorder will translate it
  through unchanged. No additional code is needed in the recorder
  for the Restricted upgrade because the recorder is not the
  authoritative source for that data.
- The OpenAPI spec's `x-classification` annotations follow the
  conventions described in the spec's `info.description`:
  Operational is the default and stays unannotated; PII / Sensitive
  / Credential get explicit annotations. Restricted has no
  in-tree fields today; when one arrives the annotation set will
  extend.

### D14. Software-update v1 limitations (Wave 6, ADR 0014)

**Active 2026-05-06.** Wave 6 implements the firmware/software
update lifecycle per ADR 0014 with a deliberately bounded v1
surface. The full ADR is much larger; the implementation makes
pragmatic v1 cuts that are tracked here.

- **No Cloud channel.** ADR 0014 D4 lists Raikada Cloud, customer
  mirror, and signed offline bundles as the three distribution
  paths. The Cloud tier doesn't exist yet, so v1 supports only the
  customer-mirror polling loop and the offline-bundle import stub.
  The Cloud channel field is reserved on the manifest schema; UI
  exposure of it is deferred to the slice that lands the Cloud
  tier.

- **Beta channel is schema-only.** The four channels from D10
  (`stable`, `security`, `beta`, `pinned`) are all valid in the
  schema, but the Updates UI surfaces only `stable` + `security`
  toggles in the per-MS auto-apply policy editor. Beta channel
  switching UI is a future-slice item.

- **Offline-bundle import is a stub.** The
  `POST /v1/software-updates/manifests/import` endpoint accepts a
  single `SignedManifest` body (manifest + signature) and persists
  it. The full multi-artifact bundle parser per D12 is deferred;
  the endpoint returns `software_update.bundle_import.future_slice`
  if the operator passes a wrapped-bundle body shape.

- **A/B-slot rollback is simulated, not real.** ADR 0014 D8 names
  A/B slots as the preferred rollback implementation. v1 instead
  saves the previous binary at `<binary>.bak`, swaps the new
  binary into place atomically, and restores `<binary>.bak` if a
  post-restart health check fails within 5 minutes. This satisfies
  the D8 constraint ("an equivalent rollback path is allowed") but
  is OS-level rather than partition-level. Real A/B-slot support
  is a future-slice item, ideally lands when an appliance OS image
  shape is decided.

- **No OS-package updates.** v1 supports only the recorder Go
  binary swap. `.deb` / `.rpm` / `.msi` installers per D1's
  appliance-software scope are deferred. OQ2 leaves packaging
  format implementation-specific; v1 picks raw binary.

- **Auto-apply is opt-in.** Per D5, manual approval is the
  default. v1 ships the schema for auto-apply policy
  (`auto_apply_security`, `auto_apply_stable`) but no
  auto-apply scheduler — operators still drive approve and apply
  from the MS UI. The auto-apply scheduler is a future-slice item;
  the persistence shape is in place so the eventual scheduler
  doesn't need a migration.

- **Restart relies on a process supervisor.** When the recorder
  applies an update, it sends `SIGTERM` to itself and exits. The
  relaunch is the host's responsibility: production deployments
  use systemd / launchd / Docker `restart: always` / etc. Bare
  `./recorder` invocations without a supervisor will simply exit
  and not relaunch — documented limitation, applies only to
  developer setups.

- **Recorder SPA polls MS for available updates (closed Wave A2,
  recorder@4c587809).** The MS still pushes apply requests; the
  recorder remains the apply mechanism, not the approval surface
  (D6). What changed: the recorder now polls
  `GET /v1/recording-servers/{id}/software-updates/available` every
  ~30s while paired and surfaces the current pending update on
  `/v1/recorder/identity` (additive `pending_software_update` +
  `pending_software_update_polled_at`). The Settings page renders
  a "Software update available" badge linking the operator to the
  MS UI for approval. Pre-Wave-A2 the recorder had no view of MS
  update state until an apply landed; this closes that visibility
  gap without altering the approval-on-MS posture.

- **Health check is per-deployment.** OQ3 leaves the post-update
  health check shape implementation-specific. v1 ships the seam
  (`Applier.HealthCheck` callback), but does not yet supply a
  built-in default — the Core wiring leaves it nil today, which
  means the post-restart rollback flow only fires when a
  deployment-supplied check is wired in. A built-in
  `/v1/health`-pings-OK + `no-panic-in-last-5min` default is a
  future slice (deliberate to keep v1 conservative — false
  positives in the rollback path are worse than no rollback).

### D19. Per-segment historical RecordingPolicy state

**Resolved 2026-05-07.** Closed by Wave A3 (`recorder@84d2e49d`,
Change-Id `2026-05-07-segment-historical-policy`).

Wave 5 (`recorder@a38a63a1`) stamped `RecordingSegment.content_type`
from the *current* `RecordingPolicy.mode` at synthesis time. That
made a mid-policy change retroactively reclassify every segment ever
recorded under the old mode — fine for an operational rollup, wrong
as an audit-grade truth surface and for the per-content-type breakdown
on `/v1/storage-volumes/breakdown`.

Wave A3 closes the gap by writing a tiny JSON sidecar next to each
segment when it seals: the `policy_id` and `mode` in effect at write
time. The synthesizer prefers the sidecar when present and falls back
to the current-policy mode for pre-amendment segments. Segments
sealed before Wave A3 landed have no sidecar; the fallback keeps
them surfacing as continuous, matching today's behavior — no
historical reconstruction of segments written under a mode different
from the current one is possible (only segments sealed post-Wave-A3
carry truthful historical state).

Sidecars live at `<segment-dir>/.meta/<basename>.json` (parallel
`.meta/` subdirectory) rather than as `<segment>.meta.json` siblings
because `recordstore.FindSegments` runs the segment-path regex
unanchored against every file under the segment dir; a sibling
`.meta.json` matches the same regex as the `.mp4` and surfaces as a
phantom segment. The parallel subdirectory keeps the sidecar
adjacent on disk but invisible to that regex.

The cascading recording delete also removes the sidecar so meta
files don't outlive the segment they document.

### D20. Camera `display_name` is the rename surface; `name` is immutable

Added 2026-10-15 (console-polish slice). The canonical Camera has a
single `name`. On the recorder, `name` doubles as the stream path
(ADR 0009) and keys the on-disk recording directory
(`recordPath: .../%path/...`), so renaming it would orphan existing
footage from the timeline and break live URLs — `PATCH /v1/cameras/:id`
has always silently ignored `name`.

The consumer console needs a rename that owners can use safely, so
the store row's existing `display_name` column is now surfaced on the
wire: returned (when set) on camera GET/list, accepted via PATCH
(presence-gated; explicit `""` clears back to the path name). The
console shows `display_name || name` everywhere and uses `name`
exclusively for media URLs. Resolving this against the canonical model
(either canonicalizing `display_name` or making `name` label-only)
needs a platform ADR; until then this entry tracks the gap.

### D21. Same-origin media proxies `/hls/*`, `/playback/*` + session cookie

The console is served from the API listener, HTTPS by default. The
HLS (`:8888`) and playback (`:9996`) listeners are plain HTTP, so
browser fetches from the console either fail the TLS handshake
(same-scheme URL) or are blocked as mixed content (hardcoded
`http://`), and NAS deployments may publish only the API port. The
recorder therefore reverse-proxies both listeners through its own
origin (`media_proxy.go`, shipped on the v1.5.1–v1.5.6 hotfix line):

- `GET /hls/<path>/...` → HLS server (manifests + segments)
- `GET /playback/get?path&start&duration&format` → playback server

The proxies are AUTHENTICATED: login sets the recorder-local JWT as
an HttpOnly session cookie, middlewareAuth promotes cookie or
`?access_token=` to a bearer on these paths (video elements can't
send Authorization headers), and the proxy carries the query token
across the HLS cookieCheck redirect for Safari's native player.
Neither the cookie nor the proxy routes exist in the canonical model;
tracked here until an ADR either canonicalizes a media-proxy surface
or moves media delivery behind the API listener outright.

Console thumbnails use the pre-existing JWT-gated
`GET /v1/recorder/cameras/:id/snapshot` (`camera.live.view`), fetched
with the bearer token and rendered as a blob URL — no new snapshot
endpoint was added (console-polish slice, 2026-10-15). The same slice
fixed `GET /v1/recordings/:id/playback` to return the relative
`/playback/get?...` URL (it previously emitted `scheme://:9996/get`
with an empty hostname, unusable by any client).

### D22. Audit actor kind `ai` and the viewing actions

`AuditLogEntry.actor_kind` accepts `ai` (an AI operator; `actor_id`
is `<task>:<model>`, attribute `on_behalf_of` names the user or
`auto`), and the recorder emits `live.viewed`, `recording.viewed` and
`frames.accessed` for people and AI alike, folded into sessions.
Neither the actor kind nor the actions are in the canonical model or
ADR 0006 D7's action vocabulary. Decided in
[`adr/0001-extensions-ai-cases.md`](adr/0001-extensions-ai-cases.md)
§3 because the platform docs were not available; move there.

### D23. `/v1/audit/summary`, `/anomalies`, `/verify` and new `/v1/audit` filters

Three read-only endpoints under `audit.read` and three new filters
(`source_ip`, `resource_id`, `correlation_id`, plus `kind=prefix.*`).
Additive. The reply shapes are `defs.AuditSummary`,
`defs.AuditAnomalies`, `defs.AuditChainVerification`; they have no
canonical counterpart.

### D24. Disk-full cleanup and its settings

`storage_pressure_enabled`, `storage_pressure_min_free_gb`,
`storage_pressure_min_keep_hours` on `/v1/system/settings`, the
read-only `storage_pressure_last_*` keys, and the
`storage.pressure_cleanup` audit action. The canonical
`RecordingPolicy` describes retention by age only; removal for lack
of space is recorder behaviour the platform model does not describe.

### D25. The audit log on disk has an anchor file

ADR 0006 D6 left "compaction, then restart" open (a sealing record
was proposed). The recorder instead writes `audit-chain.log.anchor`
at each compaction, naming the hash the first surviving record links
to and the chain head. A reader of an exported chain cannot check
the dropped prefix either way; the anchor only lets the recorder tell
a compacted log from a truncated one.

### D26. `/v1/cameras/{id}/frames` and `/contact-sheet`

Decoded stills from recordings, under `recording.playback`, logged as
`frames.accessed`. Additive; the shapes are `defs.FrameSequence` and
`defs.ContactSheet` and have no canonical counterpart.

### D27. `/v1/extensions`

The registry of optional features, each with a switch, a settings
schema, requirements and status (`defs.Extension`). The platform model
has no such entity; settings there are flat keys. Additive, with audit
actions `extension.enabled`, `extension.disabled`,
`extension.configured`.

### D28. `/v1/ai/connections` and `/v1/ai/chat`

Provider connections (`defs.AIConnection`, key write-only) and the
assistant's streamed chat (`defs.AIChatEvent` over server-sent events).
Additive. New audit actions: `ai.connection.added`, `.replaced`,
`.removed`, `ai.session.started`, `.ended`, `ai.tool.called`; tool
calls carry actor kind `ai`. The assistant's settings are a
connection, a model and an effort. The recorder keeps no price,
cost or spending figure for AI calls (ADR 0001 decision 9).

A connection's `provider` is one of eight fixed choices, listed by
`GET /v1/ai/providers` (`defs.AIProviderPreset`): `anthropic`,
`openai`, `gemini`, `deepseek`, `openrouter`, `ollama`, `lmstudio`
and `other`. All but `anthropic` are spoken to with the OpenAI chat
completions protocol. The first five have a fixed address and need a
key; the last three take the address of a server (`base_url`) and
the key is optional. `AIConnection.default_model` is the model the
assistant uses on that connection until one is chosen; it is picked
when the connection is added, from the models the provider lists,
and the assistant's `model` setting has no default of its own. The
platform model has no provider list and no per-connection model.
Additive (ADR 0001 decision 13).

`AIConnectionCreate` needs only `provider`; `api_key` may be left out
where the provider says `key_optional`, and `key_last4` is then empty.
`base_url` is stored with a scheme and, for a server of the owner's
own, with `/v1` when no path was given. `local` is the recorder's own
judgement of the address (a private address, a name with no dot, or
one ending `.local`, `.lan`, `.home.arpa` or `.internal`). The
recorder uses one model for every call to a provider: the one chosen
on the AI assistant card (ADR 0001 decision 17). A second, smaller
model for scoring incidents used to be kept per connection, in the
database only (`ai_connections.triage_model`, migration 0037). It is
no longer read or written; the column is still in the table because
a released migration is not edited, and it was never on the wire.
Removing the connection the assistant uses clears the
assistant's `model` and `connection_id` settings and writes
`extension.configured`. The `ai_assistant` status can now be
`needs_setup` with a connection in place, when no model is known, and
`POST /v1/ai/chat` and `POST /v1/cases/{id}/chat` then answer 409.

### D29. Case and `/v1/cases`

`Case`, `CaseItem`, `CaseExport` and `CaseMessage` (`internal/defs/case.go`)
are recorder-local entities with no canonical counterpart; the
platform's Clip covers one camera. New permissions `case.read`,
`case.write`, `case.export`, `case.delete`, and audit actions
`case.created`, `.item_added`, `.item_removed`, `.exported`, `.closed`,
`.reopened`, `.deleted` and `ai.case.updated`. `DELETE
/v1/recordings/{id}` and `/v1/recording-segments/{id}` now answer 409
when a clip or case holds the footage. See ADR 0001 decision 7.

### D30. Auto investigations: `/v1/ai/incidents`, case review, case notifications

All additive and recorder-local; see ADR 0001 decisions 8 and 16.

- `AIIncident` (`internal/defs/auto_investigations.go`) and
  `GET /v1/ai/incidents` under `case.read`: the log of incidents the
  recorder scored. No canonical counterpart.
- What starts an incident, and so a call to the provider: a person,
  vehicle, doorbell, line_cross or tamper event that the assistant
  did not make itself (source `ai`), and an audit anomaly other than
  "a camera went offline". Plain motion and a camera going offline or
  coming back never do. A repeat (the same event type on the same
  camera less than 3 minutes after the last one, at most 10 minutes
  after the first) can join an incident being collected but starts
  none; a `doorbell` event is never a repeat. Both times are
  constants (`internal/elevate`). A repeat that starts no incident
  leaves no `AIIncident` row and no audit entry; the event itself is
  in the events table as always. The wire shape did not change.
- `Case` gains `origin`, `review`, `reviewed_by`, `reviewed_at`,
  `score` and `category`; `GET /v1/cases` gains the `review` filter;
  `POST /v1/cases/{id}/review` under `case.write`.
- New audit actions `ai.triage.scored`, `ai.case.opened`,
  `case.confirmed`, `case.dismissed`. The AI actor ids are
  `triage:<model>` and `investigation:<model>`, acting on behalf of
  `auto`.
- Notifications about a case: webhook schema `raikada.case.v1` with
  `X-Raikada-Event: case.needs_review`, sent to every enabled target
  without going through subscriptions. `case.needs_review` is the
  only type; the unused `case.alert` was removed. Rows of
  `/v1/notification-outbox` gain `kind` (`event` or `case`) and
  `case_id`. The platform's notification model covers events only.
- New system setting `external_url`, the address links in those
  notifications are built from.
- The `auto_investigations` extension has one setting, `notify`.

### D31. The assistant's camera tools, `camera.output`, and the guard audit actions

Recorder-local; see ADR 0001 decision 10. No route is added.

- The assistant gains tools that act on a camera: `look_live`,
  `move_camera`, `sound_siren`, `set_light`, and a fifth, `speak`
  (see D33 for it, its `talk` event with source `ai` and its audit
  action `ai.camera.spoke`). They run in chat, in a
  case, in an automatic investigation and after an urgent smart
  notification, with no setting to switch them off. The platform
  model has no notion of an AI operator that acts on a device.
- New permission `camera.output` (operator, administrator, owner):
  switching a camera's siren or light. ADR 0010 D2's permission list
  does not have it. Tokens issued before it resolve to viewer until
  the user signs in again, because a role is matched by its exact
  scope set.
- New audit actions, actor kind `ai`, resource kind `camera`:
  `ai.camera.moved`, `ai.camera.returned`, `ai.siren.sounded`,
  `ai.siren.stopped`, `ai.light.switched`. `ai.tool.called` gains the
  attributes `camera` and `result` (`ok`, `unsupported`, `failed`).
  `frames.accessed` gains the `source` value `ai_live`.
- What a camera can switch is recorder state (`camera_guard`,
  `camera_guard_actions`, migration 0036), probed over ONVIF relay
  outputs or the Amcrest/Dahua call. The canonical Camera and its
  capabilities do not describe sirens, lights or relay outputs.
- `POST /v1/cameras/{id}/ptz/move`, `/ptz/home` and
  `/ptz/presets/{token}/goto` also cancel a return the assistant had
  planned for that camera. A camera the assistant turns on its own
  gets a preset named "Raikada return".

### D32. Smart notifications: `/v1/ai/notification-decisions`, `raikada.notification.v1`

All additive and recorder-local; see ADR 0001 decisions 11 and 16.

- Extension `smart_notifications` (no settings). With it on, the
  notification of an event that reports more than motion is held
  until the assistant's model has decided to send it, combine it with
  others or not send it; with no decision in 15 seconds it goes out
  unchanged. The platform's notification model is subscription, then
  delivery, with nothing deciding in between.
- What is and is not sent to the provider for this: the event, its
  snapshot and the recent events that are more than motion, for every
  event type except `motion`, `camera_online` and `camera_offline`,
  and never for an event the assistant made itself (source `ai`).
  Notifications for those three types are not held and not shown to
  the model; they go out exactly as with the extension off, and the
  decision log has a `passed` row for each with no `model`.
  `bookmark` and `talk` events, which a person made in the client,
  are not sent to the provider either: their notifications go out as
  usual and they are not in the decision log.
- A repeat (the same event type on the same camera less than 3
  minutes after the last one, at most 10 minutes after the one the
  model decided about) is not sent to the provider either. It follows
  that decision: `suppress`, or `group` joined to that notification.
  A `doorbell` event is never a repeat. Both times are constants.
  The wire shape did not change: a `SmartDecision` without `model`
  is one the model was not asked about.
- `SmartDecision` and `SmartDecisionList`
  (`internal/defs/smart_notifications.go`) and
  `GET /v1/ai/notification-decisions` under `case.read`. No canonical
  counterpart.
- A new outgoing body, schema `raikada.notification.v1` with
  `X-Raikada-Event: notification.smart`: one message for one or more
  events, with a title and summary written by the model. Each event
  in it gains `label` and `thing` when the event has a label (D35).
  Ordinary event notifications (`raikada.event.v1`) are unchanged for
  an event without a label.
- A `motion` event that a later report upgrades (D35) is put to the
  model then, as the event it has become. The model's title, summary
  and urgency are stored on the event.
- Rows of `/v1/notification-outbox` gain the `kind` value `smart` and
  the `state` values `held`, `merged` and `suppressed`.
- New audit actions `ai.notification.suppressed`, `.grouped`, `.sent`
  and `.passed`, on resource kinds `event` and `smart_notification`;
  AI actor id `notifications:<model>`, acting on behalf of `auto`.
  The entry of a repeat has the actor id `notifications` (no model)
  and the attribute `repeat_of`, the id of the event it followed. An
  event not shown to the model by rule writes no audit entry.
- Tables `smart_notifications` and `smart_notification_decisions`
  (migration 0036).

### D33. Model library, local detection, the assistant's voice

All additive and recorder-local; see ADR 0001 decisions 10 and 14.

- `Model` and `ModelList` (`internal/defs/models.go`) and the routes
  `GET /v1/models`, `POST /v1/models/{id}/install` and
  `DELETE /v1/models/{id}` under the system settings permissions. A
  Model is an entry of the recorder's own library of downloads (a
  runtime, a detector, a voice). It is recorder-local and not a
  canonical entity: it has no tenant, no site and no id beyond its
  fixed name, and the list is compiled into the recorder.
- Extension `local_detection` (section `detection`, no settings).
  With it on the recorder follows all 80 things its detector knows
  and reports a person, a vehicle, an animal and five objects (a
  backpack, a handbag, a suitcase, a knife, a baseball bat) with
  source `local_detection`; the five have the new event type `object`
  (migration 0039) and the thing in the event's `label`. The other 56
  labels never raise an event; a moved one is noted on the footage
  record (ADR 0001 decision 18). `DetectedObject.kind` gains the value
  `object`. A report joins the event a camera already raised for the
  same occurrence instead of making a second one (D35). The payload
  of such a report is
  `LocalDetectionPayload`, made of `DetectedObject`
  (`internal/defs/detection.go`); `LocalDetections`, of the same
  objects, is what smart notifications are given with an event. The
  canonical event model has no detections, boxes or tracks.
- Snapshot kind `best` beside `full`, `thumb` and `audio`:
  `GET /v1/media/snapshots/{event_id}/best`, and `best_snapshot_url`
  on the event object the recorder serves. It is the best picture
  local detection got of the object the event is about, on any event
  local detection reported into. The event
  list's `source` filter takes `local_detection`.
- `talk` events with source `ai`: words the assistant said through a
  camera with its `speak` tool, with the payload
  `{by, actor, text, duration_ms, audio}`. Until now a `talk` event
  was always a person's.
- A fifth assistant tool that acts on a camera, `speak`, under the
  existing `camera.talk` permission. `list_cameras` gains the `can`
  value `speak`.
- New audit actions: `model.installed` and `model.removed` on
  resource kind `model` (actor a person, `system` / `recorder` for
  Local detection, or the AI actor for `speak`; attributes `model`,
  `version`, `source`, `sha256`, `bytes`, `for`, `error`), and
  `ai.camera.spoke` on resource kind `camera` (actor kind `ai`;
  attributes `text`, `chars`, `duration_ms`, `via`, `voice`,
  `audio_kept`, `event_id`, `on_behalf_of`, and `error` with outcome
  `failure`). The words spoken are in the log on purpose.
  `ai.tool.called` gains the `result` values `busy` and `setting_up`
  for `speak`.
- The design spec asked for detection to be "throttled when segment
  writes fall behind". That is not built: it needs a hook in the
  recording code, which this work may not change. Instead the
  detection worker is a separate process at low priority, uses at
  most half the processor threads (4 at most), and skips pictures
  when it cannot keep up; the camera reader never waits for it.
- Also against the spec, by the owner's decision: the library is four
  built-in entries with no browsing, upload or remote index;
  detection has no per-camera assignment, zones or thresholds; no
  spend or usage is shown anywhere.
- Left as it was: `internal/motion/local_detector.go`. Local motion
  does not drive recording; the worker's motion gate only decides
  when to run the detector.
- No migration: nothing of this is in the database. Models are files
  under `<identityDir>/models`.

### D34. Footage notes: `/v1/footage/search`, `retention_keep_interesting`

All additive and recorder-local; see ADR 0001 decisions 15 and 16.

- `FootageMatch`, `FootageCount`, `FootageMoment` and
  `FootageSearchResult` (`internal/defs/footage.go`) and the route
  `GET /v1/footage/search` under `recording.playback`. A FootageMatch
  is what the recorder noted about one `RecordingSegment`: movement,
  objects, events, moments and a written description. It refers to
  the segment by `segment_id`, the canonical entity's id, and does
  not redefine it or add fields to it; the segment's file path is
  not on the wire. The record behind it (`footage_segments`,
  `footage_minutes`, `footage_fts` in the recorder's database) is
  recorder-local and has no canonical counterpart. Whether the notes
  belong on the canonical `RecordingSegment`, or in an entity of
  their own, is a platform decision; the platform docs are not on
  this machine, so this is recorded here for when they are.
- System setting `retention_keep_interesting` (`true` or `false`) and
  the read-only `retention_tiers_last_run_at`,
  `retention_tiers_last_removed_segments` and
  `retention_tiers_last_freed_bytes`. With the switch on, footage
  classed `quiet` or `motion` is pruned before
  `RecordingPolicy.retention_duration` is up. The policy's retention
  stays the longest any footage is kept; the tiers only shorten it,
  by fixed fractions, for footage with nothing in it. The canonical
  `RecordingPolicy` has one retention and no tiers.
- New audit action `storage.tier_cleanup` on resource kind `system`
  (attributes `quiet_removed`, `motion_removed`, `bytes_freed`).
- AI task `footage`: `ai.session.started` / `ai.session.ended` with
  actor `footage:<model>` and attributes `camera`, `from`, `to`, and
  `frames.accessed` by the same actor with source
  `ai_footage_description`. The actions are the existing ones (D22,
  D28).
- What is and is not sent to the provider for descriptions: up to six
  frames of a segment classed `interesting` because local detection
  followed a moving person, vehicle or animal in it (or a bag, a
  knife or a bat: the labels that raise an event), or because an
  event other than `motion`, `camera_online` and `camera_offline`
  fell in it. Footage classed `motion`, `quiet` or `unknown` is never
  sent, and neither is a segment that is interesting only because the
  assistant spoke in it. Such a record has `description_state`
  `none`. The classes and retention are unchanged by this; search
  still returns motion-only footage, without a description.
- A new assistant tool that reads, `search_footage`, under
  `recording.playback`. It runs the same query as the route. What it
  hands the model is not the wire shape: times are in the recorder's
  time zone, counts are text ("person ×3"), the movement number is
  `movement_percent` and is left out when the stretch was not
  watched, and `described` is true or false. Its `ai.tool.called`
  entry carries `camera`, `from`, `to`, `kind`, `min_motion` and the
  first 80 characters of `words`.
- The audit anomaly `retention_changed_before_removal` now also
  counts a change of `retention_keep_interesting` as a retention
  change and `storage.tier_cleanup` as a removal. The anomaly kind
  and its shape are unchanged.
- `FootageCount.kind` and the `kind` query of the search take
  `object` beside `person`, `vehicle` and `animal`: any other thing
  local detection follows, such as a chair. Such a thing is on the
  record when it was moved and is found by its word (`q=chair`); it
  never makes footage `interesting` unless it is one that raises an
  event (ADR 0001 decision 18).
- Migration 0038 adds the three tables and the setting, off. Going
  down drops them and the four settings; no other table is touched.
- No Go module and no npm package was added.
- The design spec asked for search by CLIP embeddings and motion
  search in a region with heatmaps. Built instead, by the step's
  brief and the owner's rule of fewest settings: descriptions written
  by the assistant's model, searched with SQLite FTS5; no region
  search; no switch, limit or usage figure for descriptions.

### D35. One event per occurrence: the trail, `label`, the stream's `Change`

All additive on the wire and recorder-local; see ADR 0001 decisions
17, 18 and 19.

- **What an event is has changed.** The event object the recorder
  serves (`StoredEvent`, `GET /v1/events`) was one report: a camera's
  motion report, the detector's "person" and the assistant's
  judgement were separate. It is now one occurrence at one camera.
  Reports of `motion`, `person`, `vehicle`, `animal` and `object` at
  a camera join the event that is already there (each less than 3
  minutes after the last, 10 minutes at most; a named report turns a
  motion event into its own type only within 30 seconds of its
  start). The canonical Event is a single emitted fact that never
  changes; here an event's `type_id`, `source` and `payload` can
  change once (an upgrade from motion), and the fields below at any
  time. `id`, `occurred_at` and `received_at` never change. Whether
  the platform wants the occurrence or the single reports is a
  platform decision; the reports are all in `steps`.
- New fields on the event object, all optional: `label` (the specific
  thing, in the detector's word), `last_at`, `reports`, `steps`
  (`EventStep`: who said what, and when), `assistant`
  (`EventAssistant`: the assistant's title, summary, urgency or
  score) and `updated_at`. `EventStep` and `EventAssistant` are in
  `internal/defs/event_trail.go` and have no canonical counterpart.
  `GET /v1/events` takes `label`. Events stored by v1.17.3 or older
  are not merged and have none of these.
- New event type `object` (migration 0039), for a thing that is not a
  person, a vehicle or an animal. A custom type an operator already
  made with that id is left alone.
- `GET /v1/events/stream` is documented in the OpenAPI for the first
  time. It sends the recorder's in-memory event with the field names
  it always had (`ID`, `CameraID`, `TypeID`, ...), not the wire shape
  of `StoredEvent`; that mismatch is older than this change and is
  kept so existing readers go on working. It now also sends a message
  for each change of an event already sent, with `Change`
  (`upgraded`, `repeated`, `judged`; empty for a new event) and the
  same `ID`.
- The cloud outbox gets one row of kind `event` for a new event and
  one more when it is upgraded, carrying the event as it then is. A
  reader that keys on the event id must take the second as an update.
- Notifications: a target gets one message for an event. Two matching
  subscriptions of one target used to give two. While local detection
  is watching a camera, a plain motion notification from that camera
  waits up to 5 seconds (outbox state `held`) so that it can say what
  moved. The body `raikada.event.v1` gains `event.label` and
  `event.thing` when the event has a label; without one it is the
  same bytes as before.
- `AutoIncident.triage_model` stays on the wire as the record of
  which model scored an incident. It is now always the assistant's
  model. The AI actor id `triage:<model>` carries that model too.
- Migration 0039 adds six columns to `events` (`label`, `last_at`,
  `reports`, `steps_json`, `assistant_json`, `updated_at`), an index
  and the `object` type. Going down removes them, the `object` type
  when it is the recorder's own, and the events and subscriptions of
  that type. Nothing is backfilled.
- No new endpoint, setting, Go module or npm package.

### D36. The assistant's journal: recovery, compaction, helpers

All additive on the wire and recorder-local; see ADR 0001 decision 20.

- **The life of a `session_id` has changed.** A conversation of
  `POST /v1/ai/chat` used to live in memory and end on any error, on
  `steps`, when the request was stopped and on a restart. It is now
  written down on the recorder (text only) and survives all four: the
  next message with the same `session_id` continues it. It ends after
  two hours idle, when the user's role or the assistant's connection,
  model or effort changed, on a refusal, or when it cannot be
  rebuilt; 404 then, as before. `POST /v1/cases/{id}/chat` follows
  the same rule per case and user. Both gain a 500 answer for a
  stored conversation that could not be read from the database; the
  conversation is kept. (D39 changes this for `POST /v1/ai/chat`: a
  chat is kept until its user deletes it.)
- `AIChatEvent` gains the type `compacted` (older parts of the
  conversation were replaced by a summary; `message` says so) and the
  optional field `resumable` (the conversation is kept and the next
  message continues it; on every `session` event, on an `error` after
  which it was kept, and on `done` with `steps`). A recorder that
  does not send `resumable` behaves as before, and a client that
  ignores it only starts a new conversation where it need not.
- `CaseMessagePart` gains `note`: a line from the recorder between
  the parts of a saved answer. A part has exactly one of `text`,
  `tool`, `note`. A saved answer that a restart cut off carries the
  error "The assistant's answer was cut off before it finished. Ask
  it to continue." A saved answer's id is now the conversation id,
  a colon and the turn number, not a random UUID.
- New audit actions, all with actor kind `ai`:
  `ai.session.interrupted` (`reason`: `restart`, `stopped`, `failed`,
  `stuck`; `calls_unknown`, `calls_not_run`), `ai.session.resumed`
  (`reason`: `restart`, `retry`; in place of `ai.session.started`
  when an automatic investigation is carried on) and
  `ai.session.compacted` (`reason`: `size`, `pictures`, `too_long`;
  `messages`, `kept_messages`, `trimmed`). New attribute
  `after_restart` (`done`, `not_done`, `unknown`, `cut_off`) on
  `ai.tool.called`, and `after_restart: done` on an `ai.case.*` entry
  written when a cut-off call is found to have happened.
  `ai.session.ended` has four new reasons, given when a stored
  conversation is ended without a turn: `restart`, `stuck`,
  `abandoned` and `superseded`; and a conversation dropped because
  its connection changed now gets an `ai.session.ended` entry
  (`connection_changed`) where it used to get none. The
  `ai.tool.called` entry of a `delegate` call carries `label`,
  `helper`, `steps` and `frames`.
- New tool name `delegate` in `AIChatEvent.tool.name` and in
  `ai.tool.called`, and the new AI task `helper`: actor id
  `helper:<model>`, with `parent` (the asking session) and `label` on
  its `ai.session.started`. A helper is another run of the same
  model that can only look.
- Migration 0040 adds three tables, `ai_conversations`, `ai_messages`
  and `ai_tool_calls`. They hold working state: a conversation's text
  and tool calls while it lasts, deleted when it ends. No pictures
  and no keys; none of Claude's reasoning, but for an
  OpenAI-compatible server the reasoning text it wants sent back
  with a tool round. Nothing serves them over the API and they
  have no canonical counterpart; whether the platform wants a
  conversation entity at all is a platform decision. Going down drops
  them. Nothing is backfilled.
- No new endpoint, permission, setting, Go module or npm package.

### D37. The assistant's memory: `/v1/ai/memory`, `recognised` on events, the `face` model

All additive on the wire and recorder-local; see ADR 0001 decision 21.

- New routes under `/v1/ai/memory` (read with
  `system.settings.read`, write with `system.settings.write`, and in
  both cases only for the role administrator or owner: a role check
  beside the permission, which the permission model does not have
  anywhere else):
  `GET /v1/ai/memory`; `POST`, `PATCH` and `DELETE` for
  `notes`, `profiles` and `instructions`;
  `POST /v1/ai/memory/profiles/{id}/pictures` (the picture as the
  body, or JSON naming an event); `GET` and `DELETE`
  `/v1/ai/memory/pictures/{id}`. New shapes `AIMemory`, `AINote`,
  `AIProfile`, `AIProfilePicture`, `AIInstruction`, `AIFaceStatus`,
  `AIProfileDeleted`, and the request bodies `AINoteCreate`,
  `AINoteUpdate`, `AIProfileCreate`, `AIProfileUpdate`,
  `AIProfilePictureFromEvent`, `AIInstructionCreate` and
  `AIInstructionUpdate`. None has a canonical counterpart. A person
  profile with face pictures is personal data of somebody who is not
  a user of the system; whether the platform wants such an entity,
  and under which classification, is a platform decision.
- A profile picture's address is not signed, unlike an event's
  pictures: it needs a session. A face's embedding is never served
  by any route.
- `StoredEvent` gains `recognised` (`EventRecognition` with
  `EventFace` and `EventVehicle`), `face_snapshot_url` and
  `vehicle_snapshot_url`. `GET /v1/events` gains the query
  parameters `profile_id` and `plate`.
  `/v1/media/snapshots/{event_id}/{kind}` gains the kinds `face` and
  `vehicle`. `recognised` carries the names of people the owner put
  on file, and is served to everyone who may read events.
- `EventStep.by` gains `face_recognition`, and `EventStep.said` the
  values `face` and `vehicle`. An event has at most one step of each.
- The event stream's `Change` gains `recognised`, and its message
  the field `Recognised`. A client that does not know the value
  should treat it as a change to an event it already has, as with
  `judged`.
- `Model.kind` gains `face` and `Model.used_by` gains
  `face_recognition`. The `face` entry is one model made of two
  files: its `size_bytes` is their sum and its `sha256` the first
  file's.
- The cloud outbox row of an event is the whole event, so a row
  written when an event with a recognition is later upgraded carries
  `Recognised` (names and profile ids, no embedding). The canonical
  Event has no such field. Nothing consumes it; it is to be stripped
  or specified when the platform decides about person profiles.
- New audit actions, by actor kind `user` or `ai`:
  `memory.remembered`, `memory.updated`, `memory.forgotten`,
  `memory.picture.added`, `memory.picture.removed`,
  `memory.instruction.done`, `memory.consolidated`. New tool names
  in `AIChatEvent.tool.name` and `ai.tool.called`: `remember`,
  `update_memory`, `forget`, `recall`, `instruction_done`.
  `search_events` takes `who` and `plate`.
- Migration 0041 adds four tables (`ai_notes`, `ai_profiles`,
  `ai_profile_pictures`, `ai_instructions`) and three columns on
  `events` (`recognised_json`, `known`, `plate`). It has no trigger
  and no full-text table. Going down drops them; profile picture
  files under `<identity folder>/memory` are then left on disk.
  Nothing is backfilled: events from before have no recognition.

Where this differs from the design spec, by the owner's decisions:

- **No settings and no limits for any of it.** The spec gave memory,
  recognition and standing instructions their own switches,
  thresholds and caps as settings. There are none. Face recognition
  is on while the `face` model is installed; everything else runs
  while the assistant is on. Every threshold and cap is a constant.
- **No cost tracking.** Vehicle looks, instruction turns and the
  merging of learned notes call the model without any count, price
  or budget (ADR 0001 decision 9).
- **No approval before a standing instruction acts.** The spec had
  physical actions wait for a person. The owner approved the
  instruction when he wrote it, and only a person can write one
  (decision 10). What stands in for the approval is fixed in code:
  the recorder decides when an instruction is due and applies, a
  vehicle alone never sets off an instruction about a person, and
  the assistant on its own cannot add or change people, vehicles or
  instructions.
- **No separate plate model.** The spec named a local plate reader.
  Plates are read by the assistant's model, and the recorder accepts
  a plate only when the model says every character was clear.
- **A single model for all of it.** Vehicle looks, instruction turns
  and the merging of notes use the model chosen on the AI assistant
  card (decision 17). The only other models are the two local face
  files, which are not language models and are in the model library.
- No new permission, setting, Go module or npm package.

### D38. Conversations at the doorbell: `/v1/cameras/{id}/conversation`, `conversation` on events, the `speech` model

All additive on the wire and recorder-local; see ADR 0001 decision 22.

- New routes, all with `camera.talk`:
  `GET /v1/cameras/{id}/conversation` (`CameraConversation`:
  `available`, `reason`, `active`, `event_id`, `conversation`),
  `POST` (body `CameraConversationStart` with an optional `opening`
  of at most 300 characters; 201, or 409 with the plain sentence
  saying why not) and `DELETE` (204; ends it as `stopped`). None has
  a canonical counterpart.
- `StoredEvent` gains `conversation` (`EventConversation`: `state`
  `active` or `ended`; `started_by` `doorbell`, `assistant` or
  `operator`; `started_at`; `ended_at`; `ended`, one of `goodbye`,
  `silence`, `time`, `stopped`, `operator`, `restart`, `failed`;
  `model`; `lines`, each an `EventConversationLine` with `at`, `by`
  (`visitor`, `assistant` or `told_owner`) and `text`). It is absent
  when nobody was spoken with. It holds what a visitor said at the
  door, as text, and is served to everyone who may read events. The
  canonical Event has no such field; a transcript of a person who is
  not a user of the system is a platform question, like the names of
  D37.
- `EventStep.said` gains `conversation` (by `assistant`); an event
  has at most one such step.
- The event stream's `Change` gains `talked`, and its message the
  field `Conversation`. It is sent for every change of a
  conversation: its start, each line and its end. A client that does
  not know the value should treat it as a change to an event it
  already has, as with `judged` and `recognised`. It is not a report:
  nothing is triaged, decided or notified because of it.
- A conversation that no doorbell press started leaves one `talk`
  event with source `ai` and the payload `{by, actor, text,
  duration_ms: 0, audio: false, conversation: true}`; `by` is
  `assistant` or `operator`. Its sentences do not leave `talk`
  events of their own.
- `Model.kind` gains `speech` and `Model.used_by` gains
  `doorbell_conversation`. The new entry is `speech-en`: one model
  made of two downloads (speech to text, and voice activity).
  `onnxruntime`, `sherpa-tts` and `voice-en-us-ryan` are now also
  used by `doorbell_conversation`. `POST /v1/models/speech-en/install`
  also starts the install of those three when they are missing; the
  `model.installed` entries of those carry `for`:
  `doorbell_conversation`.
- Two new tool names. `talk_with {camera, opening}` is one of the
  assistant's tools that act on a camera (now six), needs
  `camera.talk`, and appears in `AIChatEvent.tool.name` and
  `ai.tool.called`. `tell_owner {text, urgency?}` belongs only to
  the voice at the door and appears only in `ai.tool.called`; its
  text is cut to 400 characters and it sends at most 3 times in one
  conversation.
- New audit actions: `ai.conversation.started` (`camera`, `event`,
  `started_by`, `model`, `listener`, `voice`),
  `ai.conversation.ended` (`camera`, `event`, `ended`, `seconds`,
  `visitor_turns`), `ai.owner.told` (`text`, `event`, `targets`),
  and `camera.conversation.ended` when a person ends one. The
  existing `ai.camera.spoke` is written for each reply, with the
  added attribute `conversation` (the event's id). `ai.session.*`
  entries of a conversation have the task `voice`. The words said to
  and by a visitor are in the audit log and on the event on purpose.
- A message from `tell_owner` is a notification of the existing
  schema `raikada.notification.v1` (`notification.smart`, D32), with
  the title "Message from <camera>", the assistant's words as the
  summary and the event when there is one. It goes to every enabled
  target, whatever its subscriptions. There is no new outbox kind
  and no new webhook event name.
- Migration 0042 adds two columns on `events` (`conversation_json`,
  `conversation_active`) and one partial index. Going down drops
  them. Nothing is backfilled. The assistant's journal gets a new
  conversation kind, `voice`, with no migration.

Where this differs from the design spec, by the owner's decisions:

- **Live spoken turns may use another model than the chosen one.**
  On an Anthropic connection they use `claude-haiku-5-5` at effort
  `low`: the owner's own exception to "one model for everything"
  (ADR 0001 decisions 17 and 22). It is the only one, and it is in
  one function.
- **Local speech, not a hosted voice, and not the model the spec
  named.** The owner asked for the local version first. The spec
  named Whisper; this uses Moonshine base with Silero VAD, because
  it takes sound of any length. Sound never leaves the recorder; only
  the words go to the owner's AI connection. A hosted voice would be
  a second implementation behind the same seam and is not built.
- **No settings and no limits as settings.** No switch per camera, no
  lengths, no choice of voice or greeting. Installing the speech
  model is the switch; every length and count is a constant.
- **No cost tracking.** Spoken turns call the model without any
  count, price or budget (ADR 0001 decision 9).
- **The voice at the door is not the guard.** Decision 10 lets the
  assistant do what a guard can. In a conversation it can only look
  through its own camera, tell the owner, mark an instruction done
  and, for a recognised person, recall. That is this step's rule: a
  stranger is talking to it.
- No new permission, setting, Go module or npm package. Two more
  downloads through the model library (Moonshine base and Silero
  VAD, the entry `speech-en`), each pinned by SHA-256; licences were
  not a reason for or against them (personal use).

### D39. The assistant's home: kept conversations, questions, approvals, profile trust and sightings

All additive on the wire and recorder-local; see ADR 0001 decision 23.
Five recorder-local entities are added. **None is a canonical
platform entity**, and none is sent to the platform: a kept
conversation, a question, a request for approval, the trust level of
a profile, and a sighting count.

- **Kept conversations.** A chat of `POST /v1/ai/chat` and the new
  inbox are a record kept until the owner deletes it, no longer
  working state (this changes D36 for these two kinds only). New
  routes, open to every signed-in user, each serving a person only
  their own chats held with their present role, and the inbox only
  to an administrator or the owner: `GET /v1/ai/conversations`
  (`AIConversationList` of `AIConversationSummary`), `GET`, `PATCH`
  (`AIConversationPatch`) and `DELETE /v1/ai/conversations/{id}`
  (`AIConversationDetail` with `AIChatItem` and `AIChatMessage`), and
  `GET /v1/ai/conversations/{id}/pictures/{pid}` (a JPEG, not
  signed). A conversation holds what a person typed, what the
  assistant answered, its tool calls and small copies of pictures of
  footage; it is in the recorder's database and its backups. The
  platform has no conversation entity.
- **The life of a `session_id` has changed again.** For a chat it no
  longer ends after two hours idle, on a changed connection, model or
  effort, or on a refusal: those only close it for the provider, and
  the next message continues it. It answers 404 only when deleted,
  when it is somebody else's, or while its user holds another role
  than the one it was opened with. `POST /v1/cases/{id}/chat` is as
  in D36.
- `AIChatRequest` gains `images` (up to four pictures, base64),
  `question_id` and `retry`; `message` is no longer required in every
  request. `AIChatEvent` gains the type `approval` and the field
  `approval`; `resumable` is now also sent on `done` with `refused`.
  `AIChatEvent.tool` gains `pictures` (ids of stored copies, on a
  conversation read back). New tool names in `AIChatEvent.tool.name`
  and `ai.tool.called`: `list_models`, `install_model`,
  `remove_model`, `merge_profiles`, and `ask_owner` (never in a
  chat).
- `AIChatMessage` gains `error`: on the newest turn of a conversation
  read back, why it failed (`ai_conversations.turn_error`, migration
  0046). Absent when a person stopped it.
- `AIProfilePicture.source` gains `footage` (ADR 0001 decision 25):
  a frame the assistant chose from recorded footage with the `frame`
  field of `remember` / `update_memory`.
- `AIApproval.action` gains `set_retention` (ADR 0001 decision 24):
  the assistant asks to keep a recording policy's footage for fewer
  days. `model.name` carries the whole question and `model.effects`
  what is deleted. New tool names: `get_camera_settings`,
  `set_camera_settings`, `get_retention`, `set_retention`.
- **Questions.** `AIQuestion` with `AIAbout`: something the
  assistant asked the owner while working on its own. `GET
  /v1/ai/inbox` (`AIInboxStatus`) and `POST
  /v1/ai/inbox/questions/{id}/dismiss`, both for the role
  administrator or owner. A question is answered through `POST
  /v1/ai/chat` with the inbox's `session_id` and `question_id`. A
  notice "The assistant has a question" goes to every enabled
  notification target as a `raikada.notification.v1` message (D32),
  whatever its subscriptions; there is no new outbox kind.
- **Requests for approval.** `AIApproval` with `AIApprovalModel`: a
  request by the assistant to install or remove an entry of the
  model library (D33). `GET /v1/ai/approvals/{id}`, `POST
  /v1/ai/approvals/{id}/approve` and `.../decline`; deciding needs
  `system.settings.write` and the role administrator or owner, and
  answers 410 for a request older than 24 hours. This is the only
  approval step the recorder has. A notice "The assistant asks for
  your approval" is sent the same way as a question's. The model
  library's own routes and audit entries are unchanged; a
  `model.installed` entry of an approved request has the approving
  user as its actor and `for: assistant`.
- **Profile trust and sightings.** `AIProfile` gains `trust`
  (`suggested` or `confirmed`), `seen_count`, `seen_days`,
  `first_seen_at`, `last_seen_at` and `last_seen_camera_id`. A
  suggested profile is one the recorder made by itself of a person or
  vehicle it saw; with its pictures, and with the face model the
  faces from them, it is personal data of somebody who is neither a
  user of the system nor somebody the owner enrolled. That goes
  beyond D37, where every profile was put there by a person. It is
  kept on the recorder only, at most 30 per kind, and forgotten when
  not seen again (14 days for one seen on one day, 90 days
  otherwise). New routes with the memory's guard (D37): `POST
  /v1/ai/memory/profiles/{id}/confirm`, `POST
  /v1/ai/memory/profiles/{id}/merge` (`AIProfileMerge`) and `POST
  /v1/ai/memory/pictures/{id}/move` (`AIPictureMove`).
- `EventRecognition` gains `person` (`EventPerson`: `match` `sure`,
  `likely`, `unsure` or `none`; `how` `face` or `look`; the profile,
  its name and trust; a description). `EventVehicle` gains `trust`.
  `EventStep.said` gains `person_look` (by `assistant`); an event has
  at most one. The working title of a suggested profile can now
  appear on an event, served to everyone who may read events. An
  `EventFace` never names a suggested profile, so `GET /v1/events`
  with `profile_id` finds a suggested profile only through `person`.
- New audit actions: `ai.conversation.deleted`; `ai.owner.asked`,
  `ai.owner.answered`, `ai.owner.question_closed`;
  `ai.approval.requested`, `ai.approval.approved`,
  `ai.approval.declined`, `ai.approval.expired`,
  `ai.approval.finished`; `memory.confirmed`, `memory.merged`,
  `memory.picture.moved`. For a kept conversation `ai.session.ended`
  now means "closed for the provider" (reasons `idle`, `restart`,
  `refused`, `error`, `connection_changed`, `model_changed`,
  `effort_changed`, `deleted`), and `ai.session.started` gains
  `reason: continued`. An answer's text is never in the audit log; a
  question's first 80 characters are.
- Migration 0043 adds four columns and one index on
  `ai_conversations` (`title`, `title_by`, `live`, `last_message_at`),
  the tables `ai_chat_pictures`, `ai_questions` and `ai_approvals`,
  and nine columns and one index on `ai_profiles`. Existing profiles
  become `confirmed`. Going down drops them. The assistant's journal
  gets a new conversation kind, `inbox`.

Where this differs from the design spec and from earlier decisions,
by the owner's decisions:

- **The assistant now writes profiles on its own, and keeps pictures
  of people it does not know.** ADR 0001 decision 21 forbade both.
  The owner reversed it; what the assistant makes is `suggested` and
  gives nobody any standing (decision 23 has the rules and where the
  code enforces them).
- **One tool of the assistant can lead to a changed setup.** The
  spec says no AI tool changes a setting. Installing or removing a
  model is the one exception, and only after an administrator's
  approval in the client.
- **The AI cards are shown on the Assistant page**, not on the
  Extensions page as the spec has it. The extensions and
  `/v1/extensions` are unchanged; the Models block stays on the
  Extensions page.
- **No settings and no limits as settings.** Every number of this
  step is a constant: how long things are kept, how many questions
  may wait, how long a request is open.
- **No cost tracking.** The person look, the titles and the inbox
  turns call the model without any count, price or budget (ADR 0001
  decision 9).
- No new permission, setting, Go module or npm package.
- **Alerts are a subset of events while the assistant reviews them.**
  `GET /v1/events?alerts=true` and `assistant.alert` are not in the
  spec. With auto investigations or smart notifications on, the
  Alerts page lists only critical events and those the assistant
  flagged; every event stays in Search (ADR 0001 decision 27).
