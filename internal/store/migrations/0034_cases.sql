-- +goose Up

-- An investigation: evidence about one incident, gathered across
-- cameras. Written by the Investigations screen and by the assistant.
CREATE TABLE cases (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    state TEXT NOT NULL, -- open|closed
    summary TEXT NOT NULL DEFAULT '',
    summary_by_json TEXT NOT NULL DEFAULT '', -- defs.CaseActor, empty when no summary
    window_start TEXT,
    window_end TEXT,
    opened_by_json TEXT NOT NULL, -- defs.CaseActor
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    closed_at TEXT
) STRICT;
CREATE INDEX idx_cases_state_created ON cases(state, created_at);

-- One item in a case folder. camera_id and event_id are not foreign
-- keys: an item must outlive the camera or event it came from.
-- A clip, snapshot or frame_sequence item of an open case holds the
-- recording segments of camera_id between from_time and to_time.
CREATE TABLE case_items (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    kind TEXT NOT NULL, -- clip|snapshot|frame_sequence|event|audit_excerpt|note
    position INTEGER NOT NULL,
    caption TEXT NOT NULL DEFAULT '',
    camera_id TEXT NOT NULL DEFAULT '',
    from_time TEXT,
    to_time TEXT,
    every_seconds REAL NOT NULL DEFAULT 0,
    crop_json TEXT NOT NULL DEFAULT '', -- defs.CaseCrop
    body_json TEXT NOT NULL DEFAULT '', -- event copy, audit query and entries, or note text
    added_by_json TEXT NOT NULL, -- defs.CaseActor
    created_at TEXT NOT NULL
) STRICT;
CREATE INDEX idx_case_items_case_position ON case_items(case_id, position);
CREATE INDEX idx_case_items_camera_time ON case_items(camera_id, from_time);

-- The assistant conversation kept with a case, as the client shows it.
CREATE TABLE case_messages (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    role TEXT NOT NULL, -- user|assistant
    author TEXT NOT NULL DEFAULT '',
    parts_json TEXT NOT NULL, -- []defs.CaseMessagePart
    ended TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX idx_case_messages_case_seq ON case_messages(case_id, seq);

-- Builds of a case's ZIP. file_path is on the recordings volume.
CREATE TABLE case_exports (
    id TEXT PRIMARY KEY,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    state TEXT NOT NULL, -- building|ready|failed
    progress REAL NOT NULL DEFAULT 0,
    stage TEXT NOT NULL DEFAULT '',
    file_path TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    sha256 TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    skipped_json TEXT NOT NULL DEFAULT '', -- []string
    requested_by TEXT NOT NULL,
    created_at TEXT NOT NULL,
    ready_at TEXT
) STRICT;
CREATE INDEX idx_case_exports_case_created ON case_exports(case_id, created_at);

-- +goose Down
DROP INDEX IF EXISTS idx_case_exports_case_created;
DROP TABLE IF EXISTS case_exports;
DROP INDEX IF EXISTS idx_case_messages_case_seq;
DROP TABLE IF EXISTS case_messages;
DROP INDEX IF EXISTS idx_case_items_camera_time;
DROP INDEX IF EXISTS idx_case_items_case_position;
DROP TABLE IF EXISTS case_items;
DROP INDEX IF EXISTS idx_cases_state_created;
DROP TABLE IF EXISTS cases;
