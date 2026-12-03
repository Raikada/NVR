-- +goose Up

-- Auto investigations. A case the recorder opened on its own carries
-- where it came from and where its review stands.
ALTER TABLE cases ADD COLUMN origin TEXT NOT NULL DEFAULT 'user'; -- user|auto
ALTER TABLE cases ADD COLUMN review TEXT NOT NULL DEFAULT ''; -- ''|needs_review|confirmed|dismissed|expired
ALTER TABLE cases ADD COLUMN reviewed_by_json TEXT NOT NULL DEFAULT ''; -- defs.CaseActor
ALTER TABLE cases ADD COLUMN reviewed_at TEXT;
ALTER TABLE cases ADD COLUMN score INTEGER NOT NULL DEFAULT 0; -- highest triage score, 0-100
ALTER TABLE cases ADD COLUMN category TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_cases_review ON cases(review, created_at);

-- One incident: camera events close together in time, or one audit
-- anomaly. Every triage result is kept here, whether or not a case
-- followed. dedupe_key stops the same anomaly entering twice.
CREATE TABLE ai_incidents (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL, -- events|audit
    state TEXT NOT NULL, -- pending|triaged|investigating|case_opened|failed
    started_at TEXT NOT NULL,
    ended_at TEXT NOT NULL,
    camera_ids_json TEXT NOT NULL DEFAULT '[]',
    event_ids_json TEXT NOT NULL DEFAULT '[]',
    event_kinds_json TEXT NOT NULL DEFAULT '[]',
    anomaly_json TEXT NOT NULL DEFAULT '', -- defs.AuditAnomaly for kind=audit
    dedupe_key TEXT NOT NULL DEFAULT '',
    score INTEGER, -- NULL until triaged
    category TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    triage_model TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT '', -- one plain sentence: what happened after triage and why
    case_id TEXT NOT NULL DEFAULT '', -- not a foreign key: the log outlives the case
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;
CREATE INDEX idx_ai_incidents_created ON ai_incidents(created_at);
CREATE INDEX idx_ai_incidents_case ON ai_incidents(case_id);
CREATE UNIQUE INDEX idx_ai_incidents_dedupe ON ai_incidents(dedupe_key) WHERE dedupe_key <> '';

-- A notification can now be about a case, not only an event: event_id
-- becomes optional and kind says which. SQLite cannot drop NOT NULL,
-- so the table is rebuilt.
CREATE TABLE notification_outbox_new (
    id TEXT PRIMARY KEY,
    target_id TEXT NOT NULL REFERENCES notification_targets(id) ON DELETE CASCADE,
    kind TEXT NOT NULL DEFAULT 'event', -- event|case
    event_id TEXT REFERENCES events(id) ON DELETE CASCADE,
    case_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    state TEXT NOT NULL,                      -- pending|in_flight|delivered|failed|dead
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT NOT NULL,
    last_error TEXT,
    created_at TEXT NOT NULL,
    delivered_at TEXT
) STRICT;
INSERT INTO notification_outbox_new (id, target_id, kind, event_id, case_id, payload_json, state, attempts, next_attempt_at, last_error, created_at, delivered_at)
    SELECT id, target_id, 'event', event_id, '', payload_json, state, attempts, next_attempt_at, last_error, created_at, delivered_at FROM notification_outbox;
DROP INDEX IF EXISTS idx_outbox_state_next;
DROP TABLE notification_outbox;
ALTER TABLE notification_outbox_new RENAME TO notification_outbox;
CREATE INDEX idx_outbox_state_next ON notification_outbox(state, next_attempt_at);

-- +goose Down
-- Case notifications have no event to point at, so they cannot go back.
DELETE FROM notification_outbox WHERE event_id IS NULL;
CREATE TABLE notification_outbox_old (
    id TEXT PRIMARY KEY,
    target_id TEXT NOT NULL REFERENCES notification_targets(id) ON DELETE CASCADE,
    event_id TEXT NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    payload_json TEXT NOT NULL,
    state TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT NOT NULL,
    last_error TEXT,
    created_at TEXT NOT NULL,
    delivered_at TEXT
) STRICT;
INSERT INTO notification_outbox_old SELECT id, target_id, event_id, payload_json, state, attempts, next_attempt_at, last_error, created_at, delivered_at FROM notification_outbox;
DROP INDEX IF EXISTS idx_outbox_state_next;
DROP TABLE notification_outbox;
ALTER TABLE notification_outbox_old RENAME TO notification_outbox;
CREATE INDEX idx_outbox_state_next ON notification_outbox(state, next_attempt_at);
DROP INDEX IF EXISTS idx_ai_incidents_dedupe;
DROP INDEX IF EXISTS idx_ai_incidents_case;
DROP INDEX IF EXISTS idx_ai_incidents_created;
DROP TABLE IF EXISTS ai_incidents;
DROP INDEX IF EXISTS idx_cases_review;
ALTER TABLE cases DROP COLUMN category;
ALTER TABLE cases DROP COLUMN score;
ALTER TABLE cases DROP COLUMN reviewed_at;
ALTER TABLE cases DROP COLUMN reviewed_by_json;
ALTER TABLE cases DROP COLUMN review;
ALTER TABLE cases DROP COLUMN origin;
