---
title: Remote Access — Design
date: 2026-12-04
status: Draft (cloud skeleton and recorder agent core implemented; see repo `Raikada/cloud` and `internal/remoteaccess`)
scope: Reaching a recorder from outside its LAN (consumer launch), with the account model shaped so integrators and enterprise fit later
related:
  - docs/superpowers/specs/2026-05-07-consumer-nvr-foundation-design.md (local users, RBAC, cloud-outbox seam)
  - Raikada client (`~/projects/raikada-client`): sans-I/O core, web shell performs all I/O
---

# Remote Access — Design

## Summary

A customer turns on remote access by pressing one button on the recorder
and typing a code into `app.raikada.com`. After that, they open
`app.raikada.com` anywhere, pick their site, and use the same console they
use at home: live view, playback, events, talkback, settings.

There are no per-site URLs, no port forwarding, no DNS, and no
certificates to manage. Video goes **peer to peer** between the viewer and
the recorder whenever the networks allow it, which is the normal case.
When they don't, it goes through a **TURN relay** as the fallback, and it
stays end-to-end encrypted either way.

How it works:

- The recorder keeps one **outbound WebSocket** to the Raikada cloud.
- The cloud only does accounts, pairing and **signalling** (passing
  WebRTC offers and answers between viewer and recorder).
- The viewer and recorder open one **WebRTC connection**. Every request
  the console makes runs over **WebRTC data channels** carrying ordinary
  HTTP requests to the recorder's existing `/v1` API, video included.
  The recorder API doesn't change, and the console only swaps its
  transport.
- The cloud runs entirely on **Cloudflare**: Workers, Durable Objects, D1,
  and Realtime TURN. The protocol is documented independently of
  Cloudflare so another implementation can speak it later.

## Goals

- **Setup takes under a minute and needs no networking knowledge.** One
  button on the recorder plus one code in the app. Nothing to open on the
  router.
- **Peer to peer by default, relay as fallback.** No video goes through
  Raikada infrastructure unless direct connectivity fails.
- **The same console and the same API, at home or away.** Remote access is
  a transport, not a second product. Anything the LAN console can do, the
  remote console can do.
- **End-to-end encryption.** Video and API traffic are encrypted between
  browser and recorder (DTLS). The TURN relay forwards ciphertext.
- **Offline-first is preserved.** A recorder with remote access turned on
  behaves exactly as before when the cloud is unreachable: LAN login,
  recording, events and the local console keep working.
- **No re-architecture for business customers later.** The account model
  (organisations → sites → recorders, memberships with roles), the
  protocol versioning, and a configurable cloud endpoint are in from day
  one, even though consumers only ever see one personal organisation.
- **Bounded relay cost.** Relayed sessions are measured, default to lower
  bitrates, and can be capped per organisation without breaking
  peer-to-peer use.
- **Paid, and profitable at a low price.** Remote access is a yearly
  subscription that covers its own costs, relay included (§10).

## Non-goals (deferred until a customer asks)

- White-labelling (integrator branding or custom domains on the app).
- Customers running the cloud themselves (self-hosted connect server).
- Data residency (region-pinned signalling or relay).
- Enterprise SSO (SAML/OIDC) and SCIM user provisioning.
- Integrator UI: multi-organisation dashboard, bulk claiming,
  time-limited technician access. The data model supports these (§5);
  the UI is not built.
- Push notifications to phones. The cloud connection can carry them
  later; that needs its own spec.
- Low-latency WebRTC media tracks for live view and talkback. Phase 5
  (§11) covers this as an optimisation; v1 carries live video the same
  way the LAN console does today (HLS).
- Native iOS/Android shells. The protocol is designed so they can use it
  (libwebrtc has data channels); building them is separate work.

### How each deferred item fits later without re-architecture

| Deferred item | What is already in place |
|---|---|
| Integrator dashboard, bulk claim, technician access | `orgs.parent_org_id`, `orgs.kind`, memberships at org and site level, `pairing_codes.kind` (§5) |
| Self-hosted connect server | Recorder endpoint is a setting (§8). The protocol (§6, §7) is specified without Cloudflare concepts. Tokens are verified against a JWKS URL, not a hard-coded key |
| SSO / SCIM | `account_credentials.type` is an open enum; recorder authorisation only reads roles from a signed token, whatever produced it |
| Data residency | Hubs are addressed by recorder ID; Durable Objects can be created with an EU jurisdiction. Nothing assumes one global location |
| White-label | The app reads branding from the org; no code path assumes `raikada.com` other than defaults |

## 1. Components

