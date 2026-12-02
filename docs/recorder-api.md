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
