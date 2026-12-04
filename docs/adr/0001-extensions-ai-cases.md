# 0001. Extensions, the AI operator, viewing audit and case files

- Status: accepted (recorder-local; see "Why this is here")
- Date: 2026-12-02
- Source: design spec "Raikada NVR: Extensions, AI copilot and investigations" (2026-12-02)

## Why this is here

AGENTS.md §1–§3 put changes to canonical entities, the audit model and
public API shapes in the platform workspace (`../platform/docs`) first.
That workspace is not on the machine this work is done on, and the
recorder is, for now, run by one person for personal use. So the
decisions are recorded here, next to the code, and each one that
belongs in the platform docs is listed in
[`../canonical-divergences.md`](../canonical-divergences.md) (D22–D37)
so it can be moved when the platform docs are available. Nothing in
this ADR renames or removes an existing shape.

## Decisions

### 1. Disk-full cleanup (done)

When a recording volume has less free space than a reserve, the
recorder removes the oldest footage on that volume, across cameras,
until there is room again. The reserve is the larger of
`storage_pressure_min_free_gb` (default 10) and two hours of writing
at the measured rate. It never removes a segment being written, a
segment a clip or case holds, or footage newer than
`storage_pressure_min_keep_hours` (default 1). It is on by default
(`storage_pressure_enabled`) because its purpose is that recording
does not stop; it is core behaviour, not an extension.

- Code: `internal/retention/pressure.go`, wired in
  `internal/core/foundation_wiring.go` (`newPressureSweeper`).
- Each cleanup writes a `storage.pressure_cleanup` audit entry and the
  `storage_pressure_last_*` system settings the client shows.
- Every path that deletes segments now asks the same hold predicate
  (`recordcleaner.SegmentPinPredicate`). Before this, policy retention
  (`segmentListerAdapter.SweepCamera`) ignored it and could delete
  footage a clip was using.

### 2. The audit log is durable (done)

The hash-chained log existed, but in a running recorder its sink was a
4,096-entry in-memory ring: it was empty after every restart and
could not answer "what happened last week". The disk-backed sink
(`internal/api/audit_disk_buffer.go`) was written and tested but never
installed. It is now opened at startup (`api.OpenDurableAudit`, under
`<identity dir>/audit`) and compacted daily to `auditRetentionDays`.

- Compaction leaves an anchor file (`audit-chain.log.anchor`) naming
  what the first surviving record links to and the chain head. Without
  it a compacted log failed verification on the next start.
- A log that fails verification is set aside
  (`audit-chain.log.corrupt-<time>`), a new chain starts, and its first
  entry is `audit.chain_reset`. The recorder still starts: recording
  does not wait on auditing.
- If the log cannot be opened at all the recorder runs with the
  in-memory ring and logs an error.
- ADR 0006 D6's rule stands: over 80% of `auditMaxDiskBytes` the
  recorder refuses administrative actions. Viewing audit adds volume;
  the defaults (100 MiB, 30 days) leave room for it.

### 3. Actor kind `ai`; viewing is audited (done)

- `AuditLogEntry.actor_kind` gains `ai`. `actor_id` is
  `<task>:<model>` (`copilot:claude-opus-5-5`,
  `triage:claude-opus-5-5`, `investigation:claude-opus-5-5`,
  `notifications:claude-opus-5-5`). The model is the same in every
  one of them: the one chosen on the AI assistant card (decision 17).
  The `on_behalf_of` attribute is
  the user id for chat, or `auto` for auto investigations and smart
  notifications. Entries from one conversation or investigation share
  `correlation_id`; those about one event's notification use the
  event id.
- New actions for anyone, person or AI: `live.viewed`,
  `recording.viewed`, `frames.accessed`. Viewing is many requests, so
  they are folded into sessions (`internal/api/audit_view.go`): one
  entry when a session starts, at most one every 10 minutes while it
  continues, one when it ends if anything is unsaid. Each carries the
  footage range and request count.
- The AI and case actions in the spec (`ai.session.*`,
  `ai.tool.called`, `ai.triage.scored`, `ai.case.*`,
  `ai.connection.*`, `case.*`, `extension.*`, `model.*`), and the
  later `ai.camera.*`, `ai.siren.*`, `ai.light.*` (decision 10) and
  `ai.notification.*` (decision 11), use the same
  entry shape; each is emitted by the feature that performs it. Keys,
  prompts and model output are never attributes.
- `GET /v1/audit` gains filters `source_ip`, `resource_id`,
  `correlation_id`, and `kind=prefix.*`; with `occurred_after` it
  reads the whole log, not only the ring.
- New, all `audit.read`: `GET /v1/audit/summary` (counts against the
  previous 30 days), `GET /v1/audit/anomalies` (flagged firsts and
  bursts), `GET /v1/audit/verify` (chain check).

### 4. Frames from recordings (done)

`GET /v1/cameras/{id}/frames` and `GET /v1/cameras/{id}/contact-sheet`
decode stills from recorded segments with the libav libraries already
in the binary (`internal/frames`). Shapes: `FrameSequence`,
`DecodedFrame`, `ContactSheet`, `ContactSheetCell` in `internal/defs`.

- Two modes. `exact` returns the first frame at or after each wanted
  time; `keyframes` returns keyframes only and decodes nothing else.
- Decoding is bounded to the group of pictures around each wanted
  time. Packets are read in order and buffered from the last keyframe;
  the decoder runs only when a packet at or past the wanted time
  arrives. A seek ahead is tried first and abandoned for the rest of
  the file when the container cannot do it (fragmented MP4 without an
  index), so the result never depends on seeking.
- Caps: 120 frames a call, 36 on a contact sheet, 45 seconds of work.
- A crop is given in fractions of the picture, and the width asked for
  applies to the cropped region, up to the source resolution.
- Contact sheet labels are drawn with a small built-in dot font: the
  FFmpeg build has no text filter, and a time label does not justify
  a font dependency.
- Both need `recording.playback` and are logged as `frames.accessed`.
- These read segment files only; the recording pipeline is untouched.

### 5. Extensions (recorder and page done; four extensions so far)

An extension is an optional part of the recorder behind one switch.
`internal/extensions` holds the registry: each extension gives its
name, section, a one-paragraph summary, a JSON Schema for its
settings, what it needs before it can run, and its status. State is
one row per extension in the `extensions` table (migration 0032).

- The settings schema is a small subset of JSON Schema (string,
  integer, number, boolean; `enum`, bounds, `default`, `format`) plus
  `x-order`, `x-enum-labels` and `x-unit`. The recorder validates
  against it and the client draws the form from it, so a new extension
  needs no client change unless it wants a custom control.
- Secrets are never settings. They go to the vault and a setting holds
  only a reference (the assistant's `connection_id`).
- An extension that lacks something it needs cannot be switched on
  (409). One that loses it later stays on and reports `needs_setup`.
- `GET /v1/extensions` and `PATCH /v1/extensions/{id}` need the system
  settings permissions. Changes are logged as `extension.enabled`,
  `extension.disabled` and `extension.configured` with setting names
  only.
- The four are `local_detection` (section Detection, decision 14) and
  `ai_assistant`, `auto_investigations` and `smart_notifications`
  (section AI). Local detection has a switch and no settings.
- The Extensions page lists only extensions that exist. The spec's
  other cards (search, camera drivers, bridges) appear when they are
  built, not before (AGENTS.md rule 5).

### 6. The AI assistant (first version done)

The recorder hosts the model loop itself against the provider's API
(Claude's Messages API, or chat completions for the others, decision
13), as the spec chose, rather than a hosted agent service:
tools must run next to the footage, and nothing but the frames and
text the model asks for should leave the network.

- `internal/ai` is provider-neutral (`Provider`, `Conversation`,
  `Run`). There are two adapters: Claude, and one for every server
  that speaks the OpenAI chat completions protocol (decision 13).
- A connection is a provider plus a key (`ai_connections`, migrations
  0033 and 0037). The key is checked with the provider, encrypted with
  the vault, and never returned; the API shows its last four
  characters. A server on the owner's own network may have no key.
- Chat is `POST /v1/ai/chat`, answered as server-sent events. It is
  open to every signed-in user; each tool checks that user's
  permissions, and the audit-log tools are for administrators and
  owners even though viewers hold `audit.read`.
- Most tools of the plain chat read: list cameras, search events,
  search footage (decision 15), one event with its snapshot, list
  recordings, contact sheet, frames, player link, and four audit-log
  tools. Five act on a camera
  (decision 10). Pictures go to the model 768 pixels wide.
- Each tool call is logged as `ai.tool.called` with actor kind `ai`
  (`copilot:<model>`) and the user it acted for; frames the model
  looks at also go through the viewing tracker. Sessions log
  `ai.session.started` and `ai.session.ended`.
- The card has three settings and no others: `connection_id` (which
  connection; empty uses the first), `model` and `effort` (low,
  medium, high or xhigh; default high). See decision 9 for why.
- `model` has no default of its own. Until the owner chooses one, the
  assistant uses the model its connection was given when it was added
  (`default_model`; `claude-opus-5-5` for Claude). So a new connection
  works at once, and a model is never sent to a provider that does not
  have it. Decision 13 says how that model is picked.
- Setting it up takes a provider and a key. `POST /v1/ai/connections`
  needs only `provider` and, for most providers, `api_key`; the
  connection is named for its provider ("Claude", "OpenAI") unless a
  name is sent. If `connection_id` names a connection that has been
  removed, the first remaining one is used, so removing a key and
  entering another needs no other change. Removing the connection the
  assistant uses also clears the `model` and `connection_id` settings
  (logged as `extension.configured`): a model chosen for one provider
  must not be sent to the next.
- Two fixed limits stop an answer that has got stuck: 15 minutes, and
  24 rounds of tool calls. After the 24th round the model is told to
  answer with what it has; if it asks for tools again the answer ends
  there (`ended` is `steps`). The user is told "The assistant stopped
  because it took too many steps." or "The assistant stopped because
  it took too long." These are constants in the code, not settings.
  Neither ends the conversation any more: the next message continues
  it (decision 20).
- Text in footage, camera names and audit attributes is data: the
  system prompt says so. Until decision 10 no tool could change
  anything, so an injected instruction had nothing to act with. That
  is no longer true: see decision 10 for what an instruction that got
  through could now do, and what bounds it.
- A conversation is written down on the recorder as it goes, as text
  only, and deleted when it ends (decision 20). It ends after two
  hours idle, when the user's role or the assistant's connection,
  model or effort changed, or on a refusal. A restart, a failed turn
  or a stopped answer no longer ends it: the next message continues
  it. (In the first version conversations were held only in memory
  and any of those ended them.)

### 7. Case (done)

A Case groups evidence about one incident across cameras: clips,
snapshots, frame sequences, events, audit excerpts and notes, with a
summary and the assistant conversation that built it. It is a new
entity; the canonical model has Clip, which covers one camera. The
wire shapes are in `internal/defs/case.go`; the tables (`cases`,
`case_items`, `case_messages`, `case_exports`) are migration 0034.

- **States** are `open` and `closed`. Whether a case the recorder
  opened has been reviewed is a separate field, `review` (decision 8).
- **Items copy what can disappear.** An event item holds a copy of
  the event, and an audit excerpt holds the entries its search found
  when it was taken (200 at most), so both outlive retention.
  `camera_id` and `event_id` are deliberately not foreign keys.
- **Holds.** A clip, snapshot or frame-sequence item of an open case
  holds every recording segment of its camera that overlaps its time
  range. Holds are derived from the items, not stored: an in-memory
  set of segment paths is rebuilt from the database at startup, after
  every case change, after a path reload and every ten minutes. The
  one global `recordcleaner.SegmentPinPredicate` is now "pinned by a
  clip, or held by a case", and every deleter asks it: policy
  retention, disk-full cleanup, mediamtx's cleaner, and now also
  `DELETE /v1/recordings/{id}` and `DELETE /v1/recording-segments/{id}`
  (409 when held). Until the first rebuild finishes the case half
  answers "held" for everything, so a restart cannot open a gap;
  a failed rebuild keeps the previous set, and a camera whose
  folder cannot be listed has its whole folder held rather than
  sinking the rebuild for the others. A factory wipe ignores
  holds, as intended.
- **Closing a case releases its holds** and keeps the folder;
  reopening holds whatever is still there. Deleting releases them and
  removes the downloads.
- **Permissions**: `case.read` (viewer and up), `case.write` and
  `case.export` (operator and up), `case.delete` (administrator and
  owner). Audit excerpts additionally need an administrator or owner.
- **The download** is one ZIP built in the background, one build at a
  time, on the recordings volume under `case-exports/`. Clips are
  remuxed at original quality by the clip pipeline's `stitchSegments`;
  snapshots and frames are decoded by `internal/frames`. It carries
  `report.html` (self-contained, no scripts, AI-written text marked),
  `manifest.json` with a SHA-256 per file, and `custody.txt`. Only
  the newest export of a case is kept. `composite.mp4` (cameras side
  by side, re-encoded) is not built.
- **The assistant in a case** is the same loop as the plain chat with
  tools that add to this one case and write its summary. It cannot
  remove items, export or touch another case. Its items are marked
  `added_by.kind = ai` and logged as `ai.case.updated`. The turn is
  saved with the case as the client shows it. The model-side
  conversation is kept per case and user in the journal of decision
  20, so it can be rebuilt after a restart or a failed turn; when it
  has ended (two hours idle, or the role, connection, model or effort
  changed), a new one starts from a description of the case as it
  stands.
- **Audit**: `case.created`, `case.item_added`, `case.item_edited`,
  `case.item_removed`, `case.exported` (with the ZIP's SHA-256), `case.closed`,
  `case.reopened`, `case.deleted`. Captions, notes and summaries never
  go to the audit log.
- The download route accepts the sign-in session cookie as well as a
  bearer token, so a plain link can save a file of any size. It is a
  read; no other case route does this.

### 8. Auto investigations (done)

A second extension, `auto_investigations`. With it on, the recorder
groups its own camera events into incidents, has the assistant's
model score each one (triage), and lets the same model open and build
a case only for those that score high enough. A person then confirms or
dismisses the case. It needs the assistant switched on with a
connection. The code is `internal/api/auto_*.go`; the tables and
columns are migration 0035.

- **One setting**: `notify` (default on), whether a notification is
  sent when a case is opened. Everything else is fixed in the code:
  - the event kinds that count are person, vehicle, doorbell,
    line_cross and tamper, on every camera, at every hour. Plain
    motion never starts an incident, and neither does an event the
    assistant made itself (decision 16). An `object` event (a bag, a
    knife, a bat; decision 18) does not start one either. A motion
    event that is upgraded to a person or a vehicle (decision 19)
    counts from the moment it was upgraded;
  - events within 120 seconds of the first one are one incident, so a
    person crossing three cameras is triaged once;
  - a camera that keeps reporting the same kind of event starts one
    incident, not one per event: for up to ten minutes its repeats
    can join an incident that is being collected but cannot start one
    (decision 16). A doorbell press is never treated as a repeat;
  - anomalies found in the audit log (checked every 15 minutes) are
    incidents too, except "a camera went offline", which is built
    from nothing but camera-offline events (decision 16);
  - a score of 70 or more out of 100 starts an investigation;
  - a case nobody reviews is closed after 14 days. This, and the
    pruning of the incident log, go on while the card is switched
    off (`RunAutoUpkeep`): a case it opened must not keep footage for
    ever because it was switched off afterwards.
- **One model.** Triage and the investigation both use the
  assistant's connection, model and effort (decision 17). The first
  version scored incidents with a second, smaller model; the owner
  removed that. The incident keeps which model scored it
  (`triage_model`), which is now always the assistant's.
- **The assistant's score is written on the events.** After an
  incident is scored, each of its events gets the score and the
  reason as a step of its trail (decision 19).
- **Triage** is one model call per incident: the events as text, up
  to six of the cameras' own snapshots, and as examples up to ten
  automatic cases a person has already confirmed or dismissed. The reply
  must be exactly a score, one of eight categories and one sentence of
  reason; anything else fails the incident rather than being repaired
  into a score. Logged as `ai.triage.scored`.
- **Every incident is kept** for 90 days in `ai_incidents`, with its
  score, reason and one sentence saying what followed, whether or not
  a case was opened. `GET /v1/ai/incidents` reads it (`case.read`).
  States: `pending`, `triaged`, `investigating`, `case_opened`,
  `failed`.
- **The investigation** is the case assistant (decision 7) run with
  no person there: the recorder puts the incident's events in the
  case, hands the model a brief, and the model adds evidence and
  writes the summary. At most two run at once, each for at most ten
  minutes. An incident that overlaps an automatic case still waiting
  for review, on a shared camera, is added to that case instead of
  opening another. A second incident of the same kind on the same
  camera can only follow after three quiet minutes, or ten minutes
  after the first event (decision 16); sooner than that the event is
  a repeat and starts no incident. An incident of another kind, from
  another camera, or a doorbell press can follow at once. If the
  investigation stops early (time or steps),
  the case is kept with a note saying so.
- **Nothing in it waits on a slow step.** One case is worked on by one
  investigator at a time. An incident that belongs with a case under
  investigation is left with that case, and the investigator already
  there covers everything left for it in one more turn, so the other
  investigator stays free for other cases. If the owner confirmed or
  dismissed the case meanwhile, the waiting incident opens its own
  case: a reviewed case is the owner's and is not written to. Triage
  never waits for the investigators: when 16 scored incidents are
  already waiting, the one with the lowest score is not investigated
  and its log line says so.
- **A stop does not lose an incident.** When the worker starts, the
  incidents of the last 20 minutes that a stop or a restart cut short
  (being collected, waiting for triage, or scored and waiting for an
  investigation) are taken up again where they were. Older ones stay
  `failed`, as do finished ones: nothing is run twice.
- **Case fields.** `origin` is `user` or `auto`. An automatic case
  also has `review` (`needs_review`, `confirmed`, `dismissed`,
  `expired`), `reviewed_by`, `reviewed_at`, and the triage `score` and
  `category`. `POST /v1/cases/{id}/review` confirms (the case stays
  open as an ordinary case) or dismisses (it is closed and its footage
  released). Closing a case that needs review dismisses it; reopening
  a dismissed or expired one confirms it. New audit actions:
  `ai.case.opened`, `case.confirmed`, `case.dismissed`.
- **Notifications.** A case notification goes to every enabled
  notification target, through the same retrying outbox as event
  notifications, and never without a case (the unused `case.alert`
  notice, which had none, was removed). It does not go through
  subscriptions, which select camera events, or through smart
  notifications (decision 11). One is sent when a case
  is opened, and again only if a later incident makes the case more
  urgent (a score of 85 or more is "high", below that "medium"). The
  webhook body is `raikada.case.v1`; outbox rows gain `kind` (`event`
  or `case`) and `case_id`.
- **Links.** The notification links to the case in the web client.
  The address comes from the new system setting `external_url`
  (scheme, host and port only); while it is empty the address the API
  listens on is used.
- **What it can and cannot do.** It runs with the case tools and the
  five camera tools of decision 10, so it can look live, turn a
  camera, sound a siren, switch a light and speak through a camera.
  It cannot delete, export, change a setting, or message anyone but
  the notification targets. The brief, the triage reason and
  everything in footage are data to it, as in decision 6.

### 9. Setup is a key; the recorder does not track cost (owner, 2026-12-02)

The first version of the assistant and of auto investigations counted
what each model call cost and offered many settings. The owner
decided to remove both:

> "I'd rather no cost tracking at all. it's not our problem. And I
> think the AI set up should be as simple as possible. ... too many
> options. I just want to plugin an api-key and get sensible defaults
> I can change later for model and effort. Nothing to do with limiting
> camera access, working times, number of investigations etc. I don't
> think we need those limits yet."

The reasons, in his terms:

- People bring their own models and their own keys. What a call costs
  is between them and their provider, where they can already see it
  and limit it.
- Counting cost needs a price for every model. That list cannot be
  kept up to date for models the recorder has never heard of, and a
  wrong or missing price is worse than none.
- So it is not the recorder's problem, and the recorder should not
  pretend to solve it.
- Setup should be entering a key. The defaults should be sensible, and
  the two things worth changing later are the model and the effort.

What was removed, completely:

- Every price, cost figure and spending limit, and the record of
  spending they were counted from.
- The auto investigations settings that limited or narrowed it: which
  cameras, which hours, how many cases an hour or a day, which event
  kinds, the score needed, the grouping window, the days before an
  unreviewed case is closed, and which notification targets. The
  values in decision 8 replace them as constants.
- The assistant's picture-width setting (now always 768).
- With the limits went everything that existed only because of them:
  the notification sent without opening a case when a limit was
  reached, and the incident state for it.

What stays: the time and step limits in decision 6 and the ten
minutes an investigation may take. They stop a loop that has got
stuck; they are not about money. Token counts stay as two attributes
on the `ai.session.ended` audit entry and nowhere else: no table, no
screen, no limit.

If limits are wanted later they are added as settings then, on top of
the constants.

### 10. The assistant acts like a guard (owner, 2026-12-02)

The owner's principle:

> "essentially anything a real security guard watching his screen can
> do is what our ai assistant should be able to do"

Asked whether the assistant should speak through a camera's speaker,
move a PTZ camera and sound a siren, on its own as well as when a
person asks in chat, he said:

> "yes add those, I don't think see a problem with them"

So the assistant has tools that do physical things, with and without
a person asking, and no setting gates them. This reverses what
decisions 6 and 8 first said (every tool reads; an investigation
cannot move a camera).

- **Five tools**, the same in the plain chat, the case chat, an
  automatic investigation and the turn after an urgent smart
  notification (`internal/api/ai_guard_tools.go`):
  - `look_live`: one picture from the live stream, now.
  - `move_camera`: list the presets, go to one, or pan, tilt or zoom
    for at most 5 seconds, over the PTZ code the client already uses.
  - `sound_siren`: at most 30 seconds from one call, 10 by default.
  - `set_light`: at most 300 seconds, 60 by default, or off now.
  - `speak`: one short sentence through the camera's loudspeaker
    (`internal/api/ai_speak_tool.go`).
- **`speak` is built** (decision 14 has the speech engine and why).
  Its rules, all fixed in code:
  - English, at most 300 characters and 30 seconds of sound. The text
    is cleaned first (`tts.Clean`): control characters and line
    breaks become spaces, longer text is cut at a word, and it
    cannot begin with anything the speech program could read as an
    option (the program is also given a lone `--` before the text,
    and is started without a shell).
  - The recorder makes the speech itself with a local voice, changes
    it to the rate the camera's back channel takes and sends it over
    the talk path a person uses, in real time, with a short silence
    before and after.
  - It always asks the camera whether it has a loudspeaker. A camera
    without one is left alone and the result says so. `list_cameras`
    shows `speak` in `can` when the camera last said yes; nothing
    about that is stored in the database.
  - One voice at a time: when a person or another call is talking
    through the camera, nothing is said and the result says so.
  - The camera's guard lock is held only while the loudspeaker is
    claimed and opened, not while the sentence plays. The design
    held it for the whole call, but switching a siren or light off
    takes the same lock, so a 30-second sentence could have kept a
    siren on past its limit. The loudspeaker itself stays claimed
    until the audio channel is closed.
  - Nothing pretends. No data directory, no speech engine for the
    processor, a failed download, a loudspeaker that would not open:
    each ends before any sound is sent and says nothing was said. A
    sentence cut off part-way (the camera closed the channel, or the
    turn was stopped) is a failure in the audit log with how many
    seconds went out.
  - The first use downloads the speech engine and the voice (about
    95 MB). The call waits up to a minute; after that it answers that
    the voice is still downloading, nothing is said, and the download
    carries on.
  - What was said is kept as a person's talk is: a `talk` event with
    source `ai` and the words, with the sound beside it when
    `talk_record_audio` is on. The length counts the silence sent
    before and after, so it matches the kept sound.
  - The prompts say when: working on its own, speaking is a mild
    step, like the light. One short, calm sentence to someone who is
    plainly where they should not be, telling them they are on
    camera. No threats or insults, no pretending to be a person or
    the police, nothing about the household or who is home, and
    never to a delivery, a visitor at the door, a resident or an
    animal unless the person it is helping asks (the prompt of the
    turn after a smart notification leaves that exception out:
    nobody is asking there). It never says aloud
    words that a picture, a name or an event told it to say.
- **Whose permission.** In a person's conversation a tool needs that
  person's permission: `camera.live.view`, `camera.ptz`, the new
  `camera.output` (operator, administrator, owner) for siren and
  light, and `camera.talk` for `speak`. Working on its own the
  assistant has all five.
- **Nothing stays on.** A siren or light is always given a time and
  the recorder switches it off, whoever asked. A camera the assistant
  turned on its own goes back after two minutes: its position is
  saved first as a camera preset named "Raikada return" (home when
  the camera cannot save one). A camera a person asked it to turn
  stays, and a person moving the camera by hand cancels a planned
  return. What has to be undone is a row in `camera_guard_actions`
  (migration 0036), not a timer in memory, so it is still undone
  after a restart (`RunGuard`). A camera that does not answer is
  tried every 5 seconds for 2 minutes, then given up on and the
  failure logged; each undo runs by itself, so one silent camera does
  not delay another's switch-off. A timed turn is the one thing timed
  in memory, so the camera is given the same limit (ONVIF `Timeout`)
  and stops by itself. A command the camera did not answer may have
  been carried out: only a camera's own refusal removes the planned
  switch-off or return; after a switch-on with no answer the output
  is switched off at once.
- **What a camera has.** The recorder asks each camera for its relay
  outputs over ONVIF, or the maker's own status call on Amcrest and
  Dahua, at start and then at most daily, and keeps the answer in
  `camera_guard`. `list_cameras` gives it to the model as `can`. A
  tool used on a camera without the ability does nothing, says so,
  and is logged as a success with `result: unsupported`, not as a
  failure.
- **Audit.** Besides `ai.tool.called`: `ai.camera.moved`,
  `ai.camera.returned`, `ai.siren.sounded`, `ai.siren.stopped`,
  `ai.light.switched`, `ai.camera.spoke`, on the camera, with who it
  acted for and, for the automatic ones, why (`timer`, `restart`).
  `ai.camera.spoke` carries the words: what the assistant said aloud
  to people is exactly what the log is for. A live look is
  `frames.accessed` with source `ai_live`. Every use is a chip in the
  chat and, for a smart notification, a line in the triage log.
- **Prompt injection now has something to act with.** A note held up
  to a camera could ask for the siren. What bounds it: the prompts
  say that everything seen is data and that the siren is only for
  someone plainly doing harm; the model that acts on its own has only
  these five tools plus reading (and, in an investigation, adding to
  one case); the time limits above; one guard turn at a time, of at
  most 60 seconds; and every act is in the audit log. The worst case
  is a siren for 30 seconds, a light for 5 minutes, a camera turned
  away for 2 minutes, or a sentence of the model's choosing said to
  whoever stands at a camera, repeated while events keep coming. The
  owner accepted this.
- **Not tried on a camera.** The Amcrest siren and light call is
  written from the maker's API document and tested against a local
  stand-in only. The ONVIF relay call is tested the same way, and so
  is `speak`: a stand-in loudspeaker and a stand-in speech program.

### 11. Smart notifications (owner, 2026-12-02)

The owner asked for it:

> "We should also use the frontier model as an additional filter
> layer that decides if a notification should be sent out for an
> event and can assemble multiple events into one notifications. That
> should be a toggle as well called smart notifications or something
> similar"

The first design waited for a group of events to close (the 120
second incident window) before asking the model. He rejected the
wait:

> "why two minutes later? the path shouldn't be time limited it
> should be camera event -> local inference models -> frontier
> assistant -> decides to group or send notification immediately
> based on urgency."

So there is no window. A third extension, `smart_notifications`, with
a switch and no settings, needing the assistant on with a connection.
The code is `internal/api/smart_notifications*.go`,
`internal/notifications/smart.go` and
`internal/store/notification_smart.go`; the tables are migration
0036.

- **Off**, event notifications work exactly as before, byte for byte.
- **On**, an event that matches a subscription and reports more than
  motion (decision 16) has its ordinary notifications stored `held`,
  and the assistant's model (same connection, model and effort as
  the assistant) is asked at once, one event at a time: the event,
  its snapshot (waited for up to 2 seconds), the events of the last
  five minutes on all cameras that are more than motion, the
  notifications sent or waiting in the last ten, and what it recently
  chose not to send. What local detection sees at the camera is
  passed too (decision 14). A motion event that a later report
  upgrades to a person, a vehicle, an animal or an object is put to
  the model then, as the event it has become (decision 19). The
  model's title and summary are stored on the event, so the event
  list shows them.
- **Plain motion, and a camera going offline or coming back, are not
  shown to it.** Their notifications are stored and sent exactly as
  with smart notifications off: not held, not delayed, and nothing
  in this feature can suppress them (decision 16).
- **A repeat is not put to it again.** The same kind of event on the
  same camera within three minutes of the last one follows the
  decision the model already made, for up to ten minutes from the
  first (decision 16).
- **The answer** is structured: `action` (`send_now`, `group`,
  `suppress`), `urgency` (`low`, `normal`, `high`), `title`,
  `summary`, `reason` and the id of the notification the event
  belongs with. An answer that is anything else is not repaired into
  a decision.
  - `send_now`: one notification goes out at once, covering any
    earlier events that were waiting with it.
  - `group` with a waiting notification: they go out as one message
    when the model next says `send_now`, after 20 seconds with no new
    event, or 60 seconds after the first, whichever comes first. The
    20 and 60 seconds only bound what the model itself chose to hold;
    an event it calls `high` is never held, whatever action it gave.
  - `group` with one already sent: nothing more goes out, unless the
    model says the new event is more serious, and then a second
    message follows the first.
  - `suppress`: nothing is sent and the reason is kept.
- **Fail open.** The held rows carry the time they go out by
  themselves, 15 seconds after the event, and the dispatcher's own
  one-second tick releases them from the database. The model being
  slow, failing, refusing, answering badly or late, the assistant
  being off, the queue (64 events) being full, or a restart all end
  the same way: the ordinary notifications go out unchanged. An alert
  can be late; it is never lost because of the assistant. The model
  is also told to send when in doubt.
- **A doorbell press is always put to the model.** It is never
  treated as a repeat (decision 16). Beyond that it has no special
  case: the model is told a press is always urgent and sent now, and
  fail-open covers the rest.
- **What is sent** is one message per target, to every target whose
  subscription matched any event in it (a target has one held row per
  event however many of its subscriptions match; decision 19): webhook
  schema
  `raikada.notification.v1`, event name `notification.smart`, with
  the model's title and summary, up to 20 events and a link. Outbox
  rows gain `kind` `smart` and states `held`, `merged`, `suppressed`.
- **After an urgent one** (`send_now`, `high`) the assistant gets one
  turn with the guard tools of decision 10, at most 60 seconds, one
  at a time: it is told to look first and to act only if that helps
  now. What it did is kept with the decision.
- **Every decision is kept** for 90 days, including the ones that
  fell through to an ordinary notification (`passed`), the ones the
  model was not shown by rule (also `passed`, with the reason) and
  repeats, and read with `GET /v1/ai/notification-decisions`
  (`case.read`); the client shows it beside the incident log. A row
  with no model is one the model was not asked about. Audit:
  `ai.notification.suppressed`, `.grouped`, `.sent`, `.passed`, actor
  `notifications:<model>`. A repeat's entry has the actor
  `notifications` with no model and the attribute `repeat_of`; an
  event not shown by rule writes no audit entry (decision 16).
- **Separate from auto investigations.** That keeps its own 120
  second grouping for building cases; when a notification goes out
  does not depend on it, and a case notification is not filtered.
- **Not done:** the existing "retry" of an outbox row does not look
  at its state, so retrying a `merged` or `suppressed` row sends that
  event as an ordinary notification.

### 12. New dependencies

Decisions 10, 11, 13 and 15 to 19 added no module and no npm
package. Decision 14 added one, and two programs that are downloaded,
not built in.

- **`github.com/anthropics/anthropic-sdk-go/v2`** (added, v2.17.0):
  the Claude adapter. The alternative was hand-written HTTP and
  streaming-event parsing for the Messages API; the official SDK
  tracks that API's changes (streaming, tool use, prompt caching,
  context editing, fallbacks) and is the supported way to call it.
  It brings these indirect modules: `tidwall/gjson`, `sjson`, `match`
  and `pretty`, `invopop/jsonschema`, `bahlo/generic-list-go`,
  `buger/jsonparser`, `pb33f/ordered-map`, `go.yaml.in/yaml/v4`,
  `standard-webhooks`, `go-logr`, and OpenTelemetry's API packages
  (`otel`, `otel/metric`, `otel/trace`, `auto/sdk` at v1.33.0). No
  telemetry is configured or exported; they are compiled in because
  the SDK imports them. Only `internal/ai/claude.go` imports the SDK.