```
 ┌──────────── Raikada cloud (Cloudflare) ─────────────┐
 │  app.raikada.com     Worker static assets: console  │
 │  api.raikada.com     Worker: accounts, sites,       │
 │                      pairing, connect, TURN creds   │
 │                      D1: accounts/orgs/sites/...    │
 │  connect.raikada.com Durable Object per recorder:   │
 │                      "RecorderHub" (signalling)     │
 │  Realtime TURN       relay fallback (UDP/TCP/TLS)   │
 │  stun.cloudflare.com STUN                           │
 └─────▲───────────────────────▲───────────────────────┘
       │ HTTPS + signalling WS │ outbound WS (always open)
       │                       │
   Browser / app           Recorder  (internal/remoteaccess)
       │                       │
       └──── WebRTC (DTLS) ────┘   P2P normally, via TURN otherwise
             data channels = HTTP to /v1
```

| Component | Where | Responsibility |
|---|---|---|
| Console | `raikada-client` web shell, served at `app.raikada.com` (and still embedded on the recorder for LAN use) | Cloud login, site list, opening the remote connection, `TunnelTransport` |
| API Worker | `api.raikada.com` | Accounts, sessions, orgs, sites, memberships, pairing, issuing site-access tokens and ICE servers |
| D1 | Cloudflare | Cloud database (§5) |
| RecorderHub | Durable Object, one per recorder ID, at `connect.raikada.com` | Holds the recorder's WebSocket; passes signalling between viewers and that recorder; tracks presence |
| TURN | Cloudflare Realtime TURN | Relay fallback. Credentials minted per session by the API Worker |
| Remote-access agent | New recorder package `internal/remoteaccess` | Cloud WebSocket, pairing, pion WebRTC peer, tunnel dispatch into the `/v1` handler |

The recorder already has the building blocks: a persistent identity
(UUIDv7 + ECDSA P-256 key, `internal/identity`), JWT issuance and
validation (`internal/localauth`, `internal/auth`), roles (`internal/rbac`),
an audit chain (`internal/audit`), and pion/webrtc v4 (`go.mod`).

## 2. User flows

### 2.1 Turning on remote access (consumer)

1. The owner opens the console on the LAN: **Settings → Remote access →
   Turn on**. The same step appears as an optional last page of the
   first-run wizard.
2. The recorder calls `POST api.raikada.com/v1/pairing/codes`, signed with
   its identity key (§7.1). The cloud returns an 8-character code
   (Crockford base32, e.g. `K7QM-4XPD`), valid for 15 minutes.
3. The console shows the code and a QR code for
   `https://app.raikada.com/claim?code=K7QM4XPD`.
4. On a phone or computer, the owner signs in to (or creates) a Raikada
   account and confirms "Add this recorder to *Home*". The site name is
   editable and defaults to the recorder's name.
5. The cloud binds the recorder to a new site in the owner's personal
   organisation and tells the recorder through its WebSocket (`paired`).
6. The recorder links the claiming cloud account to the local user who
   pressed **Turn on**, so that person is the same user, with the same
   role, in both places (§4.3). The console shows **Remote access: On**,
   with the account email.

The code is never typed into the recorder; the recorder only shows it.
Anyone who can see the LAN console as an admin can turn remote access on.

### 2.2 Connecting from anywhere

1. The user opens `app.raikada.com` and signs in (or is already signed
   in).
2. Site list → **Home**. The console connects (§3). A small indicator
   shows the path: **Direct** (LAN), **Peer-to-peer**, or **Relayed**.
3. Everything works as on the LAN.

At home, the same flow connects directly over the LAN using WebRTC host
candidates, so `app.raikada.com` also works at home with no relay and no
internet round trip for video. The recorder's own LAN address keeps
working too, for use without the cloud.

### 2.3 Sharing with family

The owner invites an email address to the site with a role (viewer,
operator or admin). On accepting, the invitee gets a site membership in
the cloud. On their first connection, the recorder creates a linked local
user for them (§4.3). The owner can remove them in the cloud, or disable
them on the recorder; either one stops their access.

### 2.4 Turning off

- **On the recorder:** Settings → Remote access → **Turn off**. The
  recorder sends `unpair` (signed), closes the WebSocket, and clears its
  binding. The cloud marks the site's recorder as removed. Linked local
  users stay but can no longer connect remotely.
- **In the app:** Site → **Remove recorder**. The hub sends `unpaired`
  to the recorder, which clears its binding the same way.
- **Factory reset** (existing ADR 0015 lifecycle) also clears the
  binding.

## 3. Connection establishment

