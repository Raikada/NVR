# Recorder API (Implementation Notes)

How the Recording Server exposes its public surface: the HTTP / gRPC /
streaming endpoints it serves, their authentication expectations, and
the local-implementation details that the platform-level contracts do
not cover.

> **Wire-format contracts are platform-wide.** Once API contracts are
> agreed and written, they will live under
> [`../../platform/docs/api-contracts/`](../../platform/docs/api-contracts/), not here.
> This document is for the recorder-specific implementation view —
> handler organization, request lifecycle, error mapping, etc.

For platform-level context on which surfaces the recorder exposes and
to whom, see
[`../../platform/docs/service-boundaries.md`](../../platform/docs/service-boundaries.md)
§3 and [`../../platform/docs/authentication-flows.md`](../../platform/docs/authentication-flows.md).

---

## Authoritative spec

The HTTP API surface is described authoritatively by the OpenAPI 3.0
document at [`../api/openapi.yaml`](../api/openapi.yaml). Every
endpoint, request/response shape, and security scheme the recorder
exposes today lives there, with `x-classification` annotations on
PII and Sensitive fields and pointers at
[`canonical-divergences.md`](canonical-divergences.md) for every
place the implementation diverges from the canonical domain model.
This document is the recorder-side overview; the spec is the contract.

## Status

> **Scaffold.** This document is a placeholder for the recorder-side
> implementation view of the API — handler organization, request
> lifecycle, error mapping, performance notes. The wire-shape
> contract lives in [`../api/openapi.yaml`](../api/openapi.yaml) and
> is already populated; cross-tier contracts will land under
> `../../platform/docs/api-contracts/` as they are agreed.

## Hard rules

- **Do not change a public surface without updating the corresponding
  platform doc** (canonical entity, service boundary, or API contract).
  See [`../AGENTS.md`](../AGENTS.md) §3.
- The recorder validates inbound tokens locally against cached issuer
  material. It does not call Cloud or the MS per request. See
  [`../../platform/docs/adr/0002-trust-pairing-authentication.md`](../../platform/docs/adr/0002-trust-pairing-authentication.md)
  OQ10 required property 1.
- Endpoints default to authenticated access. Anonymous access is opt-in
  per path, never the default.
- Recorder-local paths (e.g. `path` on `RecordingSegment`) **must
  never** appear in client-facing responses.

## Topics planned for this document

- Surface map: which endpoints exist, who calls them (MS / web /
  Flutter / broker), and which canonical entities they expose.
- Auth integration: how token validation hooks into request handlers,
  and how cached issuer material is refreshed.
- Error mapping: how internal errors translate to HTTP / gRPC status
  codes consistently across handlers.
- Streaming endpoints: live and playback delivery (RTSP, RTMP, WebRTC,
  HLS, SRT) and how they interact with the auth layer.
- Pagination, filtering, sorting: conventions where they apply.
- Versioning: how non-additive contract changes are rolled out
  (header, path, or content negotiation — TBD with the platform API
  contracts).

## Two-way audio (talk)

Speaking through a camera's loudspeaker. Implemented in
`internal/api/api_v1_talk.go`, on top of the camera drivers in
`internal/camvendor` (see `recorder-architecture.md`, "Camera drivers"). Not yet in
`api/openapi.yaml` (none of the `/v1/cameras/:id/…` client endpoints
are) and not yet in the platform docs.

| Endpoint | Permission | What |
|---|---|---|
| `GET /v1/cameras/:id/talk` | `camera.talk` | `{camera_id, supported, codec?, sample_rate?, via?, detail?}`. Asks the camera's drivers in order whether it can be talked to. `via` is the driver that can (`amcrest`, `onvif`); `detail` says, per driver tried, why not. The answer is remembered (10 min yes, 2 min no); a camera that could not be asked is not remembered. |
| `GET /v1/cameras/:id/talk/stream` | `camera.talk` | WebSocket carrying the operator's voice. |

`camera.talk` is granted to the admin and operator roles.

**Stream protocol.** A browser cannot set headers on a WebSocket, so
this route, like `/v1/events/stream`, also accepts the bearer token as
`?access_token=`. After the upgrade:

- server → `{"type":"ready","codec":"PCMA","sample_rate":8000}`
- client → binary frames of signed 16-bit little-endian mono PCM at
  `sample_rate`
- server → `{"type":"error","message":"…"}` or
  `{"type":"ended","reason":"time_limit"}` before closing