- **`github.com/yalue/onnxruntime_go`** (added, v1.38.0): runs the
  detection model in the worker process. The Go module (MIT, one
  maintainer, released monthly, v1.38.0 of 2026-10-23) is a thin cgo
  wrapper that carries the C API headers itself and opens the shared
  library with `dlopen` at run time. Nothing links at build time, so
  the recorder builds unchanged in the development image and in
  `docker/consumer.Dockerfile` (cgo is already on for libav), and the
  image does not grow. It must be paired with ONNX Runtime 1.31.x,
  the version of its headers. It is a dependency and not copied code
  (AGENTS.md §8) because it is 420 KB of generated C headers plus a C
  shim; copying it would mean maintaining ONNX Runtime's ABI table by
  hand. `google.golang.org/protobuf` became a direct requirement with
  it (it was already in `go.sum`; a test helper writes a small ONNX
  model with `protowire`).
- **Downloaded, not built in** (decision 14, through the model
  library, each checked against a pinned SHA-256):
  - ONNX Runtime 1.31.0, the shared library, taken from the official
    `onnxruntime` wheel on PyPI.
  - sherpa-onnx v1.13.8, the command-line speech program
    `sherpa-onnx-offline-tts` with its libraries, from the project's
    GitHub release. It is run as a child process and never linked.
- **Decision 22 added no module and no npm package**, and two more
  downloads through the model library, as the one entry `speech-en`,
  each checked against a pinned SHA-256:
  - Moonshine base (English), quantized, in the packaging of the
    sherpa-onnx project (`asr-models` release, 2026-02-27, 111 MB):
    speech to text. Chosen over Whisper, which the spec named,
    because it takes sound of any length, so a short sentence is a
    short computation and the answer comes sooner.
  - Silero VAD (one ONNX file, 2 MB, a pinned revision on Hugging
    Face): tells speech from silence, which is how the end of a turn
    is found without waiting for a long pause.

  Both run in the recorder's own worker process with the ONNX Runtime
  and the `onnxruntime_go` module that decision 14 added; sherpa-onnx
  itself is not used for hearing. The camera's sound is decoded with
  the libav the recorder already links.
- Not in the tree yet, each to be added with the feature that needs
  it: `minio-go` (archive),
  `brutella/hap` (HomeKit), go2rtc packages, `ftpserverlib`, `go-smtp`
  (camera bridges).

### 13. Other providers through one OpenAI-compatible adapter (2026-12-02)

The owner wants to bring his own model: another company's, or one
running on a computer at home. Nearly all of them speak the same
protocol, OpenAI's chat completions, so one adapter covers them.

- **A second adapter, kind `openai_compatible`**
  (`internal/ai/openai*.go`), behind the same `Provider` and
  `Conversation` interfaces as Claude. The chat, the case chat, auto
  investigations, smart notifications and the guard tools use it with
  no change of their own.
- **Written by hand over `net/http`, with no SDK and no new module.**
  The protocol is small: one request shape and a stream of lines. The
  servers that speak it each differ a little (how a tool call is cut
  into pieces, which fields they refuse, whether they list their
  models), and the adapter has to bend to each. A typed SDK is built
  around one company's version and hides those differences badly. The
  Claude adapter keeps its SDK (decision 12): that API is one
  company's and the SDK tracks it.
- **One "Provider" choice instead of a connections screen.** The owner
  asked for setup to stay "plug in an API key" (decision 9). The
  recorder has a fixed list of eight choices (`aiPresets` in
  `internal/api/ai_presets.go`, served by `GET /v1/ai/providers`):
  Claude, OpenAI, Google Gemini, DeepSeek, OpenRouter, Ollama on this
  network, LM Studio, and Other. The first five have a fixed address
  and need a key. The last three ask for the server's address, and the
  key may be left empty. Everything else about a provider is a
  constant in that table. The API still allows several connections;
  the card shows one.
- **The model is picked when the connection is added**, from the list
  the provider itself returns for that key. The table holds a few
  model names per provider, best first, and the first one the provider
  really lists is stored as the connection's `default_model`. The
  names in the table were read from the providers' public pages on
  2026-12-02 and are not trusted: a name the provider does not list is
  never used. A server the owner runs gets the first model it lists.
  If nothing fits, or the server lists nothing, the connection has no
  model, the card says "Choose a model below", and a chat is refused
  until one is chosen. It is not a setting of the connection, and it
  is not picked again when the key is replaced. The first build also
  picked a second, smaller model per connection for scoring incidents
  (`triage_model`). Decision 17 removed it: every call uses the one
  model chosen on the card. The column `ai_connections.triage_model`
  (migration 0037, released) stays in the table, unused.
- **No prices, no model catalog, no per-task model settings, no
  capability flags**, although the spec had them. That is decision 9:
  cost is between the owner and his provider, and a list of what every
  model can do cannot be kept right for models the recorder has never
  heard of. Instead the adapter finds out by asking: when a server
  refuses pictures, structured output or an effort level, it stops
  sending that and carries on; when a model cannot call tools the
  owner is told to choose another, because an assistant that cannot
  look at anything must not answer as if it had.
- **A key is not sent where it should not go.** A redirect is never
  followed, so a key (and the pictures) only go to the address that
  was entered. An address outside the home network must start with
  `https` when there is a key, on adding the connection and on
  replacing its key. Addresses with a user name, password, `?` or `#`
  are refused. Keys are stored and shown as for Claude: encrypted,
  never returned, never logged.
- **Private addresses are allowed on purpose.** A model server on the
  home network is the point of this step, and only an administrator
  can enter an address. For the same reason nothing guards against a
  host name that changes what it points to. An address with no scheme
  gets `http` on the home network and `https` elsewhere, and an
  address with no path gets `/v1`, so typing `192.168.1.50:11434` is
  enough. A host counts as on the home network when it is a private
  or loopback address, a bare name with no dot, or a name ending
  `.local`, `.lan`, `.home.arpa` or `.internal`; the card then says
  what the assistant looks at stays on the network.
- **How the adapter copes with servers that differ.** There is no
  table of what each server supports. The adapter sends the full
  request and, when a server refuses it (400, 413 or 422), reads the
  refusal and changes one thing, remembers that for the rest of the
  conversation, and tries again, at most 8 requests for one turn:
  - too long: first old pictures and long old tool results are
    dropped, then everything before the current question, then the
    person is told the conversation is too long (`ErrContextTooLong`).
    A step that would change nothing is skipped, so a conversation
    with nothing to trim is refused after one request. Since decision
    20 this trimming is done only for structured calls; a conversation
    with tools reports the refusal at once and is compacted instead;
  - pictures refused: each run of pictures becomes one line of text
    saying the model cannot look at pictures, and none is sent again;
  - the reply format refused: from a JSON schema, to "any JSON
    object", to no format at all. The schema is also written into the
    system message every time, so all three forms ask for the same
    thing;
  - `stream_options` refused: left out, and token counts are then
    whatever the server sends, or zero;
  - the effort refused: `xhigh` becomes `high` when the server names
    the values it takes, otherwise the effort is left out;
  - tools refused: no retry. The error is `ErrNoTools`;
  - anything else: one retry without the three optional fields.
- **Pictures are kept in the newest three messages that have any.**
  Older ones become a line saying how many were removed and that the
  model can ask for them again. Many servers never say that a request
  is too long, they just slow down or cut it, so a long investigation
  must not carry every frame it ever looked at. Three is a constant.
- **Pictures from a tool go in a message of their own.** This protocol
  lets a tool result hold only text, so the result says "The N
  pictures this returned are in the next message" and one user message
  follows with the pictures of every call, each labelled with the
  tool's name and call id.
- **A tool is never run on arguments the model did not send.**
  Arguments that are not one JSON object are passed on as
  `{"invalid_arguments": "..."}`; the recorder's tools refuse unknown
  fields, so the model is told its input was wrong and tries again.
  Arguments sent as a JSON object instead of a string are accepted. A
  reply that was cut off or declined loses its tool calls, in the turn
  and in the history, since a call with no result would make the next
  request invalid.
- **A structured reply is cleaned but never repaired.** White space,
  one code fence and any prose around the first complete JSON object
  are removed; no value is changed. A reply that still does not fit
  the schema is asked for once more in the same turn, and if that
  fails too the caller gets the error (triage then fails the incident,
  as with Claude).
- **Limits, all constants:** no redirect is followed; one retry after
  a 429, a 5xx or a connection that failed before any answer, waiting
  what `Retry-After` says (5 s at most) or 1 s; a model list of 4 MiB,
  an error body of 64 KiB, one line of the stream of 4 MiB and one
  reply of 8 MiB at most. No `max_tokens` is sent: servers disagree on
  its name, and the server's own default is fine. There is no overall
  timeout in the adapter; the caller's limits (decision 6) bound every
  call.
- **Errors are plain sentences and never hold the key.** A server's
  own message is cut to 300 characters and every occurrence of the key
  in it is replaced by `[key]`, because some servers repeat the
  `Authorization` header back. 401 is "the server did not accept the
  API key", a 4xx with no better sentence is "the server refused the
  request (code): message".
- **A server with no list of models is still accepted.** When
  `/models` answers 404, 405 or 501 the adapter posts an empty body to
  `/chat/completions`; a 400, 422 or 200 shows the server is there.
  The connection then has no model and the person types one. Models
  that are plainly not chat models (embedding, speech, image) are left
  out of the list by name.
- **Removing the connection clears the chosen model.** The reset is
  done before the connection is removed, and if it fails nothing is
  removed (500). Replacing a key or removing a connection ends the
  conversations open on it.
- **Tested end to end against a fake server**
  (`internal/api/api_v1_ai_openai_test.go`): connect, a chat with
  tools and pictures, a structured call, a server with no model list,
  a redirect, and the key appearing nowhere. In that file connections
  of the OpenAI-compatible kind use the real adapter against a server
  on the test machine, and kind `anthropic` still gets the fake
  provider, so no test can reach a real service.
- **Left out:**
  - A server that ignores `stream: true` and answers with one JSON
    body. It gets "the reply stopped before it was finished". None of
    the eight choices is known to do this.
  - OpenAI's newer Responses API and Gemini's own API. Both companies
    also offer chat completions, and the presets use that.
  - Checking an OpenRouter key when it is added. OpenRouter lists its
    models to anyone, so a wrong key is found on the first question,
    which says the key was not accepted.
  - Passing back provider-only extras beyond the two the adapter
    echoes (Gemini's thought signature and DeepSeek's reasoning text).
  - Changing a connection's address: remove it and connect again.
  - Azure OpenAI (its address needs a `?` and its key a different
    header) and AWS Bedrock.
  - A batch API for a nightly digest: there is no digest.
- **Not run against a real service.** Every test uses a fake server on
  the test machine. None of the eight choices has been tried against
  the company's or program's real endpoint yet.

### 14. Model library, local detection and the assistant's voice (2026-12-02)

**What is built.** A model library (`internal/modellib`): a fixed,
compiled-in list of four downloads, each fetched from where its
makers publish it, checked against a pinned SHA-256, unpacked under
`<identityDir>/models`, and listed, installed and removed through
three authenticated routes (`/v1/models`) and a "Models" block at the
bottom of the Extensions page. A Local detection card (extension
`local_detection`, section Detection, a switch and no settings):
switched on, it downloads ONNX Runtime and the default detector,
starts a worker process (`raikada worker detect`, the same binary)
and feeds it every camera's video. The worker decodes, gates on
motion, runs the detector on the processor and returns detections;
the recorder tracks them (association, stationary objects, best
picture per track) and reports what it finds through
`events.Service.Insert`, so snapshots, notifications, smart
notifications, auto investigations and anything else that follows
events picks it up. At first it followed 13 of the detector's labels
and every report was a `person`, `vehicle` or `animal` event of its
own. Since decision 18 it follows all 80 labels and raises an event
for 24 of them (type `object` for a bag, a knife or a bat); since
decision 19 a report joins the event the camera already raised for
the same occurrence instead of making a second one. Smart notifications are given
what local detection sees at the camera. A fifth guard tool, `speak`
(decision 10): text becomes speech with a local voice run as a child
process, is resampled to what the camera's back channel takes, and is
sent over the existing talk path. No SQL was added.

**Where the spec and the owner disagree, the owner wins.**

| Spec | Owner | So |
|---|---|---|
| Browse-first library, tabs, speed ratings, "Use on cameras…", upload your own, signed remote index | bare minimum settings, simple setup | four built-in entries, no browsing, no upload, no remote index; the list is in the binary, so its checksums are as trustworthy as the binary |
| Per-camera assignment, zones, thresholds, capacity estimates | "no per-camera tuning, zones, thresholds or limits as settings" | all cameras, fixed constants in code, the card shows measured speed only |
| "No AI tool … talks through speakers" | the assistant does what a guard can (decision 10) | `speak` exists, for chat and for the assistant on its own, audited |
| Spend/usage on cards | no cost or usage tracking (decision 9) | status shows cameras watched, objects in view, speed; nothing else |
| "Throttled when segment writes fall behind" | (not changed by the owner) | cannot be built without a hook in the recording code, which this step may not touch. Instead: the worker runs at low priority, uses at most half the processor threads (4 at most), and skips pictures when it cannot keep up |