```
Browser                  API Worker        RecorderHub (DO)       Recorder
   │ POST /v1/sites/{id}/connect │                │                    │
   │────────────────────────────►│ check membership                    │
   │◄────────────────────────────│ {recorderId, siteAccessToken,       │
   │                             │  iceServers (STUN+TURN, 1 h TTL),   │
   │                             │  signalUrl}                         │
   │ WS signalUrl (+ cloud session)               │                    │
   │─────────────────────────────────────────────►│                    │
   │ offer {sid, sdp, siteAccessToken}            │ offer ────────────►│ verify token (§4.2)
   │                                              │                    │ create pion peer
   │                                              │◄──── answer {sdp,  │
   │◄─────────────────────────────────────────────│   fingerprintSig}  │
   │ candidates ◄────────────────────────────────►│◄──────────────────►│ (trickle ICE)
   │══════════════ ICE: host → srflx → relay ═════════════════════════│
   │ DTLS + SCTP up; data channel "ctl" open                           │
   │ POST /v1/auth/cloud-exchange {siteAccessToken} (over the tunnel)  │
   │◄──────────────────────────── recorder session token (normal JWT) │
   │ ... every other /v1 request over the tunnel ...                   │
```

Rules:

- **The browser makes the offer**; the recorder answers. The offer
  includes one data channel, `ctl`, so SCTP is negotiated up front.
- **The recorder verifies the site-access token before it answers.** An
  unauthorised viewer never receives the recorder's ICE candidates, so
  the recorder's public IP is not revealed to anyone without access.
- **Trickle ICE** in both directions through the hub, for fast setup.
- **ICE servers:** the browser gets `stun:stun.cloudflare.com:3478` plus
  TURN over UDP 3478, TCP 3478 and TLS 443. The recorder gets the same
  (§7.3) so that two restrictive networks can still meet through the
  relay.
- **Candidate order** is standard ICE: host (same LAN), then
  server-reflexive (hole-punched P2P), then relay.
- **Browser mDNS host candidates:** browsers hide their LAN IPs behind
  `*.local` names. The recorder's pion agent runs with mDNS query mode on,
  so LAN-direct still works.
- **Connection loss / network change** (Wi-Fi → cellular): the browser
  does an ICE restart through the same signalling path; failing that, it
  reconnects from scratch. Open requests fail and the core retries them as
  it already does for LAN failures.
- **Limits:** the recorder accepts up to 16 concurrent peer sessions by
  default (a setting); beyond that it answers `reject{reason:"busy"}`.
- **Timeouts:** the browser gives up on a connection attempt after 15 s
  and shows "Can't reach Home", with the recorder's last-seen time from
  the cloud.

## 4. Identity, trust and authorisation

### 4.1 Who trusts whom

| Party | Proves itself with | Trusted for |
|---|---|---|
| Recorder → cloud | Signature with its identity key (P-256), registered at pairing | Being the paired recorder for a site |
| Cloud → recorder | TLS to the configured endpoint + JWTs signed with keys from the cloud JWKS | Who may connect, and with what role |
| Viewer → cloud | Cloud account session (password or passkey) | Being an account with memberships |
| Viewer → recorder | Site-access token (from cloud), exchanged for a recorder session token | Calling `/v1` with a role |

The recorder stays the **enforcement point**. It checks every `/v1`
request with its existing RBAC middleware, whether the request arrived
over the LAN or over the tunnel.

### 4.2 Site-access token

A short-lived JWT minted by the API Worker for one connection attempt.

| Claim | Value |
|---|---|
| `iss` | The configured cloud issuer, e.g. `https://api.raikada.com` |
| `aud` | `recorder:<recorderId>` |
| `sub` | Cloud account ID |
| `role` | Effective role on this site: `owner`, `admin`, `operator`, `viewer` or `audit` (the recorder's existing `rbac.Role` values) |
| `email`, `name` | For display and audit |
| `jti` | Unique; the recorder rejects reuse |
| `exp` | 5 minutes |

Tokens are signed with **ES256**, and the JWKS carries P-256 keys. The
recorder refuses any other algorithm, and any token that expires more
than 15 minutes ahead. A token opens **one session**: it is spent when
the recorder reads the offer, even if the offer then fails. An ICE
restart re-sends the session's original token with the new offer; the
recorder accepts it only on that session, without checking expiry again.

The recorder verifies the token against the cloud JWKS. It fetches the
JWKS on connect, caches it on disk, and receives `jwks` updates through
the WebSocket on rotation. A cached JWKS means **a recorder can verify
tokens even if the API Worker has a brief outage**, as long as the
signalling path works.

### 4.3 Linked users on the recorder

Cloud accounts map to recorder local users so that roles, preferences,
audit entries and the existing UI all keep working unchanged.

- New columns on `local_users`: `cloud_account_id TEXT UNIQUE`,
  `cloud_linked_at TEXT`. A user created by linking gets an unusable
  `password_hash` (the column is `NOT NULL`), so they can't log in on the
  LAN with a password until one is set. The owner can set one so the
  person can also log in without the cloud.
- **Token exchange:** `POST /v1/auth/cloud-exchange` (only reachable over
  the tunnel) verifies the site-access token. It then finds or creates
  the linked user, sets their role to the token's role (unless locally
  overridden, below), and returns a normal recorder session token, the
  same JWT the LAN login returns. All other requests are then identical
  to LAN requests.