A camera that cannot be talked to gets `409` before the upgrade. One
talker per camera (a second gets `409`). A talk ends after 15 s
without audio and after 5 minutes at most. Error messages never contain
the camera's address or credentials.

**How the audio reaches the camera.** Through the first of the
camera's drivers that says it can, held only while someone is talking:

- `amcrest` (cameras that report, or are found to be, Amcrest or
  Dahua): the camera's RTSP back channel when it offers one (see
  `onvif` below), because that plays audio as it arrives. If the back
  channel could not be asked about, that is the error; nothing else is
  tried. Only a camera without a back channel gets the HTTP request:
  one long `POST /cgi-bin/audio.cgi?action=postAudio&httptype=singlepart&channel=1`
  to the camera's web service with digest auth. Its body follows the
  camera's own audio encoding when that is G.711 A-law or mu-law (8 or
  16 kHz); otherwise G.711 A-law at 8 kHz is sent and `detail` names
  the setting to change if nothing is heard. Whether the camera has a
  loudspeaker is read from `devAudioOutput.cgi?action=getCollect`, else
  `AudioOutputVolume`. An AD410 doorbell was found to play an HTTP
  audio request only once the whole request had arrived, so the
  open-ended request stays silent on it; it is talked to over its back
  channel.
- `onvif` (every camera, tried last): a separate RTSP session to the
  camera's stream URL with `Require: www.onvif.org/ver20/backchannel`,
  set up for the back channel only. G.711 A-law or mu-law mono. Only
  the back channel's G.711 is read from the camera's description, so
  other codecs a camera lists there cannot make the talk fail. When
  the RTSP exchange fails, `detail` carries the cause for each address
  tried, with the camera's credentials struck out.

The session that ingests and records the camera is not involved.

**What a talk leaves behind.**

- An event of type `talk` on the camera (`source: "user"`), with
  `payload: {user_id, duration_ms, audio}`. Retention is per type like
  any other event (seeded at 90 days). Talks under 300 ms leave nothing.
- An audit entry, action `camera.talk`, naming the driver used.
- When the system setting `talk_record_audio` is `"true"` (default
  `"false"`): the operator's audio as a WAV file beside the event's
  snapshots, `<snapshot root>/<camera name>/<date>/<event id>-talk.wav`,
  recorded as an `event_snapshots` row of kind `audio`. The event then
  carries `audio_url` (signed, `/v1/media/snapshots/:event_id/audio`),
  and the file is removed with the event when it expires.

Only the operator's side is kept. What the camera's microphone heard is
in the camera's footage, if the camera is recording; talking does not
start a recording on a camera whose policy is off.

## Remote access

Reaching the recorder from outside its network through the Raikada
cloud. The design, the wire protocol and the cloud's side are in
`docs/superpowers/specs/2026-12-04-remote-access-design.md`; this is
what the recorder serves. Implemented in `internal/remoteaccess`
(agent, tunnel, service) and `internal/api/api_v1_remote_access.go`.
Not yet in `api/openapi.yaml`.

| Endpoint | Permission | What |
|---|---|---|
| `GET /v1/remote-access` | `remote_access.manage` | The status below. |
| `POST /v1/remote-access` | `remote_access.manage` | Body `{"enabled": true}` or `{"enabled": false}`, and/or `{"notifications": true}` or `{"notifications": false}`. Returns the status. |
| `POST /v1/remote-access/pairing-code` | `remote_access.manage` | A fresh pairing code, for when the one on screen has run out. `409` once paired. Returns the status. |
| `GET /v1/remote-access/sessions` | `remote_access.manage` | `{items: [{id, account_id, email, name, role, started_at, path, peer_addr}]}`: who is connected now. `path` is `direct` (same network), `p2p` or `relay`. |
| `DELETE /v1/remote-access/sessions/:sid` | `remote_access.manage` | Disconnects one viewer. `204`, or `404`. |
| `POST /v1/auth/cloud-exchange` | none (see below) | Trades a viewer's cloud token for a recorder session. Tunnel only. |

`remote_access.manage` is granted to the owner and admin roles.

**Status.**

```json
{
  "enabled": true,
  "state": "pairing",
  "endpoint": "https://api.raikada.com",
  "site_id": "",
  "account": {"id": "…", "email": "…", "name": "…"},
  "paired_at": "…",
  "pairing": {"code": "K7QM-4XPD", "expiresAt": "…", "claimUrl": "…", "connectUrl": "…"},
  "last_error": "",
  "min_version": "",
  "max_sessions": 16,
  "sessions": 0,
  "notifications": true
}
```