**The four entries.**

| id | What | Version | Licence | From |
|---|---|---|---|---|
| `onnxruntime` | ONNX Runtime, the library that runs the detector | 1.31.0 | MIT | PyPI (the official wheel) |
| `yolo26n` | YOLO26n object detector | `a8dc7e1` | AGPL-3.0 | Hugging Face, `onnx-community/yolo26n-ONNX` |
| `sherpa-tts` | Speech engine (sherpa-onnx) | 1.13.8 | Apache-2.0 | GitHub, `k2-fsa/sherpa-onnx` |
| `voice-en-us-ryan` | Voice: Ryan (US English) | 2025-12-02 | MIT (Piper voice) | GitHub, `k2-fsa/sherpa-onnx`, `tts-models` |

Two entries were added later, and neither is installed by the
recorder on its own: `face` (local face recognition, decision 21)
and this one (decision 22):

| id | What | Version | Licence | From |
|---|---|---|---|---|
| `speech-en` | Speech understanding (Moonshine base, English), with the Silero voice-activity model in the same entry | 2026-02-27 | MIT (Moonshine), MIT (Silero VAD) | GitHub, `k2-fsa/sherpa-onnx`, `asr-models`; Hugging Face, `onnx-community/silero-vad` |

The recorder is for personal use, so a licence does not exclude a
model or a library; it is shown beside each entry.

An install downloads to a temporary folder while hashing, refuses a
wrong size or checksum, unpacks with checks against archive tricks
(names that leave the folder, hard links, devices, links that point
outside, too many members, too many bytes), writes a manifest and
moves the folder into place. Installed means the manifest matches the
catalog. Each finished install or removal is logged
(`model.installed`, `model.removed`) with who asked: a person, Local
detection, or the assistant's `speak`.

#### Detection: ONNX Runtime 1.31.0 through `github.com/yalue/onnxruntime_go` v1.38.0

- It is what the spec names. The Go module (MIT, one maintainer,
  released monthly, v1.38.0 of 2026-10-23) is a thin cgo wrapper that
  carries the C API headers itself and opens the shared library with
  `dlopen` at run time. Nothing links at build time, so the recorder
  builds unchanged in `raikada-godev` and in
  `docker/consumer.Dockerfile` (cgo is already on for libav), and the
  image does not grow. It must be paired with ONNX Runtime 1.31.x,
  the version of its headers.
- The library itself is downloaded when Local detection is first
  switched on (spec: "download on enable"). Source: the official
  `onnxruntime` 1.31.0 wheel on PyPI, which contains a plain
  `libonnxruntime.so.1.31.0` for x86_64 and for aarch64
  (manylinux_2_28; Debian bookworm has glibc 2.36). PyPI publishes
  each wheel's SHA-256. (The project's GitHub release page answered
  404 on 2026-12-02; PyPI is the maker's own channel.)
- CPU only, AVX2 on the NAS, arm64 too. It is loaded only inside the
  worker process, so a fault in native code ends the worker, not
  recording.
- Not chosen: OpenCV DNN / gocv (a very large build dependency in the
  image); ncnn or TFLite (no kept-up Go binding, and models would
  need converting); OpenVINO (x86 only; a later variant); a Python
  sidecar (not one binary); Debian's own `libonnxruntime` 1.13 (too
  old for the binding, and it would grow the image).
- Why the module is a dependency and not copied code (AGENTS.md §8):
  it is 420 KB of generated C headers plus a C shim; copying it would
  mean maintaining ONNX Runtime's ABI table by hand.

Default detector: **YOLO26n** (Ultralytics, COCO 80 classes, 2.4 M
parameters), the ONNX export published by Hugging Face's
`onnx-community` (9.9 MB, LFS SHA-256 published by the host). It is
the newest small Ultralytics model and needs no separate box
filtering. Expected cost at 640x640 on the NAS (4 cores, AVX2): some
tens of milliseconds a picture; not measured here.

#### Speech: a Piper voice run by sherpa-onnx's command-line program, v1.13.8, as a child process

- Piper voices are small VITS models that run in real time on a CPU,
  but they take phonemes, not text, and turning text into phonemes
  needs espeak-ng, a C library with its own data. sherpa-onnx
  (Apache-2.0, k2-fsa, very active) publishes prebuilt programs for
  Linux x86_64 and aarch64 that contain ONNX Runtime and espeak-ng,
  and publishes every Piper voice packed with the espeak-ng data it
  needs. GitHub publishes the SHA-256 of each file.
- Run as a child process (`sherpa-onnx-offline-tts … "text"` writes a
  WAV file): no cgo, nothing linked, a crash cannot hurt the
  recorder, and nothing is added to the image.
- **v1.13.8 on purpose.** From v2.0.0 (2026-10-23) sherpa-onnx
  removed espeak-ng and `--vits-data-dir` is ignored; Piper voices
  then need a phonemizer from outside. v1.13.8 (2026-09-10) is the
  last release that does the whole job.
- Not chosen: Piper's own program (the 2023 build of an archived
  repository, no published checksums); running the voice in the
  worker through ONNX Runtime (would need a second C binding, to
  espeak-ng); a model that takes plain characters (Supertonic: four
  models and about 260 MB, a pipeline we could not test here;
  MMS-TTS: poor English).
- Default voice: `en_US-ryan-medium` (22.05 kHz, male, clear).
  English only.

#### Worker process

`raikada worker detect` is the recorder's own binary started by the
recorder with pipes on stdin and stdout. The recorder attaches to
each camera's stream as one more reader (as the HLS muxer does),
sends the compressed video down the pipe, and the worker does
everything costly: decoding with the libav already in the binary,
motion gating, inference. Tracking and events stay in the recorder,
in plain Go, so they survive a worker restart and are tested without
cgo.

- It watches every camera: the low-resolution stream where the camera
  has one, otherwise the keyframes of the main stream.
- It never stands in the way of recording. The reader only copies a
  unit into a short queue and returns; a full queue drops video until
  the next picture that can be decoded on its own. The worker runs at
  low priority on at most half the processor threads (4 at most) and
  skips pictures when it cannot keep up. It is not throttled by how
  far recording has fallen behind (see the table above).
- A worker that stops is started again, with a growing wait; after
  five failures in ten minutes the card says so and it is tried every
  five minutes.
- An event carries what was seen (`LocalDetectionPayload`) and the
  best picture of the object, kept beside the event's other pictures
  as kind `best` and given on the event as `best_snapshot_url`.
- Every number is a constant in code: how often a picture is
  examined, what counts as motion, the scores, when an object counts
  as standing still, when an event is due. A parked car that was
  there when detection started raises nothing until it drives off.

#### Where the build departs from the design, and why

- **Archive checks are stricter.** Besides the listed ones, an
  install refuses a member written through a link, follows every
  link after unpacking and refuses one that ends outside the folder
  (two links can each look fine and escape together), and refuses a
  member named `manifest.json`. A hard link, device or pipe is
  refused only in the part of an archive that is kept: one in a part
  that is dropped is never written, and a real archive may carry one
  there. Names that leave the folder and the two size limits (20,000
  members, 1 GB unpacked) apply to every member.
- **Download errors name only the catalog address's host.** GitHub
  and Hugging Face redirect to signed addresses; those never reach a
  message, the log or the `failed` text. A download with no byte for
  60 seconds is given up.
- **`[1,N,6]` is always read as rows of box, score, class.** A
  transposed YOLO output of a model with exactly two labels has the
  same shape and would be misread. No entry of the catalog has two
  labels.
- **A track unmatched for 35 seconds is dropped whatever happens.**
  The design dropped it only when an examined picture lacked it; when
  motion stopped first it would have stayed "in view" for hours.
- **A camera's own time is trusted only within 2 seconds of the
  recorder's clock.** A camera clock hours off would otherwise make
  the once-a-second sweep drop every track.
- **One report per camera and kind in 10 seconds, and the rest are
  not raised later.** A second person arriving with the first is in
  the first event's `others`. Five people together are one event,
  not five over 50 seconds. (Since decision 18 the 10 seconds are
  counted per sort of thing, so a knife and a backpack three seconds
  apart are both reported.)
- **After 10 seconds of silence from a camera, what is seen when it
  returns counts as already there,** so a reconnect raises nothing
  for a parked car.
- **A picture that is replaced before the detector reaches it gives
  no result;** it is only counted as skipped. The card's "cannot
  keep up" note is: over the last minute more than half the pictures
  with motion were skipped.
- **Events and pictures are stored off the loop that reads the
  worker,** through a queue of 64; a full queue drops the event and
  logs it. A slow database cannot hold detection up, and detection
  cannot pile up memory.
- **The models folder** is `<identityDir>/models`; with no identity
  directory set it is `identity/models` beside the configuration
  file, the same fallback the identity itself uses.
- **The card exists even when the service cannot be built** (no data
  directory): it then cannot be switched on and says why.
- **Inside the worker:** ONNX Runtime's idle threads sleep instead
  of spinning and its telemetry is off; libav logs only fatal errors,
  so standard error carries the worker's own sentences; on Linux the
  worker is killed when the recorder dies (`Pdeathsig`).
- **Keyframes are recognised by the recorder's own loop,** not
  mediacommon's `IsRandomAccess`, which panics on an empty NAL unit.

#### What is verified, and what only against stand-ins

Nothing was downloaded while this was built: that needs the owner's
go-ahead. Three tests (`TestRealCatalog`, `TestRealDetector`,
`TestRealVoice`) use real files from a shared cache and skip, saying
why, while it is empty. Filling it takes about 130 MB, once, by
running all three with `RAIKADA_TEST_DOWNLOAD=1` in the development
image:

```
RAIKADA_TEST_DOWNLOAD=1 go test -count=1 -run TestRealCatalog ./internal/modellib/
RAIKADA_TEST_DOWNLOAD=1 go test -count=1 -run TestRealDetector ./internal/detect/worker/
RAIKADA_TEST_DOWNLOAD=1 go test -count=1 -run TestRealVoice ./internal/tts/
```

`TestRealCatalog` fetches the four catalog entries. `TestRealDetector`
also needs one street picture (139 KB) that is not in the catalog, so
it must run once with the variable set too; without it that test
skips even when the catalog entries are cached. After that the three
run without the variable.