- **The recorder can always say no, even offline:** a linked user that
  is disabled locally (`is_active = 0`) is refused at exchange,
  whatever the cloud says. A local *role cap*
  (`cloud_role_cap`) can limit a linked user below the cloud role.
- **Pairing link:** at pairing, the claiming account links to the local
  user who started pairing (the owner). This is how the owner is the
  same person in both places.

### 4.4 DTLS fingerprint signing

The cloud relays the SDP, so a compromised signalling path could swap the
DTLS fingerprint and sit in the middle. To narrow that, the recorder
signs its answer's DTLS fingerprint with its identity key
(`fingerprintSig`), and the browser checks it against the recorder public
key the cloud registered at pairing. The signed string is
`raikada-fingerprint/1|<sid>|<fingerprint>`, where `<fingerprint>` is the
value of the answer's `a=fingerprint:` line (e.g. `sha-256 AB:CD:…`).
Signature encoding is in §7.1.

This protects against tampering in transit through the hub. It does not
protect against a fully compromised cloud, which could also lie about the
public key. That is the v1 trust level: consumers trust the Raikada cloud
to say who can connect. Out-of-band key verification for stricter
customers is a later addition, not a re-architecture.

### 4.5 Audit

- Recorder audit chain: new actions `remote.session_started`,
  `remote.session_ended` (with path type: direct / p2p / relay, and peer
  address), `remote.cloud_exchange`, `remote.paired`, `remote.unpaired`,
  `remote.user_linked`. Requests over the tunnel are audited as they are
  today, with the source recorded as `tunnel:<sessionId>` instead of a
  LAN IP.
- Cloud: an `audit_events` table for account and membership changes,
  pairing, and connect requests.

## 5. Cloud data model (D1)

The consumer UI exposes one personal organisation and a flat list of
sites. The schema is already the business shape.

```sql
accounts            (id, email UNIQUE, email_verified_at, display_name, created_at)
account_credentials (id, account_id, type,          -- 'password' | 'passkey' (later: 'oidc', ...)
                     secret_or_public_key, created_at, last_used_at)
cloud_sessions      (id, account_id, created_at, expires_at, user_agent, revoked_at)

orgs                (id, name, kind,                -- 'personal' | 'business' | 'integrator'
                     parent_org_id NULL,            -- integrator → customer orgs (unused in v1)
                     created_at)
org_members         (org_id, account_id, role,      -- 'owner' | 'admin' | 'member'
                     created_at)

sites               (id, org_id, name, timezone, created_at)
site_members        (site_id, account_id, role,     -- recorder rbac roles
                     invited_by, created_at)
invites             (id, site_id, email, role, token_hash, expires_at, accepted_at)

recorders           (id,                            -- recorder identity UUIDv7
                     site_id, public_key, paired_at, last_seen_at,
                     version, protocol_version, removed_at)
pairing_codes       (code_hash, kind,               -- 'display' (v1) | 'claim_token' (integrator bulk, later)
                     recorder_id, public_key, expires_at, claimed_by, claimed_at,
                     attempts)

subscriptions       (org_id, stripe_customer_id, stripe_subscription_id,
                     plan,                          -- 'remote_yearly' (later: per-site business plans)
                     status,                        -- mirrors Stripe: active | past_due | canceled ...
                     current_period_end, updated_at)
relay_usage         (org_id, day, sessions, relayed_sessions, relayed_bytes)
audit_events        (id, at, actor_account_id, org_id, site_id, action, detail_json)
```

**Effective role on a site** = the highest of:
- `site_members.role` for that account, or
- `owner` if the account is an org `owner` (and `admin` if an org
  `admin`) of the site's org, or of an ancestor org.

The ancestor rule is how integrators will work later: an integrator org
is the parent of each customer org, and integrator staff inherit access.
v1 creates no parent links, so the rule is dormant.

On signup every account gets one `personal` org. In v1, claiming a
recorder always creates a site in the claimer's personal org.

## 6. Tunnel protocol (data channels)

Version: `raikada-tunnel/1`. The browser and the recorder agree on it in
the signalling `offer`/`answer` (`protocols: ["raikada-tunnel/1"]`).

### 6.1 One data channel per request

Each HTTP request opens its own data channel, labelled `req`, ordered
and reliable. Using one channel per request gives multiplexing with no
head-of-line blocking between requests and makes cancellation trivial:
**closing the channel aborts the request**. The `ctl` channel stays open
for the life of the session (keepalive, stats, `bye`).

Messages on a `req` channel:

| # | Direction | Type | Content |
|---|---|---|---|
| 1 | → recorder | text | `{"m":"GET","p":"/v1/cameras","h":[["accept","application/json"],...]}` |
| 2… | → recorder | binary | Request body chunks (none for GET) |
| n | → recorder | text | `{"end":true}` |
| 1 | ← browser | text | `{"s":200,"h":[["content-type","application/json"],...]}` |
| 2… | ← browser | binary | Response body chunks, streamed as produced |
| n | ← browser | text | `{"end":true}` or `{"err":"..."}` |

- **Chunk size:** at most 16 KiB per message (safe across browser SCTP
  implementations).
- **Closing:** the viewer closes the channel once it has read the
  response's last message. The recorder closes it only if the viewer
  hasn't within 10 s. (Closing straight after sending can lose the
  tail of the response.)
- **Backpressure:** each side stops sending when the channel's
  `bufferedAmount` exceeds 1 MiB and resumes on `bufferedamountlow`
  (256 KiB). The recorder applies the same rule to its pion channel and
  slows its reading from the handler accordingly.
- **Streaming responses** (SSE `/v1/events/stream`, fMP4 playback windows,
  HLS segments) are plain streamed bodies; nothing special.
- **WebSocket upgrade** (talkback `/v1/cameras/{id}/talk/stream`): the
  request carries `["upgrade","websocket"]`. After a `101` header message,
  each data-channel message is one WebSocket message, text or binary as
  sent, until either side closes the channel.
- **Auth header:** requests carry `authorization: Bearer <recorder
  session token>` exactly as on the LAN. The `?access_token=` query
  workarounds for EventSource/WebSocket aren't needed on the tunnel but
  still work.

Messages on the `ctl` channel are JSON text: `{"t":"ping","n":…}` is
answered with `{"t":"pong","n":…}` (same `n`), and `{"t":"bye"}` ends the
session. Unknown values of `t` are ignored. Closing `ctl` ends the
session.

### 6.2 Recorder dispatch

The agent turns each `req` channel into an `*http.Request` and calls the
recorder's existing `/v1` `http.Handler` **in-process**: no loopback
socket and no TLS hop. Specifically:

- `RemoteAddr = "tunnel:<sessionId>"`, plus a request-context value
  marking it as a tunnel request (for audit and for
  `/v1/auth/cloud-exchange`, which only accepts tunnel requests).
- The `ResponseWriter` implements `http.Flusher` (for streaming).
- A WebSocket upgrade (talkback) is served on an in-memory connection
  (`net.Pipe`) by a throwaway `http.Server` around the same handler, so
  the handler upgrades exactly as on the LAN. The agent is the WebSocket
  client on the other end and copies messages between the socket and
  the data channel. Still no loopback socket and no TLS.
- Allowed prefixes are `/v1/`, `/hls/` and `/playback/`. The API handler
  already serves all three: `/hls/*` and `/playback/*` are its same-origin
  media proxies (`internal/api/api.go`), which is what the console uses
  for live view and recorded footage today. Anything else gets `404`.
  The embedded console isn't served over the tunnel, because
  `app.raikada.com` serves it.

The API needs no changes for the tunnel, other than the new
`/v1/auth/cloud-exchange` and `/v1/remote-access/*` endpoints (§8).

### 6.3 Client transport

The client core is already sans-I/O: the web shell performs every
request (`web/src/shell/backend.ts`). The shell gets a `Transport`
interface with two implementations:

- `LanTransport`: today's `fetch`, `EventSource` and `WebSocket`.
- `TunnelTransport`: the same three operations over data channels.
  `fetch(req)` returns a standard `Response` whose body is a
  `ReadableStream` fed by the channel. `eventStream(path)` parses SSE
  from a streamed body. `socket(path)` returns an object shaped like
  `WebSocket`.

The places that currently bypass `backend.ts` move onto it:

- `player.ts` (fMP4 playback windows) calls `transport.fetch`.
- `LiveVideo.tsx` gives hls.js a custom `loader` that calls
  `transport.fetch` for playlists and segments.
- `talk.ts` uses `transport.socket`.
- `store.tsx` uses `transport.eventStream`.

With that, the console code above the shell doesn't know or care which
transport it is on.

## 7. Recorder ↔ cloud control channel

### 7.1 Authentication

- Endpoint: `wss://connect.raikada.com/v1/recorder?recorder=<recorderId>`.
  The cloud returns the URL with a pairing code (`connectUrl`), and the
  recorder keeps it with its binding. The recorder ID in the query is
  how the cloud finds that recorder's hub; it proves nothing.
- On connect the hub sends `challenge{nonce}`. The recorder replies
  `hello{recorderId, protocol:1, version, ts, sig}`, where `ts` is Unix
  seconds and `sig` is an ECDSA P-256 signature over
  `nonce|recorderId|ts` with its identity key. The hub checks it against
  `recorders.public_key`.