`state` is `off`, `pairing` (on, waiting for a code to be claimed),
`connecting`, `connected`, or `update_required` (the cloud refuses this
recorder version; `min_version` is the oldest it accepts). `account`,
`site_id` and `paired_at` are present once paired; `pairing` only while
a code is live. `claimUrl` is what the QR code holds.

**Notifications on phones and browsers.** While the recorder is paired
and `notifications` is true, the recorder keeps one notification target
of kind `cloud` ("Phones and browsers"), subscribed to every event. It
is listed, tested, disabled and deleted with the other targets
(`/v1/notification-targets`) but cannot be created there; deleting it
sets `notifications` to false. What is queued for it goes over the
cloud connection as a few words (title, summary, camera name, time, and
where in the console to open) and the cloud pushes it to everyone who
can open the site and has turned notifications on. Pictures and video
are never sent. Plain motion is not sent to it: an event reaches the
cloud once it is more than motion, and with the assistant deciding
notifications, only what the assistant sends does.

**Turning on.** If the recorder is not paired, the recorder asks the
cloud for a pairing code (signed with its identity key) and holds a
connection open so it hears the moment the code is claimed. A cloud that
cannot be reached or refuses is a `502`. The code lives in memory: after
a restart, or once it has run out, `state` is still `pairing` with no
`pairing`, and the page asks for a new one. When the code is claimed,
the claiming cloud account is linked to the local user who turned
remote access on, so the owner is one user in both places.

**Turning off** unpairs: the recorder tells the cloud it is leaving its
site, disconnects every viewer and forgets the pairing. If the cloud
cannot be reached at that moment the recorder still turns off; the site
then lists the recorder until it is removed in the app or paired again.
Removing the recorder in the app does the same from the other side:
remote access goes off and `last_error` says why. Linked users are kept
either way.

**Requests over the tunnel** are served by calling the API's own router
in the recorder's process, so authentication, permissions and audit are
exactly those of a LAN request. Only `/v1/`, `/hls/` and `/playback/`
are served; the console's own files are not. `RemoteAddr` is
`tunnel:<session id>`, and the request context says which session it
came through (`remoteaccess.TunnelFromContext`).

**Cloud exchange.** `POST /v1/auth/cloud-exchange` with
`{"siteAccessToken": "…"}` returns what `POST /v1/auth/login` returns.
It is on the pre-auth list because the token in its body is the
credential, but it answers `404` to any request that did not arrive over
the tunnel. The agent has already verified the token when it accepted
the session (signature against the cloud's keys, issuer, audience,
expiry, single use); the exchange requires the body to carry that same
token, and a session exchanges it once (`403` otherwise). The session it
returns is renewed with `POST /v1/auth/refresh` like any other.

**Linked users.** A cloud account maps to one row of `local_users`
(`cloud_account_id`, `cloud_linked_at`). The first exchange for an
account that is not linked creates the user: username is the account's
email (with a suffix if that name is taken; an existing user is never
taken over by name), and the password hash is a value no password
matches, so the user can sign in on the LAN only after an administrator
sets a password. At each exchange the user's role is set to the role in
the token, with two limits the recorder keeps for itself:

- `cloud_role_cap`, when set, is the highest role the user gets through
  the cloud. There is no endpoint or page for it yet; it is a column.
- A user disabled here (`is_active = 0`) is refused both when the
  session is offered and at exchange, whatever the cloud says.

A user with the legacy `is_admin` flag (the bootstrap administrator)
always carries every permission, so an exchange that would give them
less than admin is refused instead of quietly granting more.

**Settings** (`system_settings`): `remote_access.enabled`,
`remote_access.endpoint` (unset means `https://api.raikada.com`),
`remote_access.max_sessions` (unset means 16), and the pairing the
service keeps for itself: `remote_access.connect_url`, `.site_id`,
`.account_id`, `.account_email`, `.account_name`, `.paired_at`,
`.started_by`. The cloud's token keys are cached in
`<identity dir>/remote-access/jwks.json`.

**Audit.** `remote.paired`, `remote.unpaired` (`by`: `recorder` or
`cloud`), `remote.user_linked` (`how`: `pairing` or
`first_connection`), `remote.session_started`, `remote.session_ended`
(with `path`, the viewer's address and the duration), and
`remote.cloud_exchange` (success or denied, with the reason).

**Lifetime.** The service belongs to the API listener: it starts when
the API does and stops with it, so a configuration change that restarts
the API listener disconnects remote viewers, who reconnect.