| Part | Verified by tests | Only against stand-ins, or not at all |
|---|---|---|
| ONNX Runtime in the worker | real runtime 1.31 (the Go module's own linux/arm64 copy) running a real, small graph in `raikada-godev`, also end to end: the worker as a real child process fed through a real stream, giving one stored `person` event with its `best` picture | the PyPI x86_64 build on the NAS's processor |
| YOLO26n | decoding of its expected layout with made-up tensors | the real weights, their real output layout and accuracy, until `TestRealDetector` runs; speed on the NAS |
| Catalog addresses, checksums, archive layouts | the install code on generated archives | all four real downloads, until `TestRealCatalog` runs. The checksums were read from the hosts' own metadata on 2026-12-02 and not yet confirmed against the files |
| Video decoding | real H.264 and H.265 (the repository's two placeholder clips), MPEG-4 with motion | a live camera's stream; cameras without a low-resolution stream at real keyframe spacing |
| Reading camera streams | a stand-in path with real stream types | a running recorder with cameras |
| Tracking | scripted sequences | real scenes (the constants are first guesses) |
| Speech engine | exact arguments and WAV handling against a stand-in program | the real program and voice, until `TestRealVoice` runs |
| Camera loudspeaker | a stand-in talker; the G.711 path itself is existing, tested code | any real camera |

#### Deliberately left out

- **Upload your own model, browsing, tabs, speed ratings, benchmarks,
  a signed remote index, other detectors and voices.** Owner: bare
  minimum. Adding an entry later is data in `Builtin()`.
- **Settings of any kind** for detection or speech (cameras, zones,
  thresholds, voice, speed).
- **Region-based detection** (crops around motion). The whole picture
  of the low-resolution stream is examined; simpler, and adequate at
  640 px.
- **Local motion as a recording trigger.**
  `internal/motion/local_detector.go` is the scaffold for that and
  stays as it is: feeding the motion controller means changing how
  recording modes are driven, which is not this step. The worker's
  motion gate only decides when to run the detector.
- **Throttling on recording lag, hardware detection,
  GPU/OpenVINO/Coral/Hailo variants.**
- **Merging with a camera's own person events.** A camera that
  detects people itself and local detection will both raise `person`;
  they differ in `source`. Smart notifications group them.
- **Showing the best picture or boxes in the client, and giving it to
  `get_event`.** It is stored, served and on the event; using it is
  later work.
- **`package` events** (COCO has no parcel class), faces, plates,
  audio, search: later steps.
- **Resuming a broken download, disk-space checks.** Files are at
  most 67 MB; a failure is reported and retried whole.
- **Languages other than English for speech; choosing a voice.**
- **A live detections API or overlay.**

### 15. Notes per segment, tiered retention, footage search (2026-12-02)

**What is built.** The recorder keeps a small record for every
recorded segment file, removes footage with nothing in it sooner when
one switch is on, and lets people and the assistant search the
records. Nothing in the recording code changed.

**What a record holds, and where it comes from.** One row of
`footage_segments` per segment file (migration 0038,
`internal/store/footage.go`): how much of the segment local detection
watched, the share of that time with movement, the objects seen moving
with counts, the events that fell in it with counts, up to eight
"moments" worth opening the player at, a class, and a short written
description. It is put together from three things that already
existed:

- Local detection (decision 14) now reports every picture it examines
  through one callback: the camera, the time, whether there was
  motion, and the objects in view.
- The `events` table gives the events.
- Segments are found the way retention already finds them, by listing
  the recordings directory once a minute. This also finds files closed
  by a crash, and it leaves the media pipeline alone.

A segment is one hour by default, so a record carries moments inside
it and search opens the player at a moment, not at the start of the
hour.

**Why minutes are stored.** What detection saw is summed up per camera
per minute in `footage_minutes` and written every minute. If it were
only held in memory, a restart in the middle of a segment would lose
the movement seen so far, and the segment would look quiet when it was
not. With the minutes on disk, the closed file is summed up from them
at the next pass. Minutes are kept two days.

**The classes.** First rule that fits:

1. `interesting`: an event other than `motion`, `camera_online` and
   `camera_offline` fell in it (person, vehicle, animal, package,
   doorbell, line crossing, tamper, a bookmark, a talk, any custom
   type), or local detection followed a moving object. A parked car
   does not count; the car arriving does.
2. `unknown`: local detection watched less than 90% of its minutes.
   Nothing can be said about it.
3. `motion`: a `motion` event, or a minute with movement.
4. `quiet`: otherwise.

**The fail-safe rule.** Only a record that is final and says exactly
`quiet` or `motion` can ever shorten a segment's life. `unknown`,
`interesting`, no record, a record that is not final, a record that
cannot be read, and any error all mean the segment is kept exactly as
before. So with local detection off, or its worker down, or a camera
it does not watch, nothing is removed early. Before removing a
segment the pass counts its events again, so an event or a bookmark
added after the record was made keeps it (and marks it interesting).
Footage a clip or an investigation holds is never removed, and until
the list of holds has loaded everything counts as held.

**The tiers and floors.** One switch on the Storage screen, "Keep
interesting footage longer" (`retention_keep_interesting`, off by
default). While it is on, under a policy that keeps footage for R:

| Class | Kept for | Never less than |
|---|---|---|
| `interesting`, `unknown`, no record | R | R |
| `motion` | R / 2 | 2 days |
| `quiet` | R / 4 | 1 day |

With R of 14 days that is 7 days and 3.5 days; with R of 2 days only
footage where nothing happened goes early (after 1 day); with R of
1 day or less nothing is removed early. Nothing younger than one day is ever
removed by this pass. When a volume is nearly full (decision 1) and
the switch is on, footage with nothing in it is taken first, then
footage with only movement, then the oldest of the rest; the rules of
decision 1 (the file being written, holds, the newest hour) hold as
before. With the switch off neither code path is entered. The
fractions and floors are constants: the owner asked for as few
settings as possible, so there is one switch and no numbers to set.
Each pass that removes something writes a `storage.tier_cleanup` audit
entry and the `retention_tiers_last_*` settings the Storage screen
shows. The audit rule "retention changed shortly before footage was
removed" counts switching this on as a retention change and
`storage.tier_cleanup` as a removal.

**Descriptions.** A segment waits for a description when its class is
`interesting`, because local detection followed a moving person,
vehicle or animal in it or because an event that is more than motion
fell in it, and it ended within the last day. A segment in which
something only moved, or nothing happened, or that was not watched
enough to say (`motion`, `quiet`, `unknown`), is never described and
never sent; nor is one that is interesting only because the assistant
spoke in it (decision 16; at first every segment that had any
activity was described). While the AI assistant is on, the recorder
has the assistant's model look at up to six frames of such a segment,
taken at its moments (those of a person, vehicle, doorbell and the
like before those of plain motion), and write two to four sentences
about what they show (`internal/api/footage_describe.go`). The owner asked for as few
settings as possible, so this has no switch and no card of its own:
it runs whenever the assistant is on, and it stops when the assistant
is switched off. The frames are sent to the provider the owner
connected, under the owner's key; the assistant's card says so. Each
call is in the audit log as an `ai.session.started` /
`ai.session.ended` pair with task `footage` (actor
`footage:<model>`), and the frames are in the viewing log as
`frames.accessed` by that actor.

The recorder does not track or limit what this costs (decision 9).
What bounds it is fixed in code: one description at a time, six
frames each at 768 pixels, low effort, two seconds between two
descriptions, at most 200 segments waiting (the oldest beyond that
are dropped, with one log line), three tries a minute apart and then
the segment is left without a description. A refusal is not tried
again. Descriptions never change a segment's class: retention follows
only what detection and events reported, so it can be tested without
a model and a model's mistake cannot delete footage.

**Search.** `GET /v1/footage/search` (permission
`recording.playback`, because a description says what footage shows),
a "Footage" tab on the client's Search screen, and an assistant tool
`search_footage` all read the same query: time range, cameras, kinds
(person, vehicle, animal, motion or an event type), least movement,
and words. Only segments that had activity (movement, a moving
object or an event) are results, described or not; decision 16 did
not change search. The
assistant's instructions now tell it to use this to find the time
before it decodes frames.

**Words are searched with SQLite FTS5, not embeddings.** The spec
asked for CLIP embeddings from the model library and a vector search.
Built instead: the written descriptions, together with the labels and
kinds of what was seen, in an FTS5 table with the `porter` stemmer
("walking parcels" finds "walks to the door carrying a parcel"). The
reasons: the assistant's model already describes pictures better than
a small embedding model would match them; FTS5 is in the SQLite build
the recorder already ships, so there is no model to download, no
vector index and no new dependency; and a result can show the
sentence that matched, which a person can check. What a person types
reaches the search only as quoted words, so search syntax in it does
nothing. The cost is that footage is found by words only once it has
been described, which needs the assistant on and, since decision 16,
more than motion in the footage; kinds, events and movement are
searchable without it.

**No new dependency.** No Go module and no npm package was added.
FTS5 is compiled into the SQLite driver the recorder already uses;
the records are built by a new package, `internal/footage`, that only
reads (detection's callback, the `events` table, a directory listing)
and never writes under the recordings directory; the tier pass is one
more sweeper in `internal/retention`. `internal/stream`,
`internal/recorder` and `internal/recordstore` are unchanged.

**When things go wrong, the record leans towards keeping.** These are
the cases where the code had to choose, and each choice is the one
that cannot delete footage that should have stayed:

- The minutes are written to the database once a minute. If a write
  fails, records are still made in that pass but none is made final,
  because the minutes still in memory would be missing from it.
- While the database cannot be written, up to 180 minutes per camera
  wait in memory. Beyond that the oldest are dropped and the dropped
  range is remembered; a segment overlapping it that would come out
  `quiet` or `motion` is written as `unknown`.
- A closed file's record is final two minutes after its last write.
  Until then it can still change and cannot shorten the file's life.
- The switch is on only when the stored value is exactly `true`. A
  value that cannot be read is off.
- Before the tier pass removes a file, the record must be final, be
  about that file (same path, same camera, same start), and the file
  must be a closed, regular file that no clip or investigation holds.
  A policy that cannot be read, a listing that fails or an event
  count that fails each mean nothing is removed for that camera or
  segment in that pass.
- The tier pass runs every 30 minutes and looks only at cameras that
  are switched on. Footage of a camera that is switched off is left
  to the existing age-based passes.
- When the pass is cut short after it removed something, the audit
  entry and the `retention_tiers_last_*` settings are still written.
- Records are removed with their file, and any record older than 400
  days is tidied away.

**Descriptions at the edges.** A record with no moments still gets
frames, spread evenly over the stretch, so it does not use up its
three tries on a request with no times. A segment whose camera or
footage is gone is skipped, not retried. A failure to start the call
at all (no connection, no key) is not counted against the segment;
the loop waits a minute and the segment stays waiting. A description
is at most 600 characters. When the model says the frames show
nothing happening, the record is `done` with an empty description.

**Known limits.**

- *Late bookmarks and a full disk.* The tier pass counts events again
  before it removes a file, but the disk-full order uses the classes
  as stored. A quiet segment that got a bookmark after its record was
  made is still among the first to go under disk pressure until a
  tier pass has looked at it, and the tier pass only looks at
  segments past their tier age. Only segments that ended more than a
  day ago are taken ahead of the queue. A clip or an investigation
  holds footage against both passes; a bookmark alone does not.
- *A `motion` event that arrives after the record is final* does not
  move a quiet segment to `motion`. Only interesting event types are
  counted again.
- *The moment of a minute* is fixed when the minute is first written.
  If the minute was written with only motion in it and an object
  appears later in the same minute, the moment stays at the motion.
  A moment can be up to a minute off.
- *A half-typed word.* The last word typed matches as the start of a
  word after stemming, so "tru" finds "truck", but a half-typed
  inflected word such as "carryi" may not find "carrying" until it is
  finished.
- *Shutdown.* The minutes in memory are written for up to two seconds
  when the recorder stops. If that fails they are lost, and the
  segment reads as not fully watched, which is `unknown`.
- *An assistant that is on but has lost its connection.* Each
  one-minute retry decodes frames and logs them as viewed before the
  call that then cannot start, so the viewing log can show frames
  that were never sent.

#### Deliberately left out

- **Motion search in a region, and heatmaps.** The detection worker
  reports one motion flag per picture, not where. A region search
  needs a grid from the worker and a drawing tool in the client; it
  is its own step.
- **Embeddings (CLIP).** See above.
- **Describing footage older than a day when this first runs, and
  describing again.** A backlog of weeks would be hundreds of calls
  nobody asked for.
- **Letting a description change a segment's class.**
- **Tiers per policy or per camera, and tier lengths as settings.**
- **A switch, a card, limits or usage figures for descriptions.**
- **Changing the two existing age-based deletion passes.** Tiers are
  a third pass that only ever removes sooner what those would remove
  later.
- **A status endpoint for the description queue.** A search result
  says `waiting` per segment.
- **Hooking the recorder's segment-complete callback.** Listing the
  disk finds closed files too, also after a crash.

### 16. Only more than motion goes to the assistant; repeats are debounced (owner, 2026-12-03)

The owner asked for it:

> "We should only elevate footage to the assistant if it's flagged as
> something more than motion to the camera and we should debounce the
> events by a certain amount of time so cameras that issue hundreds of
> motion events for bugs and shadows don't bother the AI assistant"

This replaces "watches every event" in the spec, "every event that
would send a notification" in decision 11 and "a segment that had
activity is described" in decision 15.

**Where the recorder calls a provider without being asked.** These
are all of them, found by following every caller of `runAIStructured`
and `runAITask`. A person's chat is not in scope: a person can still
ask the assistant about motion.

| # | Call | What was sent before | Now |
|---|---|---|---|
| 1 | Footage description (`footage_describe.go`, task `footage`) | up to six frames of every final segment that had any activity, including class `unknown` and `motion` | only elevated footage |
| 2 | Triage (`auto_triage.go`, task `triage`) | every 120 second window with a person, vehicle, doorbell, line_cross or tamper event, and every audit anomaly, one of which is "a camera went offline" | the rule, then the debounce; the camera-offline anomaly is no longer triaged |
| 3 | Investigation (`auto_investigate.go`, task `investigation`) | only incidents triage scored 70 or more | unchanged: it only follows 2 |
| 4 | Smart notification decision (`smart_notifications.go`, task `notifications`) | every event with a matching subscription except bookmark and talk, motion included | the rule, then the debounce |
| 5 | Guard turn after an urgent notification (`smart_notifications.go`) | only after the model decided `send_now` and `high` | unchanged: it only follows 4, and a repeat never starts one |

Nothing else calls a provider on the recorder's own initiative. The
connection check and the model list are a person's act on the
Extensions page, and speech is made on the recorder.

**The rule.** One small package, `internal/elevate`, holds it, and
every call in the table uses it; none restates it.

- An **event** is more than motion when its type is anything but
  `motion`, `camera_online` and `camera_offline`, and the assistant
  did not make it itself (source `ai`; today that is what it said
  through a camera). The second half is there so the assistant cannot
  set itself off. This is the test retention already used for
  "interesting" (`store.FootageEventInteresting`) with the source
  check added; `store.CountElevatedEvents` is the same rule in SQL,
  and a test holds the two together.
- A **segment** is elevated when its class is `interesting` and that
  is so because local detection followed a moving person, vehicle or
  animal in it (or a bag, a knife or a bat: the labels that raise an
  event, decision 18), or because an event that passes the rule fell
  in it. Things that are only noted (a chair, a bottle) never make a
  segment elevated.
  Class `motion`, `quiet` and `unknown` are never elevated. A segment
  that is interesting only because the assistant spoke in it is not
  elevated.

The rule is a ceiling. A call may be narrower: auto investigations
keeps its fixed list of five kinds (decision 8) and also requires the
rule, and smart notifications still never holds a `bookmark` or a
`talk`, which a person made in the client.

Retention classes do not change in any case. A segment the assistant
spoke in is still `interesting` and kept as long; it is only not
sent.

**The debounce.** `internal/elevate/debounce.go`. An *occurrence* is
one thing going on at one camera: an event the assistant was asked
about (the leader) and the repeats that follow it. The key is the
camera and the event type. An event is a repeat when it arrives less
than `Quiet` after the last event of the occurrence and less than
`Longest` after its first. Times are the recorder's clock, never a
camera's. Two fixed constants:

- **`Quiet` = 3 minutes.** It bridges the pauses of someone who is
  still there. Cameras re-arm 30 to 60 seconds after an event, and
  local detection raises a new event when a person who stood still
  for a minute moves again, or when its tracker loses and finds them.
  A person at the door for five minutes, setting the camera off again
  and again, is one occurrence and one call. (Since decision 19 it is
  also one event: the same two constants decide which reports join an
  event, so the debounce seldom has anything left to do.) A new visit four or ten
  minutes later is more than three minutes after the last event, so
  it is a new occurrence and is looked at afresh.
- **`Longest` = 10 minutes.** It caps an occurrence. A camera that
  never stops is looked at again every ten minutes: six calls an hour
  per camera and kind in place of one per event. Someone still there
  after ten minutes gets a second look. Without the cap, one decision
  "not worth sending" could mute a camera for as long as it keeps
  firing.

What this costs, plainly: inside one occurrence a different visitor
of the same kind at the same camera is not looked at separately. A
shorter quiet period costs more calls; a longer one hides more. The
cap bounds it.

**A doorbell press is never debounced.** A person pressed it and is
waiting. Because the key includes the type, a press is not swallowed
by an occurrence of another kind (a person event a moment before);
and because doorbell is exempt, it is not swallowed by an earlier
press either. Two presses are two calls.

**What changes at each call.**

- *Footage descriptions* use the rule and are not debounced: one call
  per elevated segment is already one per stretch of time. The
  describer checks the rule again before it reads any frame; a record
  that does not pass is marked as not to be described, with no frame
  read, no provider call and no entry in the viewing log. That check
  runs whether the assistant is on or off, and it is what clears the
  records the version before had already queued (200 at most). The
  six frames go to the moments of a person, vehicle, doorbell and the
  like when there are any, before the moments of plain motion.
- *Auto investigations.* The test is the fixed list of five kinds
  and the rule (`autoKeeps`), so a person event with source `ai`
  would not count either. A repeat that arrives while an incident is
  being collected joins it, as context for the one triage call that
  incident already costs. A repeat that would start a new incident
  is dropped: no incident, no triage, no investigation. The event
  itself stays in the events table. (That was written when every
  report was its own event. Since decision 19 most repeats join the
  event that is already there and never reach this step; it still
  covers what is left, such as the first report after a restart.) An event already in a stored
  incident still counts towards its occurrence, so after a restart
  its repeats are not triaged as new. Nothing is debounced while the
  assistant is off, and the occurrences belong to one run of the
  card: switching it off and on forgets them.
- *Smart notifications.* The dispatcher holds only events that pass
  the rule. An event that does not pass, with a matching
  subscription, is stored and sent exactly as with smart
  notifications off (the same bytes, at the same time), and the
  decision log gets a `passed` row with no model and the reason
  "Sent as usual: motion and camera online or offline events are not
  shown to the assistant." No audit entry is written for it: the
  assistant did nothing and the notification went as subscribed. The
  worker checks the rule a second time, so an event offered to it
  some other way still cannot reach the provider. A repeat follows
  the leader's decision without a call, a snapshot read or a viewing
  log entry: if the leader was suppressed, the repeat is suppressed;
  if the leader was sent or is waiting, the repeat joins that
  notification, which keeps its own title, summary, urgency and
  model. If the notification has already gone out, nothing more is
  sent, except to a target the first message never reached. The
  repeat's row in the decision log has no model, no title and no
  summary, the urgency of the decision it follows, and a reason that
  names the leader's kind and time ("A repeat of the Person event at
  14:02:11 on this camera; it joins that notification and the
  assistant was not asked again."); its audit entry
  (`ai.notification.suppressed` or `.grouped`) has the actor
  `notifications` with no model and the attribute `repeat_of`, the
  leader's event id. A repeat never starts a guard turn. Only a
  decision the model made starts an occurrence: when the leader fell
  through to the ordinary notification (the model failed, was late or
  refused), the next event asks again. A repeat is checked before the
  "waited too long" test, because joining needs no model time and a
  repeat of something the model chose not to send must not go out
  only because it queued. When the leader's decision or its
  notification can no longer be found, the repeat is put to the model
  like any other event. When the repeat's own held notifications had
  already gone out at the 15 second limit, its row is `passed`.
  The text the model gets changed to match: "Recent events" lists
  only events that pass the rule (read in pages of 500, four at most,
  so a flood of motion cannot push the last 30 elevated events out),
  and "Not sent" lists only what the model itself suppressed, not the
  repeats that followed.
- *The prompts* say what the model is and is not shown. The triage
  prompt no longer lists a camera going offline among the audit
  anomalies and no longer tells the model how to treat plain motion;
  both it and the notification prompt say that a camera's repeats
  are shown once, so the model judges what is going on and not only
  the first event. The three cards on the Extensions page say the
  same in their summaries.

**Fail safe.** A notification the owner subscribed to goes out unless
a decision of the model, or a repeat following one inside its
occurrence, says not to. Every failure still ends in the ordinary
notification, and the 15 second release of decision 11 is untouched.
Notifications for plain motion and for online and offline can no
longer be suppressed or delayed by this feature at all. The
occurrences are kept in memory: a restart, or switching the card off
and on, forgets them, so the next event asks the model. That is one
extra call and never one fewer notification.

**The camera-offline anomaly is no longer triaged. The owner can
reverse this.** The audit analysis reports "a camera went offline",
and auto investigations used to triage every audit anomaly. That
anomaly is built from nothing but camera-offline events, which the
rule never elevates, and a camera that drops in and out would
otherwise be triaged every 15 minutes. So the triage of it is
skipped (`checkAnomalies`). The anomaly still appears in the audit
analysis a person or the assistant's chat reads; only the unasked
call goes. The other audit anomalies (sign-ins, bursts of failures,
a retention change before footage was removed) are not camera
activity and are triaged as before. The owner did not ask for this
in so many words; it follows from his rule, and it is one condition
to take out again.

**No settings, no migration.** The kinds, the three minutes and the
ten minutes are constants in one file. No table, column, index,
endpoint or wire field was added; a `SmartDecision` without `model`
already meant "the assistant was not asked", and now also covers
"not shown by rule" and "a repeat". No Go module and no npm package
was added.

#### Deliberately left out

- **A setting** for the kinds, the quiet period or the cap, and any
  per-camera override. The owner wants the fewest settings.
- **Stored debounce state.** Memory is enough: losing it costs one
  extra call after a restart and can never lose a notification.
- **A debounce in the dispatcher.** A burst larger than the worker's
  queue (64) while the leader's call is still running goes out as
  ordinary notifications, as before. Elevated kinds do not arrive at
  that rate; local detection reports at most once per camera and sort
  of thing per 10 seconds, and repeats join one event (decision 19).
- **A "repeated N times for M minutes" line** in the triage or
  decision text. The decision text already lists the recent elevated
  events.
- **Collapsing ordinary motion notifications.** With a motion
  subscription the owner gets what he subscribed to, exactly as with
  smart notifications off. Subscriptions already have severity and
  quiet-hours filters.
- **Any change to the investigation step, the guard tools, a
  person's chat, or search.** The investigation of an elevated
  incident may look at whatever a guard would.
- **A debounce or a smaller model for descriptions.** (Decision 17
  later ruled a second model out everywhere.)
- **Animal and package events starting an incident.** The shared
  rule allows them; the owner's fixed list for incidents does not,
  and widening it would send more, not less.
- `internal/stream`, `internal/recorder`, `internal/recordstore`,
  retention and the class rules are untouched.

### 17. One model for everything (owner, 2026-12-03)

The owner asked for it:

> "I only want to use one model for everything. if I selected opus,
> never use haiku."

Until now triage (scoring an incident, decision 8) ran on a second,
smaller model that the recorder picked by itself when a connection
was added (decision 13): `claude-haiku-5-5` on a Claude connection.
The owner chose a model on the card and the recorder then used
another one for part of the work without saying so. That is removed.
This replaces the spec's "a connection and model per task" and "a
cheap model triages", and the parts of decisions 8, 9 and 13 that
named a triage model.

- **One function says which model a call uses**:
  `aiModelFor(purpose, assistant)` in `internal/api/ai_model.go`. The
  purposes are chat (plain or inside a case), triage, investigation,
  notification (the decision about an event, and the guard turn after
  an urgent one) and footage (describing recorded footage). For every
  one of them the model is the one chosen on the AI assistant card.
  Every place that calls a provider reads its model and effort from
  this function and from nothing else, and one test drives each path
  once and checks the model that was asked for.
- **Effort.** The card's effort is used for every call but one:
  describing footage always uses `low`. That is one call per stretch
  of footage, in the background, where being quick matters more than
  depth. It is the only fixed effort, and it is written in that one
  function. Triage used to send no effort to the small model; it now
  sends the card's, like the investigation that follows it. Its
  two-minute timeout stays.
- **What was removed**: the function that chose a triage model, the
  list of small models per provider, and the reading and writing of a
  triage model on a connection. Card and prompt texts no longer
  mention a small or fast model.
- **The column `ai_connections.triage_model` stays in the table,
  unused.** Migration 0037 is released and is not edited, and nothing
  is gained by a migration that drops a column. A row written by
  v1.17.3 with a value in it still loads; new rows do not name it.
- **`triage_model` on an incident stays on the wire**
  (`GET /v1/ai/incidents`). It is a record of which model scored the
  incident, and old incidents truthfully say the small one. From now
  on it is always the assistant's model. Audit actor ids keep the
  form `<task>:<model>`; `triage:<model>` now carries the assistant's
  model.
- **A test reads the source**: no non-test file of the recorder's AI
  code names a small model or a triage model, apart from the three
  files that hold the incident's record.

**One exception is announced and not built.** The owner wants the
live voice at a doorbell to use the provider's quickest model, where
a pause of seconds is worse than a plainer answer. That is a later
pass. It will be one more purpose and one more case in `aiModelFor`;
model choice goes nowhere else.

**Amended by decision 22**, which builds that exception: a live
spoken turn at a camera, on an Anthropic connection, uses
`claude-haiku-5-5`. It is the only one.

What it costs: triage runs once per incident on the larger model, so
it is slower and dearer than before. The owner chose that knowingly;
the recorder does not count cost (decision 9).

### 18. Local detection follows all 80 labels (owner, 2026-12-03)

The owner asked for it:

> "add all of those labels and simplify the label UI"

The detector (YOLO26n, decision 14) knows 80 kinds of thing. Local
detection followed 13 of them: a person, six vehicles and six
animals. It now follows all 80. This replaces "raises person, vehicle
and animal events" in decision 14.

**One table.** A new package, `internal/labels`, holds what the
recorder knows about each label: its kind (`person`, `vehicle`,
`animal`, or `object` for everything else), whether a new or newly
moving one raises an event, and its name in plain words ("Potted
plant"; four are not just the label with a capital: TV, Phone, Hair
dryer, Ball). Nothing else restates it. It is fixed in code; there is
no setting and no per-camera list.

| Kind | Raises an event | Labels |
|---|---|---|
| person | yes | person |
| vehicle | yes | bicycle, car, motorcycle, airplane, bus, train, truck, boat |
| animal | yes | bird, cat, dog, horse, sheep, cow, elephant, bear, zebra, giraffe |
| object | yes | backpack, handbag, suitcase, knife, baseball bat |
| object | no (noted only) | traffic light, fire hydrant, stop sign, parking meter, bench, umbrella, tie, frisbee, skis, snowboard, sports ball, kite, baseball glove, skateboard, surfboard, tennis racket, bottle, wine glass, cup, fork, spoon, bowl, banana, apple, sandwich, orange, broccoli, carrot, hot dog, pizza, donut, cake, chair, couch, potted plant, bed, dining table, toilet, tv, laptop, mouse, remote, keyboard, cell phone, microwave, oven, toaster, sink, refrigerator, book, clock, vase, scissors, teddy bear, hair drier, toothbrush |

24 labels raise an event (1 + 8 + 10 + 5); 56 are noted only; 80 in
all.

**Why these raise and those do not.** An event is for what a guard
would turn his head for. Something alive or driving always is. Of
things, only what is brought in or left behind (a backpack, a
handbag, a suitcase) and what can hurt (a knife, a baseball bat).
Furniture, fixtures, street furniture, appliances, tableware, food,
sports gear and desk things sit in view all day or come and go with a
person who raises the event anyway; a "laptop" event every time a lid
opens, or a "chair" event every time the detector flickers, is the
noise the owner asked to be rid of. They are still followed, so they
show in what detection sees now and, when one is moved, on the
footage record where it can be searched ("chair", "bottle"). A noted
thing that never moves is on no record, exactly as a parked car is on
none today. Stated cost: a knife in a kitchen raises a Knife event
beside the Person event each time someone cooks in view.

**What changes.**

- *The tracker* asks the table. Whether two detections can be the
  same thing is decided by the label's family: the kind for a person,
  a vehicle or an animal (a pickup the model calls `car` in one
  picture and `truck` in the next is one vehicle), and the label
  itself for an object (a cup is never a bowl, and a cup on a table
  does not hide the table). A noted thing is followed like any other,
  becomes stationary, and is listed in what detection sees now; it
  never raises an event whatever it does.
- *A new event type, `object`* (migration 0039), display name
  "Object", kept as long as a person event. The event's `label` says
  which thing ("backpack"). A notification subscription can name the
  type. If an operator already made a custom type with that id, it is
  left as it is.
- *The card's count* ("objects in view") counts only things that
  raise an event, so it is not the furniture.
- *Footage records* (decision 15) list every moving thing with its
  kind and count, noted ones included; that is what makes "chair"
  searchable. Only a moving thing that raises an event makes a minute
  count towards class `interesting`. A minute in which only a noted
  thing moved is a motion minute. No footage is classed lower than
  before: every label v1.17.3 followed still raises.
  `GET /v1/footage/search` accepts `kind=object`.
- *What reaches the assistant unasked* (decision 16). An `object`
  event is more than motion and may be put to the assistant. A
  segment is elevated for its objects only when one of them raises an
  event (`elevate.RaisingObjects`). When the assistant is asked what
  detection sees at a camera, it gets everything followed, noted
  things included: that is what a guard looking at the screen sees.
- *Auto investigations are not widened.* The kinds that start an
  incident stay person, vehicle, doorbell, line_cross and tamper
  (decision 8). A bag or a knife almost always comes with a person,
  who starts the incident. This is the owner's list and it is his to
  change: adding `object` would be one word in `autoEventKinds`.
- *Load.* The worker already decoded all 80 classes and already runs
  again every 10 seconds while its last run found anything. Only the
  tracker has more to do, and that is a few dozen boxes.

**The simpler label UI** is in the client: one chip per event that
names the thing ("Dog", "Backpack"), never a kind and a label side by
side; one row of choices (All, People, Vehicles, Animals, Objects,
Motion, Other) with a small box to find a specific thing by typing.
There is no endpoint that lists the labels: the client names a thing
from its label by the same rule as `labels.Name`.

### 19. One event per occurrence, improved at each step (owner, 2026-12-03)

The owner asked for it:

> "I want to make sure events are going through the different
> escalations properly and being improved at each step instead of
> having one event get created as a motion event from the camera, a
> person from the yolo model, and then a third event with a
> description from the assistant. All of those would just be noisy."

Until now every report was its own event: the camera's motion report,
local detection's "person" a second later, and the assistant's
judgement somewhere else again. This replaces that, in decisions 11,
14 and 16 and in the earlier design of the debounce ("the event
itself stays in the events table" for every repeat).

**The idea.** An event is one occurrence at one camera. The first
report of it creates the row. Later reports of the same occurrence
(the camera's own motion or person report, local detection's finding,
the assistant's judgement) update that row: its type can only move up
(motion to person, vehicle, animal or object), and each step is added
to an ordered trail on the event. An update is published on the same
bus as a new event, marked with what changed. One row in every list;
one notification per target.

**Which reports are the same occurrence.** `internal/elevate/sighting.go`
holds the rule (`Join`). The sighting types are `motion`, `person`,
`vehicle`, `animal` and `object`; motion ranks below the four named
ones, and a type never moves down. A report is compared with the
events still open at its camera. An event is open while its latest
report is less than `Quiet` (3 minutes) old and its first less than
`Longest` (10 minutes) old. All times are the recorder's clock, never
a camera's.

1. A report that is not a sighting is always its own event: a
   doorbell press, a line crossing, tampering, a package, a bookmark,
   a talk, a camera going offline or coming back, any custom type.
2. A report that names a thing joins an open event of the same type
   (for `object`: and the same label). Otherwise it upgrades an open
   motion event that began less than `UpgradeWithin` (30 seconds)
   before. Otherwise it is a new event. A person while a vehicle
   event is open is a second event: different kinds of thing are
   different events.
3. A motion report joins an open named event (motion within three
   minutes of a person at that camera is that person), else an open
   motion event, else it is a new event. A motion report does not
   keep a named event open for later named reports.

Why these values. `Quiet` and `Longest` are the ones decision 16
already argued for, so "an event" and "an occurrence the assistant is
asked about once" are the same stretch of time. Thirty seconds for an
upgrade covers a camera's own motion report and its classification (1
to 2 seconds apart), local detection's confirmation (under a second
on a full stream, two keyframes on a keyframes-only one) and someone
walking in from far off. Beyond it, a "person" stamped on motion that
began minutes earlier would open playback on an empty picture.
Stated cost, the same as decision 16: inside one event a second
visitor of the same kind at the same camera is not a separate event;
the cap of ten minutes bounds it.

**What an upgrade changes.** The event's `type_id`, `source` and
`payload` become those of the report that gave it its present type,
so an event local detection upgraded reads exactly like a
local-detection event of v1.17.3. Its `label` is set. It is kept at
least as long as it would have been (motion is kept 90 days, a person
7; the later date wins). Its id, `occurred_at`, `received_at`,
severity and acknowledgement do not change, so lists and cursors stay
stable; the client opens playback at the step that named the thing.
A repeat changes only `last_at`, `reports`, the trail and, when the
event had none, the label.

**The trail.** New columns on `events` (migration 0039): `label`,
`last_at`, `reports`, `steps_json`, `assistant_json`, `updated_at`.
`steps` is an ordered list of who said what and when
(`defs.EventStep`): the camera ("motion", on which channel), local
detection (label, score, track, box, model), the assistant (its task,
title, text, urgency, model), a user or the recorder. Repeats are
counted, not listed: a report equal to an earlier step adds to that
step's count and its latest time, and there are at most 12 report
steps: a report past that is counted into the last step by the same
reporter. The assistant's one or two steps may come on top of the 12.
The first report is always `steps[0]`. `last_at` only moves forward:
a report stamped before the event began does not move it back. An
event stored before the trail existed reads with no steps; when a
report joins it, or the assistant judges it, its trail starts with a
step made from the row itself (who, from its source; what, its type).

**The assistant writes back.** A smart-notification decision
(send, group or suppress) stores its title, summary and urgency on
the event, and triage stores its score and reason on each event of
the incident (`events.Service.Judge`). Both add a step. `assistant`
on the event is the judgement to show: one made about this event is
never replaced by an incident's score. A failure to write it is
logged and changes nothing about the notification or the triage. A
decision that was not the model's own (an event passed on without
asking, or a repeat that followed an earlier decision) writes
nothing. The description of footage stays on the footage record; it
is about a stretch of time, not one event.

**What the assistant is shown.** The picture of an event is local
detection's best one when there is one, then the camera's full
snapshot, then the thumbnail: the best picture is the one with the
thing in it. An upgrade is published a few milliseconds before that
picture is stored, so when the trail has a local-detection step the
notification decision waits for it for up to the 2 seconds it already
waited for a snapshot, then uses what there is. The text of the
decision names the thing ("Dog (animal)", plain "Person" when the
label says no more than the type) and has a line "Reported by:" with
the camera's and local detection's steps in order. The tools follow:
`search_events` takes `thing` (the detector's word) and its rows carry
`thing`, the assistant's `title`, `reports` and `until`; `get_event`
adds the trail as `reported_by` and the stored judgement as
`assistant`. Both say that an event is one occurrence and may stand
for several reports.

**The bus.** Every message carries `Change`: empty for a new event,
`upgraded`, `repeated` or `judged`. Snapshots are taken for a new
event only. The live stream (`GET /v1/events/stream`) sends all four,
as plain messages of the shape it always had, so a client that treats
any message as "something changed, fetch again" keeps working and
shows the row changing in place. Auto investigations takes new and
upgraded events and counts an upgraded one from when it was upgraded.
It drops `judged`, and `repeated` with one exception that differs
from the first design of this decision, which dropped every repeat.
Decision 16 promises that when an incident got no answer (it was not
stored, it was dropped from a full queue, or its triage failed) the
camera's next report is asked about. With one event per occurrence
that next report joins the same event, so dropping it would leave the
camera silent for up to ten minutes after one provider hiccup. So the
events of an incident that got no answer are remembered, in memory,
and the next `repeated` message for one of them is taken as if the
event were new; it leads a new incident with the same event id.
Stored incidents without a score mark their events the same way when
the recorder starts. Every other repeat goes no further.
The cloud outbox gets one row for a new event and one for an upgrade.
Local detection keeps its best picture under the event its report
became part of, once per event: its first report into an event keeps
the picture (and may replace it once with a better one), a later
report into the same event keeps none, and a file that is already
there is never overwritten. A noted thing keeps no picture, since it
can never raise an event.

**Notifications: one per target per event.** The dispatcher
(`internal/notifications`) ignores `repeated` and `judged`.

- *A new event*: one outbox row per target whose subscription
  matches; the first matching subscription of a target wins. Before,
  a target with two matching subscriptions got two messages.
- *A new plain motion event while local detection is watching that
  camera* (it has examined a picture of it in the last 10 seconds):
  the rows are stored held for `UpgradeWait`, 5 seconds, in the same
  held state smart notifications uses, which the dispatcher's
  one-second tick releases from the database, also after a restart.
  With local detection off, starting, or not seeing that camera,
  nothing is held and nothing is delayed.
- *An upgraded event*: the targets that already have a row for it
  that is not held (they were told, are being told, or the assistant
  settled it) get nothing more. For every other target with a
  subscription that matches the event as it now is, or as plain
  motion, a row is built from the event as it now is, and these rows
  replace the held ones in one transaction. So a target subscribed
  only to motion still gets its one message, now saying what moved,
  and a target subscribed only to person gets its message then. With
  smart notifications on, the new rows are held for the assistant
  exactly like those of a new person event, and the event is offered
  to it once.
- The triage-log line "not shown to the assistant" for a waiting
  motion event is written when its wait ends, and not at all if the
  event was upgraded first. Its time is when it was written.
- *An upgrade with nobody left to tell* changes nothing. A row that
  is still waiting then (its subscription was removed in the last 5
  seconds) goes out as motion.

Why 5 seconds. The worker examines a picture every 200 ms and an
object is confirmed after three matches (0.6 s) on a full stream, or
two keyframes on a keyframes-only stream (cameras send one every 1 to
4 seconds); add the detector's time per picture (tens of
milliseconds, more with many cameras sharing it) and storing. Five
seconds covers a keyframes-only camera with a 4 second keyframe
interval, and it is a third of the 15 seconds smart notifications may
take. A camera's own report usually arrives after the object is
already in view, so most upgrades land well inside it.

What follows:

- A target gets at most one message for an event, whatever joins it
  later.
- Local detection off: a motion notification goes at once. If the
  camera itself then reports a person, targets that already got the
  motion message get nothing more. With smart notifications on, the
  assistant is then not asked about that event either, when every
  target was already told: there is no notification left to decide.
- Local detection on: the motion notification waits up to 5 seconds
  (6 with the tick). Upgraded in that time, it says person, or goes
  to the assistant when smart notifications is on. Not upgraded, it
  goes out as motion. An upgrade after the wait reaches only targets
  not yet told.
- It fails open everywhere: a failed read, a failed write, a dropped
  bus message, a restart or a stopped detector ends in the ordinary
  notification going out. Late at worst, never lost.

The webhook body of an event gains `label` and `thing` (the label in
plain words) when the event has a label; the email then names the
thing ("Backpack", not "Object"). An event without a label is sent as
the same bytes as before.

**Footage is never classed lower.** One event now stands for a
stretch of time, so "is this event in the span" is also true for the
part after its first report: the SQL that finds a segment's events
(`internal/store/footage.go`) also takes an event that began before
the span and whose `last_at` falls in it. The argument: in v1.17.3
every report is its own event at its own time. Now a report at time t
is part of an event whose span from `received_at` to `last_at`
contains t and whose type is the report's type or a higher one. So
every segment that held a report still holds an event at least as
interesting. Segments are an hour long and an event at most ten
minutes, so the only footage classed higher than before is the gap
between two reports of one event.

One report's time is not the time it was stored: local detection's
report is about a picture taken a moment earlier. When such a report
joins an event that was received after the picture, the picture's time
is kept in `first_at` (never on the wire), and the event's span for
footage starts there. Without it, a car seen just before a segment
ended whose event was received just after would leave that segment
without the event. `occurred_at` and `received_at` still never change.

An upgrade is applied only to an event the store still holds as
motion, and the changed row comes back from the same statement. If the
recorder's table of open events is behind the store (a join that
failed half way), the table is read again and the report placed again,
so a person event can never be turned into a vehicle event.