- **Signature encoding** (here and for `fingerprintSig`): SHA-256, the
  two 32-byte integers `r` and `s` joined, base64url without padding.
  That is the form WebCrypto's `verify` takes, so the Worker and the
  browser need no ASN.1.
- An unpaired recorder holds a WebSocket only while it is showing a
  pairing code: the hub checks its `hello` against the key sent with the
  code, answers `pending`, and sends `welcome` the moment the code is
  claimed. Without a live code, an unpaired recorder is closed with
  code 4003.
- Pairing requests (`POST /v1/pairing/codes`) carry
  `{recorderId, publicKey, name, ts, sig}`. `publicKey` is SPKI DER in
  base64, `sig` signs `pairing|<recorderId>|<publicKey>|<ts>`, and that
  key is what gets registered at claim. The answer is
  `{code, expiresAt, claimUrl, connectUrl}`.
- Hub close codes: 4001 update required, 4003 not authenticated or not
  paired, 4004 replaced by a newer connection from the same recorder,
  4005 unpaired.

### 7.2 Messages (JSON, one per WebSocket frame)

Each frame is an object whose `type` is the name below; the other
fields sit beside it. `iceServers` entries have the browser's
`RTCIceServer` shape with `urls` always an array. `candidate` is an
`RTCIceCandidateInit`.

| From → to | Type | Purpose |
|---|---|---|
| hub → rec | `challenge` | Start authentication |
| rec → hub | `hello` | Authenticate (above) |
| hub → rec | `pending` | Hello accepted; waiting for the pairing code to be claimed |
| hub → rec | `welcome` | `{siteId, account, jwks, iceServers, settings}`. `account` is `{id, email, name}` of whoever claimed the recorder, sent every time so a recorder that missed `paired` still links its owner (§4.3) |
| hub → rec | `offer` | `{sid, sdp, siteAccessToken, protocols}` |
| rec → hub | `answer` | `{sid, sdp, fingerprintSig, protocols}` |
| both | `candidate` | `{sid, candidate}`; `{sid, done:true}` at end of gathering |
| rec → hub | `reject` | `{sid, reason}`: `unauthorized`, `busy`, `disabled`, `protocol` (no tunnel version in common) |
| both | `close` | `{sid}` |
| hub → rec | `jwks` | Rotated cloud keys |
| hub → rec | `ice` | Fresh TURN credentials (sent hourly) |
| hub → rec | `paired` / `unpaired` | Binding changes. `paired{siteId, account}` is followed at once by `welcome` |
| rec → hub | `unpair` | The owner turned remote access off on the recorder; the hub removes the recorder and closes with 4005 |
| rec → hub | `status` | `{version, cameraCount, online}` on change, at most once a minute |

Unknown message types are ignored on both sides (forward compatibility).
A `protocol` mismatch the hub can't serve gets a `close` with code 4001
and the minimum required version, which the recorder shows in
Settings → Remote access.

### 7.3 Keepalive, reconnection, presence

- WebSocket pings every 30 s. The hub answers them without waking the
  Durable Object (hibernation auto-response), so idle recorders cost
  almost nothing.
- Reconnect with exponential backoff and jitter, 1 s up to 60 s.
- The hub records `last_seen_at` in D1 on connect and disconnect only,
  not on every ping.
- The recorder applies `ice` messages to its own pion agent for new
  sessions. Existing sessions keep their allocations.

## 8. Recorder changes

| Area | Change |
|---|---|
| New package `internal/remoteaccess` | Control WebSocket client, pairing, pion peer per session, tunnel dispatch, ICE config, session registry, stats |
| Settings (DB, `system_settings`) | `remote_access.enabled` (bool, default off), `remote_access.endpoint` (default `https://api.raikada.com`; bootstrap YAML can override it, which is how a self-hosted or staging cloud is targeted later), `remote_access.max_sessions` (16) |
| Identity | Unchanged; reuses the existing ECDSA key |
| `local_users` migration | `cloud_account_id`, `cloud_linked_at`, `cloud_role_cap` |
| New endpoints | `GET/POST /v1/remote-access` (status, turn on/off), `POST /v1/remote-access/pairing-code`, `GET /v1/remote-access/sessions` (who is connected, path type; byte counts are not reported yet), `DELETE /v1/remote-access/sessions/{sid}`, `POST /v1/auth/cloud-exchange` (tunnel only) |
| RBAC | New permission `remote_access.manage` (owner, admin) |
| Audit | Actions listed in §4.5 |
| Console (LAN) | Settings → Remote access page: on/off, pairing code + QR, account, connected sessions with path type, disconnect |

The `cloudbridge` outbox stays as it is; it is the seam for pushing
events and health to the cloud, which this spec doesn't need. When push
notifications are built, the cloudbridge processor can deliver over this
same WebSocket.

## 9. Cloud implementation (Cloudflare)