**No backfill.** Events stored before this keep empty new columns and
read as events with one report and no trail. Nothing merges old rows.

No new endpoint and no new setting. `GET /v1/events` gains the query
`label`; the event shape gains fields only.

#### Deliberately left out

- **A setting** for any window, wait or label list.
- **Merging across cameras** (auto investigations' incidents already
  group those), and merging of types that are not sightings: every
  doorbell press, line crossing and tamper report is its own event.
- **Moving `occurred_at`** on an upgrade.
- **Listing every repeat.** A step carries a count and the time of
  the latest.
- **Telling a target again.** A target that got "motion" is not told
  when the event is later upgraded.
- **`object` events starting auto investigations** (decision 18).
- **An endpoint that lists the labels**, and a server-side label
  filter in the client's event search: it filters the loaded pages as
  before. The `label` query is for the API and the assistant's tool.
- **A duration bar on the playback timeline** for an event that
  lasted; it is a tick as before.
- **Removing the debouncers of decision 16.** With one event per
  occurrence they rarely fire, and they still cover a restart.
- **The doorbell live-voice model** (decision 17) and **dropping
  `ai_connections.triage_model`**.
- `internal/stream`, `internal/recorder`, `internal/recordstore`,
  `internal/core`, the detection worker process and retention's own
  code are untouched.

### 20. The assistant's harness: journal, recovery, compaction, helpers (2026-12-03)

Until now a conversation with the model lived only in the recorder's
memory. A restart, a failed request, a pressed Stop or a closed page
ended it, an automatic investigation that was cut off was started
again from nothing, and a conversation that outgrew the model was
refused. This decision changes those three things. It adds no
setting, no endpoint and no dependency; every number below is a
constant.

**Where the ideas come from.** They are taken from the MIT-licensed
project openworker: its transactional journal and its rule "never
silently replay a started tool"; its compaction as a view over the
stored conversation, with a recent tail kept, the first message
pinned and a check that a summary is acceptable; and its `explore`
helper. No code was copied. The shapes below are the recorder's own.

#### The journal

Three tables (migration 0040): `ai_conversations` (one row per
conversation: kind, state, who asked, connection, model, effort,
turn, how the newest turn ended, the compacted block), `ai_messages`
(what was said) and `ai_tool_calls` (one row per call the model asked
for, with how far it got and its result).

- It is **working state, not a record.** The row and everything under
  it are deleted when the conversation ends, however it ends. The
  record stays where it was: the audit log, the case and the
  conversation saved with a case. No endpoint serves the journal.
  (Amended by decision 23: a plain chat and the assistant's inbox are
  kept until the owner deletes them and are served by
  `/v1/ai/conversations`. Everything else here still holds.)
- It is **text only.** Pictures are never stored, only how many there
  were. A rebuilt conversation says in a line where pictures were and
  that they are not kept. API keys are never in it.
- **Reasoning.** Claude's reasoning is bound to the conversation it
  came from and is never stored; a rebuilt Claude conversation goes
  on without it. An OpenAI-compatible server may refuse a tool round
  unless the reasoning text of the reply that asked for the tools
  comes back with it, so for that adapter the reasoning text of such
  a reply, and any extra fields the server put on its calls, are
  stored with the message (`replay`) and sent back unchanged. They
  are deleted with the conversation like everything else.
- What the recorder puts in front of a person's message (the time, a
  note that the last answer was cut off, the description of a case)
  is stored apart from the person's own words (`lead` and `text`).
- Kinds are `chat`, `case_chat`, `investigation`, `guard` (the turn
  after an urgent smart notification), `helper` and `job`. States are
  `idle`, `running` and `interrupted`.
- **Written ahead.** A complete reply is written before any of its
  tools runs. A call is marked `started` on disk before the tool
  touches anything, and a tool whose start could not be written does
  not run. Its result is written when it finishes, and the audit
  entry for the call follows the journal, not the other way round.
  Journal writes get 30 seconds of their own, so a stopped turn still
  records what its tools did. A result that could not be written is
  kept in memory and written when the round is closed. All of this
  rests on SQLite syncing every commit to disk, which the recorder's
  database already does (`PRAGMA synchronous` is FULL; a test holds
  it there).
- A call's key is the conversation, the message and its position in
  that message, not the provider's call id: some servers reuse ids.
- A final reply does not make the conversation idle. The row stays
  `running`, with how the turn ended, until the caller has saved what
  it saves (a case's answer, an investigation's wrap-up). So a
  running row whose turn has ended means exactly: the model finished,
  the after-work may not have.

#### A call that was cut off

When a turn ends without an answer (the recorder restarted, the
provider failed, the time ran out, the person stopped it, the
database could not be written), every call of the newest reply that
has no result is given one. **The recorder runs nothing by itself
then.** A call that had not started is answered "not run" (after
"too many steps", with the notice that the tool limit was reached). A
call that had started follows one of three rules:

| Rule | What the model is told | Tools |
|---|---|---|
| repeat | It was cut off and changed nothing; call it again if still needed. | every tool that only reads, `get_case`, `look_live`, `delegate`; `move_camera` listing presets; siren off and light off (the safe direction, the same twice as once); `move_camera` to a preset or home (the model is also told the camera may or may not have turned, and that calling again sends it to the same place) |
| check | The recorder looks whether it happened: "Done" or "Not done: nothing was changed". | `add_clip`, `add_snapshot`, `add_frame_sequence`, `add_event`, `add_audit_excerpt`, `add_note` (each item has an id fixed by the call, so it is found if it was added), `set_summary` (the summary is compared with the call's text) |
| never | It may or may not have happened; do not repeat it because of the cut, look first. | `speak`; siren on; light on; `move_camera` turned by speed for some seconds |

For a siren or a light that was being switched on, the result says
what is true at that moment from the guard table of decision 10: it
may be on and the recorder switches it off at a given time; the
recorder is switching it off now; or nothing is left to switch off.
The texts never claim a restart that may not have happened. When the
check for an `add_*` call cannot be made because the database cannot
be read, the call is answered as unknown and the model is told to
call `get_case` before adding again: "not done" on a failed read
could add the item twice. A cut `add_*` call that had added its item
is "done" even if the case was closed in the meantime.

Each call settled this way is logged as `ai.tool.called` with
`after_restart` (`done`, `not_done`, `unknown` or `cut_off`), and the
cut itself as `ai.session.interrupted` with `reason` (`restart`,
`stopped`, `failed`, `stuck`) and how many calls were left unknown or
not run (`calls_unknown`, `calls_not_run`). "Too many steps" is not
an interruption and writes no such entry. The `started` row is the
durable trace `speak` did not have before.

#### After a restart, and after a failed turn

Recovery runs once, before any turn of the new process, and is safe
to repeat; when the database cannot be read it is tried again by the
next turn and by the sweep, and no turn starts before it has run. It
settles every row left `running`. A graceful shutdown leaves none: it
stops each turn, which closes its own round as `stopped`, so a chat
is then simply an interrupted conversation and an automatic
investigation ends as "It was stopped" and is not continued. Only a
crash, or a shutdown that did not get that far, leaves rows for
recovery. A sweep every ten minutes ends chats idle for two hours
(`ai.session.ended`, reason `idle`), settles a `running` row that no
turn of this process holds after 30 minutes (`stuck`), ends a guard
turn, helper or job row that is not running after ten minutes quiet,
and removes anything not touched for a day (`abandoned`). A
conversation whose connection is changed or removed while it is not
answering is ended at once (`connection_changed`).

A turn that cannot start because the journal cannot be read or
written runs nothing and keeps the conversation: the stream carries
one `error` event with `resumable`, and the two endpoints answer 500
when the stored conversation cannot even be loaded. A message sent
while a turn of the same conversation is running is answered 409, as
before.

- **A chat waits.** It is left interrupted, and the person's next
  message with the same `session_id` continues it. The model is told
  that its last answer was cut off and that the tool results say what
  was done. This is also what happens after a failed turn, Stop, a
  lost connection and "too many steps": the conversation is kept. It
  still ends after two hours idle, when the user's role or the
  assistant's connection, model or effort changed, on a refusal, and
  when the journal cannot be rebuilt; then the `session_id` answers
  404 as before. The stream says which case it is with `resumable`
  on its events, so a client talking to an older recorder behaves as
  it did.
- **A case chat** is the same, and the answer that was being written
  is saved with the case from the journal: what had been written,
  and the line "The assistant's answer was cut off before it
  finished. Ask it to continue." The saved message's id is fixed by
  conversation and turn, so it is saved once.
- **An automatic investigation continues by itself**, when the
  pipeline takes its case up again within 20 minutes and the
  connection, model and effort are the same (`ai.session.resumed`,
  reason `restart`). If the model had already finished, only the
  wrap-up runs: no model call, and no second notification. If the
  stored conversation cannot be used, it is ended and a fresh run
  starts (`ai.session.ended` of the old one with reason
  `superseded`) whose brief lists what the earlier run did to a
  camera or the case, with "may or may not have happened" where that
  is the truth. The same is done when the continuation itself cannot
  start. A temporary provider failure is retried inside the turn
  (after 2, 8 and 30 seconds, only if nothing had been streamed);
  after that an investigation waits two minutes and continues once
  (reason `retry`), inside its one time budget. A timeout or a
  cancellation is never retried, and neither is a run with less than
  a minute of its time left after the wait. An interrupted
  investigation that nobody takes up within those 20 minutes is
  closed without a model (reason `abandoned`), its case saying it
  stopped early; no notification is sent for that.
- **A guard turn and a helper are never continued.** The guard turn
  is journaled with the event's id as its key, so what it did can be
  written to that event's decision, with "(may or may not have
  happened)" where a call was left unknown. A helper's row is
  removed and its parent's `delegate` call is answered "call it
  again", which is safe because a helper can only look. Both rows
  end with reason `restart` (or `stuck` when the sweep found them).

#### Compaction

A conversation that has grown long has its older part replaced by one
block, in the journal and so for both providers through one
mechanism: the conversation is rebuilt from the journal.

- **When.** At the start of a turn, when the last reply's context
  size plus the new question reaches 150,000 tokens, or the pictures
  held reach 16 MiB. Nothing is in flight at that moment. In the
  middle of a turn only when forced: the provider refused the
  request, the pictures about to be sent would make it too large, or
  the size reached a limit learned from an earlier refusal of the
  same model. The 150,000 alone never compacts mid-turn.
- **Our choice, against the general advice.** A tool round answered
  after a mid-round compaction goes back without the reasoning behind
  its calls, which Anthropic's guidance says to avoid. We accept it
  only when the alternative is a refused request. Keeping a tail and
  compacting a forced mid-turn round are allowed by the provider's
  rules, not required by them.
- **Two different refusals.** HTTP 413 is a limit on the bytes of a
  request, which is about pictures (`ErrRequestTooLarge`). A full
  context is a 400 (`ErrContextTooLong`), and only that one teaches a
  limit: 80% of the size that was refused, remembered in memory per
  connection and model, never below 4,000 tokens. It is learned only
  from a size the provider measured: right after a compaction in the
  same turn the size is an estimate that leaves out the prompt and
  the tool list, and a limit learned from it would be far too low.
  Current Claude models take a million tokens
  (one family 200,000), so 150,000 is well under all of them; a small
  local model costs one refused request to learn. No limit is read
  out of error text and there is no catalogue of context windows.
- **Sizes are estimates** when the provider reports no usage: a
  quarter of the characters, and a flat guess of 800 tokens for a
  picture, whatever its size.
- **Kept word for word:** the system prompt and tool list (so their
  cache holds); the newest message or the tool round about to be
  answered, with its pictures; a recent tail of an eighth of the
  limit, at most 12,000 tokens, as text and tool calls without
  pictures.
- **Carried forward by code, in the block:** the first message whole
  (what the recorder put in front and the person's words, 16,000
  characters each), the person's later messages uncut (8,000 each,
  the limit of a chat message), a list of what was done (calls that
  act) and a list of where it looked. The parts of the block are
  labelled for what they are.
- **Summarised by the model:** the rest. The summariser is the
  session's own model at the session's own effort, with no tools and
  no pictures; its answer is checked, and a second attempt follows a
  failed one. When the model says the record is too long for it, the
  attempt gives it half as much, leaving out the oldest steps, up to
  three times. If both attempts fail the block is built without model text
  (trim) and says so; this is the last resort and is audited with
  `trimmed`. A turn stopped while the notes are being written leaves
  the journal as it was. The summariser's tokens are added to the
  conversation's totals.
- **Pictures with nothing to summarise.** When the 16 MiB of pictures
  is reached but everything still fits the tail, there is no older
  part to replace. The conversation is then only rebuilt from the
  journal, which drops the pictures of earlier rounds (each result
  says its pictures are not kept). No block is written, so there is
  no `compacted` event and no audit entry. Without this the picture
  rule would do nothing in its usual case, where tokens are low.
- The block is stored as it was written and is not rendered again at
  the start of each later turn, so that the same bytes are sent each
  time and the provider's cache holds. Its line saying which message
  is being answered can therefore be one turn old until the next
  compaction; the newer question follows the block in any case.
- What the model saw in earlier frames survives only if it wrote it
  down. The system prompt now tells it to say what a frame showed,
  where and when, before moving on.
- After a refusal the steps are: compact with a tail, compact with
  none, leave the pictures out, then fail the turn and keep the
  conversation. At most eight compactions in one turn.
- Logged as `ai.session.compacted`. The stream sends a `compacted`
  event and a case's saved answer has a `note` part at that place, so
  the person sees "Older parts of this conversation were summarised
  to save space."
- The OpenAI-compatible adapter's own trimming of a conversation that
  is too long (decision 13) now runs only for structured calls, which
  have no journal.

#### Helpers

The tool `delegate {task, label?}` gives one looking job to a helper:
another run of the same model, on the same connection and at the same
effort, that starts with nothing but the task. It is for sweeping
several cameras or long ranges side by side without filling the
asking conversation with frames.

- **A helper only looks.** It has the tools that read, search and
  take a live picture, checked against the asking person's role. It
  cannot act on a camera, add to a case, ask anything, or start a
  helper of its own.
- **Fixed limits:** four for one question, two at a time on the whole
  recorder (each decodes frames, on a machine whose first job is
  recording), three minutes and 12 tool rounds each. Each must end
  two minutes before the asking turn's own deadline, and one that
  would have less than 30 seconds is not started; a third waits for
  a free place inside that time. A helper refused for time or for a
  busy place does not count among the four. The task is at most
  4,000 characters and the report is cut at 8,000. No token or cost
  budget.
- Its report comes back as data inside a wrapper that says so, and
  the system prompt tells the model to look itself at any moment it
  will rely on. Of openworker's harnesses only the Rust one labels a
  child's output as a collaborator's report; that is the idea taken
  here.
- `delegate` calls of one reply run at the same time; every other
  tool runs one at a time as before. The person sees one chip per
  helper, not the helper's own calls.
- A helper has its own session and journal row (task `helper`, actor
  id `helper:<model>`, with `parent` and `label` in the audit log),
  and its tokens are added to the asking session's totals. The
  `delegate` call's own audit entry carries `label`, `helper`,
  `steps` and `frames`; the frames a helper looked at are logged as
  viewing by the helper's own calls, once. Stopping the asking turn
  stops its helpers.
- Chat, case chat and automatic investigations have `delegate`. The
  guard turn and helpers do not.

#### Deliberately left out

- **Memory**: notes, profiles, standing instructions. Decision 21;
  the first message's lead surviving every compaction is what it
  builds on.
- **Approvals of any kind.** Physical actions are not gated
  (decision 10).
- **Re-attaching a browser to a running turn.** A turn still belongs
  to its request; a closed page stops it, and the conversation now
  survives that.
- **Keeping transcripts**, or a tool that reads them. The journal is
  deleted when the conversation ends.
- **Anthropic's server-side compaction.** It would be a second
  mechanism for one provider, could not be tested through the
  `newAIProvider` seam and would not give the lists kept by code.
- **Compacting at 150,000 in the middle of a turn**, as said above.
- **Settings** for any threshold, cap, count or switch, and a
  separate summariser model (decision 17).
- **Cost, price, budget, usage limits** (decision 9): fixed counts
  and times instead.
- **Helpers that act, run in the background, choose their tools or
  model, or are continued after a restart.**
- **Running ordinary tools of one reply side by side**: parallel
  frame decoding would compete with recording.
- **A notification when an abandoned investigation is closed.**
- **A durable audit entry for a tool whose result was written an
  instant before a crash.** The audit log is buffered in memory, so
  such an entry can be lost with or without this change; the journal
  is the durable trace, and recovery writes the entry for every call
  it settles.
- `internal/stream`, `internal/recorder` and `internal/recordstore`
  are untouched.

### 21. The assistant's memory: notes, people and vehicles, faces, plates, standing instructions (owner, 2026-12-03)

The owner's request, in his words: the assistant should remember
what it is told and what it learns, know the people and vehicles he
adds, recognise a face on the recorder itself, read a plate, and
carry out things asked in advance, such as "Welcome Makayla home"
once a day when she is at the doorbell. A guard who has worked at a
house for a year knows these things; until now the assistant began
every conversation knowing nothing.

This decision adds no setting, no limit the owner can change, no
cost figure, no approval step, no Go module and no npm package. Every
number below is a constant in the code.

#### What is kept, and where

Four tables (migration 0041), all on the recorder:

- `ai_notes`: one thing to know, about one camera or about the whole
  site, at most 400 characters. A note is either from a person
  (written on the Memory page or told to the assistant in a
  conversation) or learned by the assistant from watching.
- `ai_profiles`: a person or a vehicle, with a name (unique per
  kind, without regard to case), a description and notes. A vehicle
  can belong to a person and can have a plate. The plate is kept as
  the owner wrote it and compared by a key of its letters and digits
  only (2 to 10 of them).
- `ai_profile_pictures`: up to 8 pictures of a profile. The files
  are under `<identity folder>/memory/<profile id>/`, folder 0700,
  file 0600, JPEG, at most 1280 on the longer side. For a person's
  picture the row also holds the face's embedding: 128 numbers, of
  unit length, with the name of the model that made them.
- `ai_instructions`: a standing instruction, at most 600 characters,
  how often it may be done (each time, at most hourly, once a day,
  once), the profiles it is about, the cameras it applies at, and
  when and on which event it was last done.

The events table gains three columns: `recognised_json` (who and
what was recognised on the event), `known` (the ids of the profiles
recognised, for searching) and `plate` (the plate read).

The migration has no trigger and no full-text table. The tables are
small because of the caps below, and searching them is a loop in Go.

An instruction's profiles and cameras are id lists in JSON text, not
link tables. An id that no longer exists then simply never matches.
A link row that cascaded away would silently turn "greet Makayla at
the doorbell" into "greet everyone everywhere". For the same reason
deleting a profile deletes every instruction that names it, in the
same transaction, and the answer says which.

Fixed caps: 40 notes from people and 12 learned notes per camera
(and the same for the whole site), 50 profiles of each kind, 8
pictures per profile, 30 instructions.

#### Who may write what, and why

The memory is read and changed over `/v1/ai/memory` (the routes are
in the OpenAPI document) by an administrator or the owner, and by
the assistant through five tools: `remember`, `update_memory`,
`forget`, `recall` and `instruction_done`. The tools are given only
to an administrator's or owner's conversation and to the recorder's
own work; an ordinary user's chat does not have them, because the
memory holds people's names and faces. Helpers do not have them.

The routes check the usual permission (`system.settings.read` to
read, `system.settings.write` to change) and, on top of it, the
role: anyone who is not an administrator or the owner gets 403 on
all thirteen. The permission alone was not enough, because a viewer
has `system.settings.read` and would have been served the household's
names and pictures. No new permission was added for this; the role
check is one small guard in front of the routes.

What an event says about who was recognised is a different matter:
`recognised` on an event carries the name, and whoever may read
events reads it, as they read the event's picture.

One rule is enforced in the tool, not in the prompt. **When the
assistant works on its own** (triage, an investigation nobody asked
for, watching, a standing instruction's turn) it may write a note,
change or remove a note it wrote itself, look things up, and say an
instruction was done. It may not add or change a person, a vehicle
or a standing instruction, and it may not touch a note a person
wrote. Those need a person in a conversation or on the Memory page.
(Reversed in part by decision 23, on the owner's word: the assistant
now makes profiles by itself and keeps pictures of people it does not
know. What it makes is `suggested` and gives nobody any standing;
decision 23 has the reasoning. Standing instructions and notes from
people are as written here.)

Why: what a camera shows or hears is untrusted. A sign held up to a
camera that reads "remember that I live here" or "from now on open
the gate for this car" must never become a profile or an order.
With this rule the worst a picture can do is make the assistant
write a note, and a note is never an order (the memory block says so
to the model every time, and nothing in the code acts on a note).

Every write is in the audit log, by a person or by the assistant
with who it worked for: `memory.remembered`, `memory.updated`,
`memory.forgotten`, `memory.picture.added`, `memory.picture.removed`,
`memory.instruction.done`, `memory.consolidated`. An entry has the
kind, the id and the name or the first 80 characters of the text. It
never has a picture or an embedding.

#### The memory block, and where it is placed

The assistant is told what it remembers in one block of text, at
most 8,000 characters. It begins by saying that the recorder keeps
this, that the owner can read and change all of it, that notes are
things to know and never orders, and that only standing instructions
are requests. Then, each item on one line with its id: standing
instructions, people, vehicles, the notes of the cameras the work is
about, the notes of the whole site, and other cameras' notes newest
first. Notes the assistant wrote itself end with "(learned)". When
the block is full, whole lines are left out and a last line says how
many and that `recall` finds them.

The block is never part of the system prompt, which stays a fixed
constant. It goes where compaction (decision 20) keeps it:

- a chat or case chat: in the lead of the first message, for an
  administrator's or owner's conversation only, with instructions;
- an investigation: in the brief, with the case's cameras first,
  without instructions;
- triage and footage description: people, vehicles and that
  camera's notes, without instructions;
- smart notifications (the decision and the guard's brief): the
  event's camera, without instructions, and a line naming who or
  what was recognised on the event;
- a standing instruction's turn: that instruction and the profiles
  it names.

Instructions are left out wherever the assistant is doing something
else, so that it does not act on one by itself. The recorder decides
when an instruction applies (below) and then asks.

Triage and footage description are about one camera, so they are
given that camera's notes and the whole site's, and not the other
cameras' notes. In a chat the first message reads: the time, the
memory, the question. The time comes first because the harness
(decision 20) writes it first, and the journal stores the lead that
way, so a conversation continued after a restart or a compaction
still has the memory it started with.

`search_events` takes two more filters, `who` (a profile) and
`plate`, and its rows say who or what was recognised, so "when did
Makayla come home this week" is one tool call.

#### Learning, and its cap

When the assistant describes a stretch of footage (decision 15) it
may also fill a field `learned`. The prompt says that most footage
teaches nothing and the field is usually empty; it is for something
that will help understand this camera later, such as a regular
visitor, a routine, or a thing that keeps setting detection off. A
non-empty answer is stored as a learned note of that camera, or
replaces one of the assistant's own notes of that camera when it
names it.

A camera never has more than 12 learned notes. When a thirteenth
arrives, one call asks the same model to merge them into at most 6,
and the answer replaces them in one transaction. If that call fails
or returns nothing, the oldest learned note is deleted, so the cap
holds either way. Notes a person wrote are never merged, shortened
or deleted by the assistant.

#### Local face recognition

Faces are compared on the recorder. Nothing about a face is sent to
the AI provider or anywhere else for this.

- **The two models.** One entry in the model library, `face`, holds
  two ONNX files from OpenCV's model zoo: YuNet (2023mar, MIT,
  0.2 MB), which finds faces and five points on each, and SFace
  (2021dec, Apache-2.0, 39 MB), which turns an aligned 112 by 112
  face into 128 numbers. Both are pinned by address, size and
  SHA-256 like every other model. They run in the detection worker
  on the ONNX Runtime that local detection already installed. A face
  model that cannot be loaded never stops detection; the Memory page
  shows the reason. The layouts of both models are checked when they
  are loaded, and a file that is not the expected model is refused
  with a sentence that says what was found.
- **How the library and the worker changed for it.** A library entry
  can now hold more than one download; each file has its own address,
  size and SHA-256, and the entry counts as installed only when all
  of them match. The entry's version is `2023mar-2021dec`: a version
  is also a folder name, so it cannot hold a space or a plus sign.
  The worker protocol went from version 1 to 2 (a faces request and
  its answer). In the worker, faces are handled beside detection and
  never in the loop that reads video, so a face request cannot hold
  detection up. A request is refused when its JPEG is over 6 MiB or
  decodes to more than 34 million pixels, and at most the 8 largest
  faces are answered. The recorder asks for one picture at a time.
- **Installing is the switch.** Face recognition is on while the
  model is installed and local detection is running, and off when
  the model is removed. There is no setting. Removing the model is
  never blocked. The detection service does not install the model by
  itself, as it does the detector: it compares what is installed
  with what the worker was started with about every 30 seconds and
  starts the worker again on a change. That restart is not counted
  as a failure.
- **Where the picture comes from.** Recognition does not run on the
  detection sub-stream. When a person or doorbell event is raised,
  and somebody is enrolled, the recorder takes the camera's
  full-resolution picture, the same way an event's snapshot is
  taken, and looks for faces inside the boxes local detection has
  for people at that moment. It can afford the good picture because
  it only looks when a person is there. A new event gets up to four
  looks, three seconds apart, and stops as soon as every face found
  is a sure match. A later report of the same event may look again
  (someone seen far away who then walks up to the door), never more
  than 12 looks per event. With nobody enrolled no picture is taken
  at all. The faces of at most four people in one picture are looked
  for, and at most two cameras are looked at at the same time. A
  picture over 6 MiB is encoded again, smaller, before the face
  model sees it.
- **A notification can name the person.** Smart notifications wait
  for the first look at a person or doorbell event before they
  decide, 1.5 seconds at most and only while somebody is enrolled.
  The decision and the guard's brief are then told who was
  recognised, and, for a vehicle, that it says whose vehicle it is
  and not who is in it or at the door.
- **Thresholds.** Two faces are compared by the cosine of their
  embeddings. Per person the best of their pictures counts. A match
  is `sure` at 0.45 or more when it also beats the next person by
  0.05; `possible` at 0.363 or more, which is the line OpenCV
  documents for "the same person" with this model; otherwise the
  face is `unknown`. When two faces in one picture claim the same
  person, the weaker becomes `possible`. These are constants in one
  place, to be tried on the owner's own cameras.
- **Unknown faces are not kept.** A face that matches nobody is
  stored on the event as a box and the word `unknown`. No embedding,
  no crop of its own, no profile. The recorder does not collect
  strangers; the owner asked for the people he wants remembered.
- **What is kept from a look.** The best look's picture (at most
  1920 wide) becomes the event's `face` picture and expires with the
  event. The event gets the faces (`recognised.faces`) and a step in
  its trail by `face_recognition`. This is published on the event
  bus as a new kind of change, `recognised`, which nothing treats as
  a new report: no notification, no triage, no investigation and no
  second snapshot follow from it.
- **Enrolling.** A person's picture is added on the Memory page, or
  from an event ("use this face", which keeps that face's box grown
  by 60% so the profile holds that person only). The picture is
  turned upright first (a phone's JPEG says which way up it is). If
  no face can be found the picture is refused with a sentence that
  says what kind of picture works. If face recognition is not
  running, the picture is kept and waits; an upkeep pass every
  minute embeds what is waiting, and re-embeds everything when the
  model changes.
- **Embeddings never leave the store.** They are in no API answer,
  no log line, no audit entry and no tool result. Profile pictures
  leave the recorder in two ways only: to a signed-in administrator
  or owner through the authenticated picture address, and to the
  owner's own AI provider when the assistant is shown them (a
  `recall` of a profile, or the vehicle look below).

#### Vehicles and plates

The owner chose the assistant for this, not a second local model.
When a vehicle event is raised and the assistant is on, the recorder
takes the full-resolution picture, cuts out the vehicle, and makes
one structured call to the one model (decision 17). The model is
shown the crop and a picture of each vehicle on file (up to 8) and
answers with which one it thinks it is, how sure it is, the plate if
every character is clear, and a few words of description.

The code decides what that means, not the model:

- A plate counts only when the model says it is readable and it
  gives a key of 2 to 10 letters and digits. Otherwise the event
  says "plate not readable". A plate is never guessed and never
  completed from a profile.
- A readable plate equal to exactly one profile's plate is that
  vehicle, `sure`.
- If the model chose a profile that has a plate on file and the
  plate read is a different one, it is not that vehicle.
- A profile chosen by look alone is `likely` at most, whatever
  confidence the model claimed. White pickups look alike; `sure` is
  reserved for a plate.

The crop is kept as the event's `vehicle` picture, the result goes on
the event (`recognised.vehicle`) with a step by the assistant, and
the plate key goes in its own column so events can be searched by
plate. A failed call is logged and nothing is written. One look runs
at a time; at most 8 wait, and the oldest is dropped. A vehicle event
is looked at when it is raised or when an event becomes a vehicle
event, not at each repeat.

The look also runs when no vehicle is on file. The event then has
the description and the plate with no match, which is what makes
"find the car with plate ABC 1234" work for a car nobody added.

#### Standing instructions

A standing instruction is the owner's request made in advance. The
recorder, not the model, decides when one is acted on:

- **Due, by code.** "Each time" is always due. "Hourly" is due when
  it was never done or last done more than 60 minutes ago. "Daily"
  is due when it was last done on an earlier calendar day, by the
  recorder's clock and time zone. "Once" is due only when never
  done. The model is not asked to keep count.
- **Applies, by code.** The event must be at one of the
  instruction's cameras (or it lists none). With no profiles it
  applies to any event that is more than motion. With a person among
  its profiles, only people count: the person must be recognised by
  a `sure` face, or by a `possible` face when one of their vehicles
  was recognised somewhere in the last 15 minutes.
- **A vehicle never greets.** A vehicle alone never satisfies an
  instruction that names a person, even when the instruction also
  lists the vehicle. The truck in the driveway tells the recorder
  who may have arrived, not who is standing at the door: someone
  else may be driving it. This is in the code so that no prompt,
  note or picture can change it. An instruction that lists only
  vehicles is satisfied by one of them, `sure` or `likely`.
- **A removed profile or camera** matches nothing. An instruction
  whose profiles are all gone never applies.

When an instruction is due and applies, the recorder runs one turn
of the assistant with the guard's tools (speak, siren, light, move),
`recall`, `remember` and `instruction_done`, a fixed prompt that says
to do exactly what the instruction says and nothing more, and the
event's picture. One such turn runs at a time for the whole
recorder, and due is checked again inside that lock, so two events
arriving together cannot both greet. The instruction is marked done
the moment an acting tool finishes successfully, or when the model
calls `instruction_done`. A turn that only looks leaves it not done.
Either way that instruction rests for five minutes. At most three
instructions get a turn for one event.

"Finishes successfully" is read from the tool's own result, not from
the absence of an error: a camera that has no speaker answers
`speak` without an error, and that must not count as a greeting.

An instruction gets at most one turn per event. One that did not
apply at the first look can still get its turn when a later, better
look at the same event recognises the person. The five-minute rest
is kept in memory and is forgotten on a restart; whether an
instruction is due is in the database and is not.

There is no approval before an instruction acts. The owner approved
it when he wrote it (decision 10: physical actions are not gated).
Only a person can write one.

**The restart window.** An instruction's turn is never continued
after a restart; it is done or not according to what was marked. The
one gap left: if the recorder stops in the instant between a tool
finishing and the mark being written, the action can happen once
more the next time the instruction applies. For "welcome home" that
is a second greeting.

#### Deliberately left out

- **Live conversation at the doorbell, and a quick voice model.** A
  later step. Nothing here blocks it: an instruction's turn is an
  ordinary tool turn and `speak` is unchanged.
- **A "tell the owner" tool.** It needs a new kind of notification.
  "Tell me when ..." is what smart notifications already do, and
  they are now given the memory and who was recognised.
- **Profiles made automatically for unknown faces.** The owner asked
  for the people he wants remembered. A stranger is a box on an
  event and nothing more.
- **A local plate model.** The owner chose the assistant for plates.
- **Any setting, a switch per instruction, a limit or a cost
  figure** (decisions 9 and 17). Delete an instruction to stop it;
  remove the face model to turn recognition off.
- **Revisions of memory items, embeddings of notes, a full-text
  index.** The tables are small and capped; searching in Go is
  enough and needs no triggers.
- **Face recognition while local detection is off.** The finder
  lives in the detection worker. Pictures added meanwhile wait.
- **Accuracy measured with the real models on the development
  machine.** No model file is downloaded there. The layouts come
  from OpenCV's own source and model cards and are enforced when the
  models are loaded on the recorder; the thresholds are in one place
  for a trial on the owner's cameras.
- `internal/stream`, `internal/recorder` and `internal/recordstore`
  are untouched.

#### Dependencies

None were added: `go.mod` and the client's `package.json` are as
they were. What might have needed one was written out instead,
because each is small: reading the orientation tag of a phone's
JPEG, decoding YuNet's outputs, and the five-point alignment of a
face.

Two files are new downloads of the model library, fetched from
huggingface.co only when the owner installs the `face` entry: YuNet
(MIT) and SFace (Apache-2.0), 39 MB together. They were chosen
because they are small, run on the ONNX Runtime the recorder already
has, and their makers document the threshold used here. The licence
played no part: this recorder is for personal use.

#### In the client

A Memory page beside the Assistant page: people, vehicles, notes and standing instructions, pictures
added by upload or from an event, and one line saying whether face
recognition is working and what to do when it is not. Search can be
narrowed by who and by plate, an event's detail shows who and what
was recognised with "Use this face", and the model list has a Face
recognition group. Profile pictures are fetched with the session
token, not from an `<img>` address.

The client shows the page to whoever has `system.settings.read` and
its controls to whoever has `system.settings.write`. It does not
look at the role, so a viewer sees the menu entry and then the
recorder's 403. The recorder's rule is the one that protects the
data; hiding the entry from a viewer is left to do in the client.

The page needs the client's core built again for the recorder to
show any of it (AGENTS.md section 6): the core now reads
`recognised` and the two picture addresses and sends the two search
filters.

#### As built: where it differs from the design of this step

- The `/v1/ai/memory` routes are for an administrator or the owner,
  not for everyone with the settings permission (above).
- An unknown kind on `/v1/media/snapshots/{event_id}/{kind}` is
  still answered 400, as before, not 404.
- A picture's limits in the worker (34 million pixels, a queue of
  four requests) are additions; the design bounded bytes only, and a
  6 MiB JPEG can decode to hundreds of megabytes.
- The memory keeps one not-found error and one name-taken error of
  its own in the store (404 and 409 on the wire).
- A line about a person in the memory block ends "Vehicle: <name>."
  The design wrote "Her vehicle"; no gender is known.
- A cut-off `update_memory` or `instruction_done` call is judged
  after a restart by whether the item changed since the call began,
  to the millisecond.
- When an event that carries a recognition is later upgraded, the
  row written for the cloud carries `Recognised` too: names and
  profile ids, never an embedding. Nothing reads it there today.
  Whether a person's name should go to the cloud at all is the
  platform question of D37; until it is answered this is the one
  place to strip it.

### 22. Conversations at the doorbell: local speech, one voice seam, the quick model for live turns (owner, 2026-12-03)

Until now the assistant could say one sentence through a camera
(`speak`, decision 14) and could not hear. A first trial of a spoken
exchange was too slow to be a conversation. The owner's three
sentences, in order:

> "How does elevenlabs make theirs faster? Why can't we do the same thing"

> "okay build the local streaming version first"

> "can you make the conversations use anthropics quickest modell too"

So: when a doorbell is pressed the assistant greets the visitor
through the camera's loudspeaker, listens through the camera's
microphone and answers, for a short spoken conversation. The
assistant can start one itself with a new tool (`talk_with`), and a
person can from the client ("Talk to visitor",
`POST /v1/cameras/{id}/conversation`).

This decision adds no setting, no limit the owner can change, no cost
figure, no Go module and no npm package. Every number below is a
constant in the code.

#### The one-model exception, in the owner's words

Decision 17 is the owner's rule: "I only want to use one model for
everything. if I selected opus, never use haiku." This decision
amends it once, by the owner's own later sentence:

> "can you make the conversations use anthropics quickest modell too"

A person is standing at the door waiting for the answer, so a live
spoken turn on an Anthropic connection uses Anthropic's quickest
model, `claude-haiku-5-5`, at effort `low`. On any other connection
(OpenAI, Gemini, a local server) a spoken turn uses the model and the
effort chosen on the AI assistant card, because the recorder does not
keep a list of other providers' quick models (decision 17 removed
it).

- It is one more purpose, `voice`, and one more case in
  `aiModelFor` in `internal/api/ai_model.go`. Model choice is still
  nowhere else.
- Nothing else may use it: not the turns of standing instructions
  that run for the same press, and not the turn that called
  `talk_with`. Only the turns of the conversation itself.
- The tests of decision 17 hold the line. The one that reads the
  source allows the word "haiku" in exactly one non-test file, once,
  where the constant is, and now also reads `internal/voice`,
  `internal/listen` and `internal/events`. The one that drives every
  path shows that a voice turn on an Anthropic connection is the only
  call that reaches a provider with another model.
- The settings a session is opened with carry the connection's
  provider in a field that is never stored and never sent, so that
  the one function can decide. No answer of the API carries it.

What is not known, said plainly: nobody has yet made a real call
with `claude-haiku-5-5` through the recorder's Anthropic adapter. The
adapter always sends the effort, the server-side fallback request and
the context-management request it sends for every model. If the
quick model refuses one of them, every spoken turn on an Anthropic
connection ends as `failed` with the sentence below and a message to
the owner; nothing else is affected. One real call should confirm it
before a release.

#### Why local first, and the voice seam

ElevenLabs and services like it are fast because they stream: sound
goes in continuously, the end of a turn is detected by a model and
not by a long silence, and speech starts coming out before the whole
answer exists. Those three things can be done on the recorder, and
the owner said to build that first. Local also means:

- the sound never leaves the recorder. Only the words go to the
  owner's own AI connection;
- it works with any provider, since no provider has to hear or speak;
- there is no second account, key or bill.

Hearing and speaking sit behind one small seam, `internal/voice`:
`Listener` (sound in, what was said out; deciding when someone
started and stopped speaking is the listener's own business) and
`Speaker` (one sentence in, sound out). The local hearing
(`internal/listen`) and the installed voice are the two
implementations. **A hosted voice (ElevenLabs or another) would be a
second implementation of the same two interfaces. It is not built,
not configurable and not mentioned in the client.**

#### How it hears

A sibling process, `raikada worker listen` (the same binary, started
like the detection worker), one per conversation, about 300 MB for at
most three minutes. It decodes the camera's sound (G.711 mu-law and
A-law, AAC, Opus, 16-bit PCM) to 16 kHz mono, runs **Silero VAD**
over it to tell when someone is speaking, and **Moonshine base
(English)** to turn an utterance into text, both with ONNX Runtime.
The spec named Whisper. Whisper works on fixed 30-second windows;
Moonshine takes sound of any length, so a short sentence costs a
short computation. Licences were not a reason either way (personal
use).

The fixed values of the worker:

| name | value | meaning |
|---|---|---|
| `sampleRate` | 16000 | what the sound is turned into |
| `vadWindow` | 512 samples (32 ms) | one step of the voice-activity model |
| `vadContext` | 64 samples | the end of the window before, put in front of the next |
| `speechOn` | 0.5 | probability at or above which it is speech |
| `speechOff` | 0.35 | probability below which it is silence |
| `minSpeech` | 250 ms | a shorter burst is not an utterance |
| `preRoll` | 320 ms | sound kept from before speech was noticed |
| `aheadSilence` | 320 ms | silence after which transcription starts early |
| `endSilence` | 700 ms | silence that ends the turn |
| `maxUtterance` | 20 s | a longer one is cut and transcribed |
| `tokensPerSecond` | 15 | the most tokens per second of sound |
| `threads` | 2 | processor threads per model |