| Piece | Product | Notes |
|---|---|---|
| `app.raikada.com` | Workers static assets | The same client build the recorder embeds, plus the cloud shell (sign-in, site list, connect) |
| `api.raikada.com` | Worker (TypeScript) | REST endpoints for accounts, sites, members, invites, pairing and connect |
| Database | D1 | Schema in §5 |
| Signalling | Durable Object `RecorderHub`, keyed by recorder ID | Holds one recorder socket and any number of viewer sockets; WebSocket Hibernation API |
| TURN | Cloudflare Realtime TURN | The API Worker mints credentials per connect (1 h TTL) through the TURN key API |
| STUN | `stun.cloudflare.com:3478` | |
| Email | External provider (e.g. Resend or Postmark) | Verification, invites, password reset |
| Rate limiting | Workers rate-limiting binding | Pairing-code claims, login, connect |
| Billing | Stripe Checkout + Customer Portal; a webhook Worker keeps `subscriptions` in sync | No card data touches Raikada |

API surface (v1, JSON):

```
POST   /v1/accounts                      sign up
POST   /v1/sessions                      sign in (password | passkey)
DELETE /v1/sessions/current              sign out
GET    /v1/me                            account, orgs
GET    /v1/sites                         sites I can reach, with online state
PATCH  /v1/sites/{id}                    rename
DELETE /v1/sites/{id}/recorder           remove recorder (unpairs it)
GET    /v1/sites/{id}/members            list
POST   /v1/sites/{id}/invites            invite by email + role
POST   /v1/invites/{token}/accept
DELETE /v1/sites/{id}/members/{acct}
POST   /v1/sites/{id}/connect            → {recorderId, siteAccessToken, iceServers, signalUrl}
POST   /v1/pairing/codes                 recorder-signed: get a display code
POST   /v1/pairing/claim                 user: {code, siteName}
GET    /.well-known/jwks.json            keys the recorder trusts
```

Signalling for viewers: `wss://connect.raikada.com/v1/recorders/{id}/signal`.
A browser can't set headers on a WebSocket, so the viewer offers the
subprotocols `raikada-signal.1, <siteAccessToken>` and the Worker checks
the token (signature, issuer, audience, expiry) before the socket
reaches the hub. The token is at most five minutes old and was issued
to a signed-in session, so the cloud session isn't sent again.

One socket is one session. The hub picks the `sid` and sends
`ready{sid, online}` first. The viewer then sends `offer{sdp, protocols}`,
`candidate{candidate}` / `candidate{done:true}` and `close`, without a
`sid` or token: the hub adds both before passing them to the recorder.
From the recorder the viewer gets `answer`, `candidate`, `reject` and
`close`; after `reject` or `close` the hub closes the socket. If the
recorder isn't connected, an offer is answered `reject{reason:"offline"}`.

`connect` also returns `recorderPublicKey` (to check `fingerprintSig`),
`signalProtocol`, `online` and `lastSeenAt`. `recorders` has an `online`
column the hub sets on connect and disconnect, so the site list doesn't
have to ask each hub.

Signed-in API requests send the cloud session as
`Authorization: Bearer <token>`.

## 10. Pricing and relay cost controls

### 10.1 Decision

- **Remote access is a paid subscription**, billed **yearly** through the
  web (Stripe). Everything on the LAN stays free and works without an
  account.
- **TURN is included.** Connections that need the relay are not refused.
  If peer to peer fails, the whole connection fails (the data channel
  carries everything, not only video), so refusing TURN would leave
  roughly 10–20% of connection attempts (mostly cellular, office and
  hotel networks) unable to reach the recorder at all, while saving only
  about $0.05 per user per month.
- **Proposed price: $10/year.** The floor that covers fees and hosting is
  about $5/year; the margin above that pays for support. Final price to
  be confirmed before launch.
- **Not sold inside iOS/Android apps** at launch, to avoid the 15–30%
  store fee; native apps sign in to an account that already has a
  subscription.

### 10.2 Cost basis (as of 2026-12; re-check before launch)

| Cost | Per user per month | Notes |
|---|---|---|
| Signalling (Durable Objects) + API (Workers, D1) | ≈ $0.01 | Hibernated WebSockets; keep-alive pings don't wake the object |
| TURN | ≈ $0.05 for a heavy viewer | ~30 min/day of sub-stream (~1 Mbps) ≈ 7 GB/month, ~15% relayed ≈ 1 GB at $0.05/GB. The first ~1 TB/month across all users is free |
| Stripe (2.9% + $0.30 per charge, ~0.7% billing) | ≈ $0.06 at $10/year | Yearly billing pays the $0.30 once, not 12 times |
| Fixed: Workers Paid, email provider, domain | ≈ $5–25/month total | Independent of user count |