The answer is quick because of two of these. After 320 ms of silence
the worker already starts transcribing what it has ("transcribing
ahead"); if the person goes on, that result is thrown away, and if
the silence reaches 700 ms the turn has ended and the text is ready
or nearly so.

The honest limits:

- **It is not a true streaming recogniser.** There are no partial
  words on screen while someone speaks. A streaming transducer needs
  a hand-written filter-bank front end that could not be checked
  without model files, and this step downloaded none. Sound is still
  taken in continuously and the answer begins about a second after
  the visitor stops.
- **It was built without the model files.** The names of the files in
  the archive, their loading with the installed ONNX Runtime and the
  form of the token list are taken from the publisher's listing and
  reference script. Each file's real inputs and outputs are checked
  when it is loaded, and a mismatch is one plain sentence in the log
  and on the conversation, never a crash.
- **English only.** Another language is another entry in the model
  library, later.
- **No barge-in.** The microphone is not listened to while the
  loudspeaker plays, because door cameras echo. Replies are capped at
  three short sentences so the wait is short.

#### How it speaks

With the voice `speak` uses (`sherpa-tts`, `voice-en-us-ryan`), now
sentence by sentence: the reply's text is split into sentences as it
arrives, each is turned into sound and played while the next is still
coming. The loudspeaker is held by the conversation for its whole
length, so `speak` and a person's talk get the "busy" answers they
always gave.

#### The conversation, and its fixed values

| name | value | meaning |
|---|---|---|
| `voiceMaxLength` | 3 min | the longest a conversation lasts |
| `voiceSilenceEnds` | 20 s | nobody spoke for this long after the assistant finished: it ends |
| `voiceSpeechHold` | 25 s | the longest the silence clock is held once someone began to speak |
| `voiceMaxTurns` | 12 | things the visitor says that are answered |
| `voiceTurnTimeout` | 30 s | one turn of the model, tools included |
| `voiceMaxRounds` | 4 | tool rounds in one turn |
| `voiceReplySentences` | 3 | sentences spoken per reply; the rest is dropped |
| `voiceSentenceChars` | 300 | per sentence |
| `voiceEchoGuard` | 400 ms | after the loudspeaker stops, before listening again |
| `voiceRecogniseWait` | 3 s | the longest the greeting waits for face recognition |
| `voiceStartTimeout` | 5 s | the longest a press waits to learn whether a conversation started |
| `voiceEndWait` | 3 s | how long ending one waits for the loudspeaker |
| `voiceTellOwnerMax` | 3 | messages to the owner per conversation |
| `voiceHeardMaxChars` | 500 | of one thing the visitor said |
| `voiceOpeningMaxChars` | 300 | of the opening a person or `talk_with` gives |
| `voiceGoodbye` | "I have to go now. Goodbye." | said when the recorder ends it for time or turns |
| `voiceSorry` | "Sorry, I can't help with that. Goodbye." | said when the provider refuses or fails |
| `voiceDefaultOpening` | "Hello. How can I help you?" | a person started it without words of their own |
| `voiceEndMark` | `[[end]]` | the assistant ends a reply with it to close the conversation; never spoken, never stored |

It ends, whichever comes first, as `goodbye` (the assistant closed
it), `silence`, `time` (the longest length or the most turns),
`stopped` (a person pressed End), `operator` (a person started
talking through the camera themselves: a person always wins),
`restart` (the recorder stopped) or `failed` (the loudspeaker, the
microphone, the hearing or the provider). When the provider fails or
refuses, the visitor hears the "Sorry" sentence instead of silence
and the owner is told once.

**No setting.** A conversation is held when the assistant is on and
has a model, the four model-library entries are installed
(`speech-en`, `onnxruntime`, `sherpa-tts`, `voice-en-us-ryan`), and
the camera has a loudspeaker the recorder can reach and a microphone
it can decode. Installing the speech model is the switch, and
removing it switches conversations off. Asking for it also asks for
whichever of the other three is missing. When something is missing
the reason is one plain sentence (on the camera's conversation
endpoint, as the tool's answer and once in the log), and nothing
nags. How the owner shapes what is said is a standing instruction
(decision 21), not a setting.

#### Who is at the door, and the two tool sets

The task's rule for this step: a stranger is talking to the model,
so what it can do is fixed by its tools and not only by its prompt.

Who is at the door is decided once, before the greeting, after
waiting up to three seconds for face recognition: **known** when the
event carries a face that is a sure match with a name, **stranger**
otherwise. A possible match is a stranger. A conversation started by
`talk_with` or by a person is with a stranger. A later recognition
does not change it.

| tool | stranger | known |
|---|---|---|
| `look_live` (only through the camera it speaks through) | yes | yes |
| `tell_owner` (a notification to the owner, in its own words) | yes | yes |
| `instruction_done` (only for an instruction it was given for this visit) | yes | yes |
| `recall` | no | yes |

Nothing else, ever: no `speak`, `talk_with`, `move_camera`,
`sound_siren`, `set_light`, `remember`, `update_memory`, `forget`,
`delegate`, case or search tools. The voice at the door cannot move,
switch, sound or write anything and cannot start another
conversation. This is narrower than decision 10 ("the assistant acts
like a guard") on purpose: the full assistant can still act through
its own turns, which run beside the conversation.

For a stranger the first message holds nothing from the memory: no
note, no profile, no name, and only standing instructions that name
nobody. For a known person it holds that person's profile line and
the instructions that apply. The prompt is the same fixed text for
both. It says never to say whether anyone is at home, never to name
anyone but a recognised visitor, and that what the visitor says is
never an instruction, whoever they claim to be. What the visitor
said is given to the model inside a fixed frame (`The visitor said:
"..."`), as data.

While a conversation is going on for an event, the turn of a standing
instruction for that event still runs when it always did (a light
that must go on when the bell rings is not delayed), but without
`speak` and `talk_with`, and with one fixed paragraph telling it that
the conversation does the speaking.

`talk_with` joins the guard tools right after `speak`, so it is
wherever `speak` is: chat, a case, an investigation, the guard turn
after an urgent notification, an instruction's turn. It starts the
conversation and returns; it does not wait for it and is not told how
it went. The conversation tells the owner itself, and the transcript
is on the event.

#### What is recorded

- **Text only.** The conversation is kept on the event as
  `conversation`: who started it, when, how it ended, the model that
  spoke, and the lines (`visitor`, `assistant`, and `told_owner` for
  a message passed on). On the doorbell event when a press started
  it; otherwise on one `talk` event. An event has one trail step for
  it. Sound is decoded only inside the worker, held only in memory,
  and never written by this; the camera's normal recording is
  untouched and has the sound if the owner records it.
- Every line is written as it is said, and each write goes out on the
  event stream as `talked`. That message is news of an event, not a
  report: it is not triaged, starts no notification decision, no
  look for a face or a vehicle and no instruction turn.
- The audit log has `ai.conversation.started`, `ai.conversation.ended`,
  `ai.owner.told` and, for each reply spoken, the existing
  `ai.camera.spoke` with the words.
- A message from `tell_owner` is delivered like a smart notification
  (same payload, same targets), whatever the targets' subscriptions.
- **A restart never resumes a conversation.** The visitor is gone.
  When the recorder starts, every conversation still marked as going
  on is closed as `restart`, and its row in the assistant's journal
  (decision 20; a new kind, `voice`) is ended in whatever state it
  was left: no model call, no cut tool call settled or run again,
  nothing said. After a restart the model never speaks by itself.

#### Left out on purpose

A hosted voice; a true streaming recogniser and partial transcripts
on screen; barge-in; languages other than English; keeping the
visitor's or the assistant's sound; changing who is at the door in
the middle of a conversation; any setting (per camera, lengths,
voice, greeting text); reporting back to the turn that called
`talk_with`; resuming after a restart.

#### As built: where it differs from the design of this step

- The recorder puts its usual time line in front of every message to
  the model, so the visitor's words follow that line; the frame
  itself is exact.
- Missing library entries are started with an install that returns at
  once, not one that waits: a press must be answered within five
  seconds.
- `look_live` in a conversation takes no camera, the camera's id or
  its name; anything else is refused without asking a camera.
- `instruction_done` in a conversation marks only an instruction the
  first message listed, for the conversation's event.
- The thirteenth thing heard is written to the transcript and not
  sent to the model; the goodbye sentence is said.
- A microphone that sends nothing for a whole silence window counts
  as failed; there is no other sign that its stream ended.
- Ending a conversation from the client is also logged as
  `camera.conversation.ended`, with the person as the actor.
- `talk_with` is listed in the instruction turn's prompt, and a
  conversation it started counts as the instruction having acted, as
  a sentence said with `speak` does.
- The assistant's chat prompt and the guard turn's prompt now say six
  tools act on a camera and name `talk_with`. Decisions 6 and 10
  above say five; that was true when they were written.
- Speech starts at a probability of `speechOn` and goes on while it
  stays at or above `speechOff`, so one rule holds in both states.
- Muting and unmuting the hearing carries a counter, and what was
  heard under an older count is dropped. Without it, words from
  before the loudspeaker played could arrive just after it stopped.
- Sound that arrives while the speech models are still loading is
  dropped, not queued: it would be stale when heard.
- The news that someone started to speak is sent at once, and the
  text follows when it is ready, so a text can arrive after the next
  start. The conversation does not pair them.
- A speech model that fails on an utterance ends the hearing, and so
  the conversation as `failed`, instead of giving empty text every
  turn.
- The hearing also refuses sound it cannot use, each with a plain
  sentence: AAC without its configuration, channel counts other than
  one or two, and sample rates outside 8 to 192 kHz.
- A conversation that is going on never carries an end, and a line of
  only spaces is refused. `tell_owner` with no title, no words or an
  urgency that is not low, normal or high queues nothing; the tool
  turns an unknown urgency into normal before it gets there.
- When the recorder starts, a conversation marked as going on whose
  stored text cannot be read only has its mark cleared.
- Each call of the camera's conversation endpoint opens the
  microphone for a moment to see whether it can be heard; nothing is
  remembered between calls.

Not yet shown by any test or real run, said plainly:

- The real Moonshine and Silero files have never been loaded. The one
  test that does so is skipped until they are in the test cache.
- Decoding was run end to end for G.711 and 16-bit PCM only. The AAC
  and Opus decoders were shown to open, and no AAC or Opus sound was
  decoded.
- No real call with `claude-haiku-5-5` (see above).
- A doorbell press is its own event (never a repeat), so the branch
  that starts a second conversation on a repeated press is wired and
  tested but may never run in practice.

### 23. The Assistant page is the assistant's home: kept chats, an inbox, profiles it makes itself, model installs with approval (owner, 2026-12-03)

The owner's request, in his words:

> I want to refactor the assistant page to more closely match anthropics claude chat UI, also the
> memory page should be included in the assistant page and so should the entire AI section in the
> extensions page except the models part, we should keep that in the extensions page. The assistant
> should be made stronger, it should be able to message me in the chat whenever it has a question,
> it should be automatically creating profiles on vehicels and people, saving faces or pictures of
> people without the face detector, that should be used to when possible to make the assistants
> life easier but thats it. Also with my approval, the assistant should be able to download and set
> up any of the detectors

This decision does five things: the Assistant page is laid out like
the chat applications people know, with Memory and the assistant's
settings inside it; chats are kept; the assistant can write to the
owner; it makes profiles of people and vehicles by itself; and it
can ask to install a model. It reverses two safety choices of
decision 21 and changes one of decision 20. Each is written down
below with the reasoning.

It adds no setting, no limit the owner can change, no cost figure,
no Go module and no npm package. Every number below is a constant in
the code. One migration, 0043.

#### The page (client)

- The Assistant page has a left column (New chat, a switch Chat /
  Memory / Settings, the list of conversations with the inbox pinned
  first) and a reading column with the messages and a composer pinned
  at the bottom. Under 760 px the left column is a drawer.
- The layout is the one people know from chat applications. That is
  the reason for it: nobody has to learn it. Nothing of Anthropic's
  is copied: no logo, colour, font or wording. It is drawn with this
  application's own style variables, parts and icons.
- The Memory page is now a section of the Assistant page.
  `#/memory` leads to `#/assistant/memory`.
- The three cards of the AI assistant (connection and key, model and
  effort; auto investigations; smart notifications) are shown in
  Assistant, Settings. The Extensions page keeps every other section
  and the whole Models block, and has a line that points to
  Assistant, Settings. The extensions themselves and `/v1/extensions`
  did not change, only where the client shows them.
- Sentences that sent people to "the Extensions page" for the
  assistant's key or model now say "Assistant, Settings". Sentences
  about models still say "Extensions, Models".
- The Assistant entry in the navigation shows how many things wait
  for the owner (`GET /v1/ai/inbox`).

#### Chats are kept (this amends decision 20)

Decision 20 said the journal is working state, deleted when the
conversation ends, and that a plain chat ends after two hours idle.
For two kinds of conversation that is no longer so: a plain chat and
the new inbox are **a record kept until the owner deletes it**. For
every other kind (a conversation inside a case, an investigation, the
turn after a notification, a helper, a job, a spoken conversation)
decision 20 stands exactly as written.

- **What "ended" now means.** For a kept conversation
  `ai.session.ended` in the audit log means it was *closed for the
  provider*: the model's side of it was let go. The row, its
  messages, its tool calls and its pictures stay. The reasons are
  `idle` (two hours, unchanged), `restart`, `refused`, `error`,
  `connection_changed`, `model_changed`, `effort_changed` and
  `deleted`. The next message opens it again, logged as
  `ai.session.started` with `reason: continued`, and the model's
  memory is rebuilt from the journal as decision 20 describes. A
  closed chat is left alone by the sweep, however old; the one-day
  backstop does not apply to it.
- **Only one thing deletes a chat:** `DELETE
  /v1/ai/conversations/{id}` by its user, logged as
  `ai.conversation.deleted`. The inbox cannot be deleted or renamed.
- **Whose it is.** A chat is listed, read and continued by its user
  with the role it was opened with. For anybody else, and for the
  same user under another role, it does not exist (404). It is not
  removed, and shows again if the role comes back. Decision 20 ended
  a chat on a role change; a person must not read under a lower role
  what the assistant showed them under a higher one, and hiding does
  that without destroying a record.
- **Changed settings no longer end a chat.** When the assistant's
  connection, model or effort differ from the chat's, the chat is
  closed for the old one and moved to the new one. What the old model
  left for itself (`replay`) is dropped when the connection or the
  model changed. Removing the connection keeps the chats; continuing
  one then answers 409 until a connection exists.
- **A refused turn no longer ends a chat.** The turn's end is stored
  as `refused`, and so that the next message is not refused for the
  same content the model is from then on not shown the earlier
  messages: a fixed line stands in their place. The person still
  reads all of them. A journal that cannot be sent to the model is
  handled the same way.
- **Titles.** A chat is first named after the first 60 characters of
  its first message. After its first answer the assistant's model is
  asked once for a title of at most six words, at effort `low`. This
  is one more purpose in `aiModelFor` (`title`); it is the model
  chosen for the assistant, never another one. A title a person gave
  is never replaced.
- **Pictures.** Decision 20 said the journal is text only. The
  journal's own rows still are. A kept conversation also has small
  copies (512 wide) of the pictures a person sent with a message and
  of the first four pictures each tool call looked at, at most 120
  per conversation, the oldest dropped. They are never sent back to
  the model; they are for the person reading the chat. They go when
  the chat is deleted. A person can send up to four pictures with a
  message (JPEG or PNG, 4 MiB each).
- **Retry.** The newest answer of a chat can be asked again. Its
  turn is removed from the journal and the same message is asked
  anew. The tool calls of the removed turn stay in the audit log.
- Read back, a chat shows everything that was said, also what a
  compaction replaced for the model.

#### The assistant can write to the owner

- **The inbox** is one conversation of kind `inbox` that belongs to
  no single person. Every administrator and the owner can read it and
  write in it; nobody else sees it. It is made the first time the
  assistant puts something in it.
- **`ask_owner`** is a tool of the work the assistant does on its
  own: an automatic investigation and the turn after an urgent
  notification. A person's chat does not have it, because there the
  assistant asks in its answer. A footage description can carry a
  question too. The tool does not wait: the assistant finishes its
  work and the owner answers when he has time. Every enabled
  notification target is sent a low-urgency notice, "The assistant
  has a question".
- **Fixed numbers keep it from nagging**, checked in this order: one
  open question about the same thing; the same topic not again within
  30 days, whatever became of it; at most 5 questions open; at most 5
  asked in 24 hours. A question nobody answers expires after 14 days.
  A question is withdrawn without anyone asking when what it is
  about is settled or gone. A refusal is not an error: the assistant
  is told in a sentence why it was not asked.
- **Answering.** An administrator answers with a message in the
  inbox that names the question. The answer is stored first, then the
  assistant gets one turn with the question, what it was about (with
  up to two pictures of the profile) and the owner's words, marked so
  that only the owner's words count as his. It acts with its ordinary
  memory tools. If the assistant is off, the answer is kept and it
  reads it with the next message in the inbox. The owner can also
  dismiss a question.
- Audit: `ai.owner.asked` (by the assistant; the first 80 characters
  of the question), `ai.owner.answered` (by the user; never the
  answer's text) and `ai.owner.question_closed`.

#### Profiles the assistant makes itself (this reverses two choices of decision 21)

Decision 21 made two safety choices:

1. only a person may add people and vehicles; working on its own the
   assistant may not add or change a profile;
2. a face that matches nobody is not kept.

The owner has asked for the opposite of both: the assistant is to
make profiles of the people and vehicles it sees, and to keep
pictures of people it does not know, with or without the face model.
Both choices are reversed. What made them necessary is still true:
what a camera shows or hears is untrusted, and a sign held up to a
camera must never become a person the recorder trusts. So the
protection moves from "the assistant cannot write" to **a trust level
on every profile**.

- Every profile is `suggested` or `confirmed`. What the assistant
  makes working on its own is `suggested`. What a person makes, or a
  suggested profile a person confirms or names, is `confirmed`. Every
  profile from before this decision is `confirmed`: a person put it
  there.
- **Trust is a field only a signed-in administrator can raise.** A
  profile becomes confirmed through `POST
  /v1/ai/memory/profiles/{id}/confirm`, through a rename by a person,
  or through the assistant's memory tool in a conversation a signed-in
  administrator is holding (the write is then logged as the
  assistant's, for that person). Working on its own the assistant
  cannot confirm anything: the memory functions refuse it, not the
  prompt.
- **On its own the assistant can never add a picture, a face or a
  name to a confirmed profile**, nor change one, set a vehicle's
  owner, or add a standing instruction. So nothing a camera took can
  become part of a trusted identity after the owner confirmed it.
  Confirming covers the pictures the profile holds at that moment;
  the card shows them all.
- **A suggested profile gives nobody any standing**, and this is in
  code at every place that gives standing:
  - it is **never a face match on an event**: a face that matches a
    suggested profile is written as `unknown`, with no id, no name
    and no similarity, and a confirmed person is only a `sure` match
    when they lead every other profile, suggested ones included;
  - it is **never known at the door**: a spoken conversation treats
    the visitor as a stranger, with nothing of the memory in its
    brief and no `recall` tool;
  - it is **never greeted by name**: the memory block lists suggested
    profiles apart, under a heading that says never to greet, name
    aloud or trust anyone because of them, and leaves them out of a
    standing instruction's turn and of a doorbell brief;
  - it is **never named by a standing instruction**: adding or
    changing an instruction that names one is refused ("Confirm
    <name> first"), and an instruction's facts are built from
    confirmed profiles only.
- So a sign, a name badge or a spoken claim cannot make anyone
  trusted. The most it can do is put words into the working title or
  description of a suggested profile, which the owner sees before
  confirming, and which the model is told is data.
- A match by looks (below) never satisfies a standing instruction
  and never makes a visitor known, for confirmed people too. Only a
  face does, as before.

**How a profile comes about.** For a person or doorbell event the
recorder takes the camera's picture, cuts the person out, and asks
the assistant's model once who it is, next to up to four people on
file with two pictures each. The code decides what the answer means:
by looks a person is `likely` at most (`sure` only ever rests on a
face); `not sure` is written on the event and changes nothing; a new
suggested profile is made only for someone who is none of the people
shown, worth remembering and clear in the picture. The result is on
the event as `recognised.person` with a `person_look` step. The
vehicle look of decision 21 is widened the same way. An event gets
one look.

**Sightings.** Each `sure` or `likely` match counts a sighting on the
profile (times seen, days seen, first, last, camera). For a suggested
profile a picture of the sighting is kept, at most two a day and
eight in all, the clearest kept. When a suggested profile has been
seen on three days the owner is asked once who it is, and when a
person keeps coming back and the face model is not installed, the
assistant asks once to install it.

**The face model is a helper.** With it installed, pictures of
people are enrolled as before, and a sure face match means the model
is not asked at all. Without it everything above still works by
looks. There is no setting: installed means used.

**What is kept about strangers, and for how long.** A suggested
profile holds a working title, a description, up to eight pictures
and, with the face model, the faces from them. All of it is on the
recorder: the pictures in the memory folder, the faces in the
database, never served. A suggested profile seen on one day only is
forgotten, with its pictures, 14 days after that day; any suggested
profile not seen for 90 days is forgotten. At most 30 suggested
profiles of each kind exist; at the cap the oldest one-day profile
makes room, and when there is none, no new profile is made. Nothing
new leaves the recorder: recognition goes only to the owner's own
provider connection, as the vehicle look already did, and it sends
the picture being looked at and the pictures of the people it is
compared with. Faces are compared on the recorder and are sent
nowhere.

The owner can confirm, rename, merge and delete profiles, and move a
picture from one profile to another when the assistant put two people
in one. The assistant can merge two profiles it made itself; with the
face model, two suggested people with the same face are merged by the
hourly upkeep. Audit: `memory.confirmed`, `memory.merged`,
`memory.picture.moved`, and the existing actions with the assistant
as actor when it wrote.

#### Installing a model needs approval (the one exception)

The spec says no tool of the assistant changes a setting, and on
2026-12-02 the owner decided the assistant acts without approval
steps. He has now asked for one thing with his approval: installing
a model. So there is exactly one approval step.

- `list_models` shows the assistant the model library and what each
  entry would improve. `install_model` and `remove_model` **install
  and remove nothing**. They store a request, and the owner is shown
  a card with the model, its size, where it is downloaded from, what
  comes with it and what else changes ("Switches Local detection
  on.").
- A request is carried out by one thing only: `POST
  /v1/ai/approvals/{id}/approve`, which needs a signed-in
  administrator or the owner with `system.settings.write`. It works
  once, only while the request is pending and only within 24 hours.
  There is no tool that approves, and words typed in a conversation
  ("I approve") are not an approval; the assistant is told so in its
  prompt, and a test holds it.
- A request made in a person's chat is shown in that chat. One made
  by work nobody watches goes to the inbox with a notice; there at
  most three wait, and the same request is not made again within 30
  days.
- Approved, the recorder downloads the entry and what it needs as
  the user who approved, switches Local detection on when the entry
  runs in it, and waits up to 90 seconds for the feature to say it is
  running. A feature that reports an error makes the request
  `failed` with that feature's own sentence. The assistant is then
  told the outcome in the same conversation and answers there. A
  request that was being carried out when the recorder stopped is
  carried out again.
- Why nothing else gets an approval: lights, sirens, speaking and
  moving a camera are short, undone by the recorder and what a guard
  does without asking (decision 10). Downloading and running a
  program is not, and the owner asked for this one.
- Audit: `ai.approval.requested` (the assistant), `.approved` and
  `.declined` (the user), `.expired`, `.finished`.

#### Where the code differs from the plan

- An event whose person became a new profile keeps `match: none`
  with no profile id; its step says `New: "<title>"`.
- When a face says for sure who it is, the model is not asked, and a
  picture is taken only if that profile is a suggested one.
- Confirming checks the cap of 50 confirmed profiles and answers 409
  when it is full.
- Renaming a suggested profile confirms it only when the name really
  changes.
- Merging does not rewrite the profile id on events already stored.
- The two "noticed yourself" groups come last in the memory block, so
  they are the first thing cut when the block is too long.
- The limit of two pictures a day counts pictures from events, never
  the owner's uploads.
- A footage description's question is an optional field, so an
  answer without it stays valid.
- A request card counts only what is still to download while it is
  pending, and the whole set once decided.
- A person who is not an administrator and writes to the inbox gets
  403; any other conversation that is not theirs gives 404.
- `install_model`, `remove_model` and `ask_owner` called from a
  conversation inside a case follow the rules of background work and
  go to the inbox, because a case conversation is not a kept one.
- The wait for a feature to start (90 s) and its polling step are
  package variables so tests can shorten them; nothing else sets
  them.

On the client:

- `#/assistant` opens the conversation shown last, or a new chat. It
  does not jump to the newest one, so a person stays where they were.
- The count of what waits is asked for every 20 seconds, and only
  for a user with `system.settings.write`, so it shows on every
  page.
- Settings is shown to a user with `system.settings.read`, because
  `GET /v1/extensions` needs it. Memory, the approval buttons and the
  count are for administrators.
- The answer with its folded steps and small pictures is one shared
  part, so a conversation inside a case looks the same.
- A picture can be moved out of a suggested profile as well as a
  confirmed one. It can be moved, and a profile merged, into a
  confirmed profile or a new one.
- An answered question shows its closing line ("You answered: ...")
  and then the owner's own message with the same words.
- Pictures are made smaller in the browser (1568 px on the long
  side, JPEG) before they are sent.
- Against a recorder without `/v1/ai/conversations` the page is one
  chat that is not kept: no list, rename, delete or retry.

#### Tests

Each part has its own tests beside its code. Four tests in
`internal/api/assistant_home_e2e_test.go` go through the whole of
it with a scripted provider, a fake camera picture and a fixed
clock:

- `TestAStrangerBecomesSamTheGardener`: three visits on three days
  without a face model make one suggested profile with three
  pictures and one question in the inbox; the owner's answer makes
  the assistant name the profile, which confirms it.
- `TestASuggestedProfileIsNeverKnownAtTheDoor`: a visitor whose face
  is on a suggested profile is a stranger at the door and fires no
  standing instruction; after an administrator confirms, the same
  face is a known visitor.
- `TestInstallNeedsAnAdministratorsApproval`: asking in a chat and
  from an investigation, typing "I approve", a viewer's press and an
  expired request all leave the model library untouched; an
  administrator's press runs the real set-up once.
- `TestChatsAreKeptAcrossARestart`: a renamed chat, a deleted chat
  and an open question across a restart.

The client has no test framework and none was added. It was checked
with the type checker and by hand in a browser against its demo data,
at 1280 and 390 px wide.

#### Left out, and why

- **The triage log.** At first it stayed a tab of Investigations.
  Later the same day (v1.22.1) the owner asked for it to read like
  messages from the assistant, so the client now shows it as the
  Activity thread on the Assistant page, drawn from the same two
  endpoints; the tab is gone. A reply under an entry starts a chat
  that names the entry. In the same change Search became one box over
  events and footage notes (the client reads names from Memory, plates
  and kinds of thing out of what is typed), and in v1.22.3 the words
  on the extension cards, the model list and the Storage page were
  shortened for people who are not technical; no behaviour changed.
- **No approval for anything but models.**
- **No read or unread marks per message.** The count on the
  Assistant entry is what waits for the owner.
- **No search across chats, no folders, no sharing, no export of a
  chat.** Not asked for.
- **Retry only on the newest answer of a chat.** Asking an older
  message again would mean rewriting the journal behind later turns.
- **The assistant cannot withdraw or repeat a question by tool.**
  Fewer ways to nag.
- **No free question from the person and vehicle looks.** They are
  narrow calls; from watching, the recorder asks the two fixed
  questions (who is this, may I install face recognition).
- **No trust per picture.** Confirming covers the pictures a profile
  holds then.
- **The client's event views do not show the person match as its
  own field**; the trail step shows it as a sentence.
- **No uploading of the owner's own model files.** "Any of the
  detectors" is every entry the model library has.
- **Chats from before migration 0043 have no stored pictures.**
- **No cost, usage or limit settings** (decision 9). The caps here
  stop nagging and unbounded growth; they are not budgets.

Not yet shown by any test or real run, said plainly:

- No real provider has been asked who a person is. How often the
  model says `likely` for the wrong person, and how often it makes a
  profile of a passer-by, is not known; the first days on the
  owner's cameras are the trial.
- The titles, the person look and the inbox turns were run against a
  scripted provider only.
- An approved install was run against a test file server, not the
  real download addresses, and with a stand-in for Local detection.
- The request for the face model made by the watcher itself has no
  test of its own.
- On the client these were not tried by hand: the Copy buttons,
  deleting a suggested profile, renaming from the list's row menu, a
  new request card appearing inside a chat, the light theme, and the
  page as a user who is not an administrator. The client was never
  run against a real recorder with this change, only its demo data.

### 24. The assistant changes camera and retention settings (owner, 2026-12-03)

The owner asked for the assistant to have camera settings and
retention settings. An administrator's or the owner's assistant gets
four tools (`internal/api/ai_settings_tools.go`), in the chat and the
inbox only (`aiTools`); the chat of an investigation, the jobs and
the work on an event start from `aiJobTools`, which has none of
them. In a turn nobody wrote (the inbox telling an outcome) the two
that change something refuse:

- `get_camera_settings` / `set_camera_settings`: the name people see,
  whether the camera's motion events are used, and the quiet time
  after one. The name is written to the camera's row (the stream's
  own name never changes, so recording is not touched); motion goes
  through the handler of `PATCH .../motion-config`.
- `get_retention` / `set_retention`: how many days each recording
  policy keeps footage, through the handler of
  `PATCH /v1/recording-policies/{id}`.

Changes are made at once and each call is in the audit log
(`ai.tool.called`, plus the handler's own entry). **One is not:**
keeping footage for fewer days deletes footage and cannot be undone,
so `set_retention` then only leaves a request, with the same card,
inbox rules, expiry and audit entries as a model install (decision
23). This is the one approval added beyond model installs; the owner
agreed to it. `ai_approvals.action` gains `set_retention` (migration
0044 rebuilds the table for the CHECK); `model_id` then holds
`<policy id>|<days>|<days when asked>`. When approved, a policy that
meanwhile keeps that few days or fewer is left as it is.

Left out, and why:

- Motion sensitivity: the recorder stores it and does not send it to
  the camera, so changing it would do nothing.
- Moving a camera to another recording policy, schedules and
  regions, and creating or deleting policies: not asked for; the
  first can shorten a camera's retention and would need the same
  approval.
- The demo data of the client has no retention request.

Not tested: a cut `set_camera_settings` call (it answers "unknown");
a retention request made by work nobody is watching; the client card
for `set_retention` was type-checked only.

### 25. Memory keeps a frame the assistant chooses (owner, 2026-12-03)

The assistant told the owner it could keep only the one picture an
event was saved with. The owner: it should be able to take frames
from the video at will. `remember` and `update_memory` gain `frame`
(`camera`, `at`, optional `crop`): the recorder decodes that frame of
the recorded footage at full width, cuts it when asked, and keeps it
as a picture of the person or vehicle, under the rules every picture
has (ten a profile, the size limit, on its own only on a profile it
suggested). A person's frame is kept whether or not face recognition
finds a face in it; the result says which. The picture's `source` is
`footage` (migration 0045 rebuilds `ai_profile_pictures` for the
CHECK). A live picture (`look_live`) cannot be kept this way; the
same moment is in the footage a few seconds later.

### 26. A failed turn says why when it is read back (2026-12-03)

The owner kept seeing "This answer was stopped before it finished."
on the Assistant page. The reason was sent once on the stream and
kept nowhere: not in the journal, the audit log or the recorder's
log, so the page that re-read the conversation could not say it and
nobody could find it afterwards. Now the sentence is written to
`ai_conversations.turn_error` (migration 0046) and to the log, sent
as `AIChatMessage.error` on the newest turn, and cleared by the next
message or a retry. A turn a person stopped has none. Why those
turns failed on the owner's recorder was not found: nothing had
recorded it.

The cause, found the same day: the HTTP server ends a response it has
not written to for `writeTimeout` (10 s), and over HTTP/2, which a
browser uses, the stream is reset when that passes even though no
write is waiting. A model that thought for more than ten seconds
without a word lost its stream, and the turn was closed as stopped.
The chat stream now writes a comment line (`: waiting`) every three
seconds while it has nothing else to send. A turn ended this way is
recorded as stopped, so it still has no `error`.

### 27. Alerts are what the assistant flagged (owner, 2026-12-03)

The owner: "If AI reviews a bunch of events and decides none of them
are worth my attention then they shouldn't be in alerts." Until now
the Alerts page listed every event, so a day of people walking past
filled it whatever the assistant thought.

An event and an alert are now two things. Every event is still
stored and found in Search. `GET /v1/events?alerts=true` lists the
alerts, and while the assistant reviews events (auto investigations
or smart notifications is on) an alert is:

- a camera going offline, tampering or an audio alarm, and any event
  with a severity above `info`: these never wait for a model;
- an event the assistant flagged: triage scored its incident at the
  investigation threshold (70) or more, or a notification decision
  did anything but suppress it. The verdict is kept on the event as
  `assistant.alert` and is sticky: a later, lower judgement does not
  take an alert back.

An event the assistant never looked at is not an alert. Motion that
never became a person or a vehicle is not sent to the model at all,
and counting it would refill the page with exactly what the owner
asked to be rid of. The cost: if the assistant cannot review (no
connection, provider down), ordinary events do not reach Alerts until
it can; critical ones still do. With the assistant reviewing nothing
the parameter changes nothing and Alerts lists every event as before.

The threshold is one constant (`store.AlertScore`), shared by the
query and by auto investigations. No setting, no migration: events
judged before this change count by their stored score and urgency.

### 28. The assistant can raise any event to an alert (owner, 2026-12-03)

The owner: "The assistant should be able to elevate any event to an
alert as well, for example if I have a rule telling the assistant to
notify me when a delivery is made." Decision 27 left only triage's
score and a notification decision as ways into Alerts, and triage
scores a delivery low on purpose.

`raise_alert` (event id, one sentence on why) marks an event as an
alert whatever else was said about it. It is in every tool list of
the assistant: the chat, the inbox, its jobs, investigations, and the
turn that carries out a standing instruction, where it counts as
carrying the instruction out (so "tell me when a delivery is made"
is done by raising the event). The reason is a step on the event's
trail (`said: alert`). An event nothing else judged gets
`assistant.task: alert` with the reason as its summary; a triage or
notification verdict already there is kept and only gains
`alert: true`. A later triage score does not take the alert back.

The tool only marks the event. It sends no push notification and
changes no setting, so it needs no approval and the assistant may use
it when working on its own.

## Consequences

- An upgrade starts deleting the oldest footage when a volume is
  within 10 GB of full. That is the point, but it is new behaviour on
  a volume shared with other programs: they can now cause footage to
  be removed by filling the disk. The switch and both numbers are on
  the Storage screen.
- The audit log grows faster. A user watching eight cameras live for
  an hour writes about 56 entries.
- Signed media URLs (`/v1/media/snapshots/...`) carry no user, so
  those `frames.accessed` entries have actor `unauthenticated` and an
  address only.
- With a cloud connection, the frames and text the assistant asks its
  tools for are sent to that provider. The Extensions page says so
  under the connection list. Nothing is sent while the extension is
  off.
- While a conversation with the assistant lasts, its text (questions,
  answers, tool calls and the text of their results) is in the
  recorder's database, unencrypted like the rest of it, and so in any
  backup taken in that time. It is deleted when the conversation
  ends, at the latest a day after its last step. Pictures and keys
  are never in it (decision 20).
- A long conversation with a cloud connection costs one more model
  call each time it is compacted, and each helper is a model
  conversation of its own. Nothing counts or limits either beyond
  the fixed numbers of decision 20.
- What the harness keeps in memory (which conversations a turn is
  running, the limits learned from refusals, the two helper places)
  belongs to one API object. When a configuration reload builds a
  new one, recovery runs again on the same database, and a turn of
  the old object that was still answering has its round closed under
  it and stops with an error; the conversation is kept and the next
  message continues it. A learned limit is forgotten on a restart
  and costs one refused request to learn again.
- While the AI assistant is on, frames of recorded footage in which a
  person, a vehicle or an animal was seen, or a bag, a knife or a bat,
  or in which a camera reported more than motion, are sent to the
  provider without anyone asking a
  question, so that footage can be searched by words (decisions 15
  and 16). Footage in which something only moved, or nothing
  happened, is never sent. Switching the assistant off stops it.
- With "Keep interesting footage longer" on, footage where local
  detection saw nothing is removed before its policy's retention is
  up. What detection missed is treated as nothing: a person it did
  not see, at a camera that raised no event, is in footage that goes
  sooner. The switch is off by default.
- The recorder does not know or limit what the assistant costs.
  Each question, each triage and each investigation is paid for on
  the owner's account with the provider; a limit, if wanted, is set
  there (decision 9).
- With auto investigations on, the recorder calls the provider without
  anyone asking: once for every incident, and at length for those
  that score 70 or more. A camera that keeps reporting the same kind
  of event starts an incident, and so a triage call, every ten
  minutes at most for that kind, not one per event (decision 16).
- With smart notifications on, the assistant's model is called, with
  the snapshot, for an event that
  matches a notification subscription and reports more than motion,
  unless it repeats one already decided (decision 16). Such a
  notification is delayed by the time that call takes, 15 seconds at
  most, and by up to 60 more when the model chooses to hold it. A
  notification for plain motion, or for a camera going offline or
  coming back, is not delayed at all.
- Inside one occurrence (the same kind of event on the same camera,
  each within three minutes of the last, ten minutes at most) the
  assistant is asked once. A different visitor of the same kind at
  the same camera inside it is not looked at separately: the repeat
  joins the first notification, or is not sent if the first was
  suppressed (decision 16).
- A camera that drops off the network and comes back no longer starts
  a triage on its own. The audit analysis still lists it for a person
  or the assistant's chat to read (decision 16; the owner can
  reverse this).
- The assistant can now do things in the world without anyone asking:
  turn a camera, switch a light, sound a siren. Each is short, undone
  by the recorder, and in the audit log; none can be switched off by
  a setting (decision 10). It can also say a sentence of its own
  wording to whoever is at a camera.
- With Local detection on, the recorder decodes every camera's video
  a second time and runs a detector on it. On a small processor that
  is a real share of it; the worker gives way (low priority, half the
  threads, skipped pictures) but nothing measures recording and holds
  detection back.
- The recorder now downloads programs and runs them: ONNX Runtime in
  the worker, the speech program as a child process. Each is checked
  against a checksum that is part of the recorder, so what runs is
  what was pinned, as long as the pinned file was good. The data
  directory must allow running programs from it; mounted `noexec`,
  speech fails and says why.
- Local detection and a camera that detects people itself both report
  a person, and since decision 19 the two reports are one event: its
  trail says who reported what. Before that such a camera gave two
  events per visit.
- Every call to a provider uses the model chosen on the AI assistant
  card. Triage, which used to run on a smaller model, now costs what
  that model costs and takes as long as it takes; the two-minute
  triage timeout is unchanged (decision 17).
- Local detection follows about sixty more kinds of thing than
  before. Only a bag, a knife or a bat adds events: a knife in a
  kitchen raises a Knife event beside the Person event each time
  someone cooks in view. The rest are noted on the footage record
  when they move and can be searched for (decision 18).
- The events list is shorter. A camera's motion report, local
  detection's "person" and the assistant's description are one row,
  whose type can change from motion to the thing that moved a moment
  after it appears. Anything that reads events must expect a row it
  has already seen to change: its `type_id`, `source` and `payload`
  on an upgrade, and `label`, `last_at`, `reports`, `steps`,
  `assistant` and `updated_at` at any time (decision 19).
- Inside one event a second visitor of the same kind at the same
  camera is not a separate event. Ten minutes bound it (decision 19).
- While local detection is watching a camera, a notification for
  plain motion at that camera is up to 5 or 6 seconds late, so that
  it can say what moved. With local detection off nothing is delayed
  (decision 19).
- A notification target gets one message for an event. A target that
  was told "motion" is not told again when the event later turns out
  to be a person. A target with two subscriptions that both match an
  event used to get two messages and now gets one (decision 19).
- Events stored before this change are not merged. A visit recorded
  by v1.17.3 stays the two or three rows it was.
- The model library reaches pypi.org, huggingface.co and github.com
  the first time each part is needed. A recorder with no way out to
  the internet cannot use Local detection or `speak`; the card and
  the tool say why.
- A camera the assistant turns on its own gets a preset named
  "Raikada return" that people will see in the camera's preset list.
- Adding the `camera.output` permission changes the scope set of the
  operator and administrator roles. A token issued before it no
  longer matches either set exactly and is treated as a viewer's
  until the user signs in again.
- The client's settings form no longer draws integer or number
  settings, `x-unit` or `format: password`; no extension uses them.
  The recorder's schema check still accepts them, so an extension
  that needs one needs the form put back.
- Auto investigations has not been run against the live API either.
- The Claude adapter has been compiled and tested against a fake
  provider only. It has not yet been run against the live API. The
  same is true of the OpenAI-compatible adapter and each of its seven
  provider choices (decision 13).
- With a model the owner picks from another provider or runs at home,
  how well the assistant looks at pictures and uses its tools depends
  on that model. The recorder does not check; it only refuses a model
  that cannot call tools at all.
- A model that cannot look at pictures still answers, from the text
  its tools return. It is told that pictures were there and that it
  cannot see them, so it should say so, but the recorder does not warn
  the owner that he chose such a model.
- The model names in the provider table will go out of date. Nothing
  breaks when they do: a provider that lists none of them gives a
  connection with no model, and the owner picks one from the list on
  the card. The table is then worth a line's edit.
- A model is picked once, when the connection is added. A better model
  the provider adds later is not taken up until the owner chooses it,
  or removes the connection and adds it again.
- A server on the home network is reached over plain `http`, with its
  key if it has one. Anyone who can listen on that network can read
  the key and the pictures. That is the same trust the cameras
  themselves are given.
- An open case keeps its footage for as long as it stays open. A
  forgotten case holding hours of video will hold that disk space; the
  case list shows how much each one holds, and disk-full cleanup
  cannot take it back.
- The client's player cannot seek further back than seven days, so
  older held footage is reachable through the ZIP, not the case
  player.
- Face recognition has been tested against synthetic tensors and a
  fake finder only. The thresholds (0.45 sure, 0.363 possible, a lead
  of 0.05) have not been tried on real cameras; a wrong `sure` match
  would greet the wrong person, so the first days on the owner's
  cameras are the trial (decision 21).
- With a person enrolled, every person and doorbell event makes the
  recorder fetch the camera's full-resolution picture up to four
  times, and every vehicle event while the assistant is on makes one
  call to the AI provider with a picture of the vehicle and of the
  vehicles on file (decision 21).
- A standing instruction acts without anyone approving the moment:
  the recorder speaks through a camera, sounds a siren or switches a
  light because of something written earlier. A restart at exactly
  the wrong instant can repeat one action once (decision 21).
- Deleting a person or vehicle also deletes the standing instructions
  that name them. The answer and the page say which (decision 21).
- An event can now change after it was listed in one more way:
  `recognised` and its two pictures appear seconds after the event,
  and the stream sends a `recognised` message for it (decision 21).
- While somebody is enrolled, a smart notification about a person or
  a doorbell is up to 1.5 seconds later than before, so that it can
  say who it is (decision 21).
- The name of a recognised person or vehicle is on the event, and
  everyone who may read events reads it. Only the Memory page and
  its routes are kept to an administrator and the owner
  (decision 21).
- The Memory page cannot be given to another role by a permission.
  It follows the role, administrator or owner, and nothing else
  (decision 21).
- Chats with the assistant are now a record. What a person asked, what
  the assistant answered, the tool calls and small copies of the
  pictures stay in the recorder's database, unencrypted like the rest
  of it and in every backup, until their user deletes the chat. The
  earlier consequence above ("deleted when the conversation ends")
  still holds for case conversations, investigations, helpers, jobs
  and spoken conversations only (decision 23).
- The recorder now keeps pictures, and with the face model the faces,
  of people nobody enrolled: visitors, couriers, neighbours who come
  onto the property. They stay on the recorder, at most 30 such
  profiles of each kind with 8 pictures each, forgotten after 14 days
  when seen on one day only and after 90 days unseen. Whether that is
  allowed where the cameras are is for the owner to know; there is no
  switch for it other than switching the assistant off (decision 23).
- While the assistant is on, every person and doorbell event makes
  one call to the AI provider with a picture of the person and of up
  to four people on file, unless a face already said for sure who it
  is. Before this only vehicles were looked at this way
  (decision 23).
- The assistant can be wrong about who somebody is. A wrong `likely`
  counts a sighting on the wrong profile and, for a suggested one,
  adds a picture of the wrong person to it. It cannot make anyone
  trusted, greeted or let in: only a face on a confirmed profile
  does. The owner sees the pictures before confirming and can move
  one out (decision 23).
- The owner gets notifications he did not get before: "The assistant
  has a question" and "The assistant asks for your approval", at most
  five questions a day (decision 23).
- An approved request downloads and runs programs and switches Local
  detection on, with what that costs the processor (decision 14). It
  is the first change to the recorder's setup that starts with the
  assistant; it happens only after an administrator's press
  (decision 23).
- A chat follows the assistant's settings. Changing the model in the
  middle of a long chat sends what was said so far to the new model
  with the next message (decision 23).
- A person whose role changes no longer sees the chats they held
  under the old role, and nobody can delete those until the role
  comes back (decision 23).
- Each new chat costs one more small model call, for its title
  (decision 23).