At $10/year a user nets roughly $9 a year after fees and hosting, so a
few users cover the fixed costs. At $1/month the fees alone would take a
third of the revenue.

### 10.3 Entitlement

- `POST /v1/sites/{id}/connect` requires an **active subscription on the
  site's org**. Without one, it returns `402` with a link to subscribe,
  and the console says so. Nothing on the LAN, and nothing on the
  recorder, depends on payment state.
- The subscription belongs to the **org**, not the person, so invited
  family members connect under the owner's subscription. Business orgs
  can later be billed per site through the same table.
- A lapsed subscription stops new remote connections; open sessions run
  to their natural end. Pairing and memberships are kept, so renewing
  restores access with no setup.

### 10.4 Relay cost controls

- **Measure:** after connecting, the browser reads the selected candidate
  pair (`getStats`) and reports the path type and, at the end, bytes, to
  `POST /v1/sites/{id}/connect/stats`. These fill `relay_usage`, and the
  recorder logs the same in its sessions list.
- **Cheaper defaults when relayed:** when the path is relayed, the
  console switches multi-camera grids to sub-streams and shows main
  streams only for a single enlarged camera.
- **Caps:** a per-org monthly relayed allowance, proposed at **15 GB**
  (≈ $0.75, about one month of revenue at $10/year; a typical user relays
  around 1 GB). Over the cap, connect still returns STUN servers but no TURN
  credentials: peer-to-peer and LAN keep working, and a relay-only
  network sees "Remote access is limited this month".
- **No TURN on LAN:** host candidates win when the viewer is at home, so
  home viewing never touches the relay.

## 11. Delivery phases

| Phase | Scope | Done when |
|---|---|---|
| 1. Protocol + cloud skeleton | Worker, D1 schema, accounts (password + passkey), sites, pairing, RecorderHub, TURN credential minting, JWKS | A scripted recorder (Go test client) can pair and receive a relayed offer |
| 2. Recorder agent | `internal/remoteaccess`: control WS, pairing, pion peer, tunnel dispatch, cloud exchange, linked users, settings page, audit | A Go test viewer can run the full `/v1` smoke suite over the tunnel, P2P and with relay forced |
| 3. Client | Cloud shell (sign-in, site list, claim page), `TunnelTransport`, the four call sites in §6.3, path indicator | The console on `app.raikada.com` passes the same manual checklist as on the LAN, off-LAN on cellular |
| 4. Hardening + billing | ICE restart on network change, fingerprint verification, relay stats + caps, invites, rate limits, recorder session list, Stripe subscription + entitlement check (§10.3) | Relay share and connect-time metrics visible; caps enforced; connect requires an active subscription |
| 5. Optional: WebRTC media | Live view and talkback as WebRTC media tracks on the same peer connection (MediaMTX stream → pion track), keeping HLS-over-tunnel as fallback | Sub-second live view remotely |

## 12. Testing

- **Unit:** tunnel framing, backpressure, cancellation and the upgrade
  path, on both sides (Go and TypeScript); token verification
  (expired, wrong audience, replayed `jti`, rotated JWKS); effective-role
  calculation including the dormant ancestor rule.
- **Go integration:** an in-process viewer built on pion talks to a real
  recorder agent through a local signalling stub, running the `/v1`
  smoke tests over the tunnel. Run it three ways: host-only, STUN-only,
  and `iceTransportPolicy: relay` against a local coturn.
- **NAT matrix:** Docker networks with iptables NAT types (full cone,
  port-restricted, symmetric) on each side, to confirm which pairs go
  P2P and that every pair connects through the relay.
- **Browser:** Playwright against a staging cloud, with
  `iceTransportPolicy: "relay"` to force the fallback; covers live view,
  playback scrubbing, SSE events and talkback.
- **Offline-first regression:** with remote access on and the cloud
  unreachable, the existing LAN suites pass unchanged and nothing on the
  recording path blocks.

## 13. Open questions

1. **Price and trial:** confirm $10/year and the 15 GB relay cap
   (§10.1, §10.4), and decide whether there is a free trial (e.g. 30
   days) after pairing.
2. **Sign-in methods at launch:** email + password + passkeys, or add
   email magic links?
3. **Recorder minimum version policy:** `app.raikada.com` always serves
   the latest console, while recorders in the field update on their own
   schedule. Proposal: the console reads capabilities from
   `/v1/system/info` and hides features the recorder lacks; recorders more
   than N protocol versions behind are told to update. N to be decided.
4. **Pairing without the LAN console:** should the first-run wizard on a
   headless install print the pairing code to the logs or show it on an
   HDMI console, for recorders nobody opens a browser to?
5. **Live-view latency at launch:** remote live view has the same HLS
   latency as the LAN console today (a few seconds) until phase 5.
   Talkback isn't affected, because it's a WebSocket. Is HLS latency
   acceptable for launch?
