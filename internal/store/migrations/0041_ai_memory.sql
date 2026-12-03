-- +goose Up
-- What the assistant remembers (ADR 0001 decision 21): notes about the
-- site and its cameras, the people and vehicles the owner wants it to
-- know, their pictures, and standing instructions. No triggers and no
-- full-text table: the tables are small and are searched in Go.
CREATE TABLE ai_notes (
    id              TEXT PRIMARY KEY,
    camera_id       TEXT REFERENCES cameras(id) ON DELETE CASCADE, -- NULL: about the whole site
    text            TEXT NOT NULL,
    source          TEXT NOT NULL CHECK (source IN ('person', 'assistant')),
    written_by_json TEXT NOT NULL DEFAULT '{}',
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL
) STRICT;
CREATE INDEX ai_notes_scope ON ai_notes (camera_id, source, updated_at);

CREATE TABLE ai_profiles (
    id              TEXT PRIMARY KEY,
    kind            TEXT NOT NULL CHECK (kind IN ('person', 'vehicle')),
    name            TEXT NOT NULL COLLATE NOCASE,
    description     TEXT NOT NULL DEFAULT '',
    notes           TEXT NOT NULL DEFAULT '',
    owner_id        TEXT REFERENCES ai_profiles(id) ON DELETE SET NULL, -- a vehicle's person
    plate           TEXT NOT NULL DEFAULT '',  -- as the owner wrote it
    plate_key       TEXT NOT NULL DEFAULT '',  -- A-Z and 0-9 only, upper case
    written_by_json TEXT NOT NULL DEFAULT '{}',
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    UNIQUE (kind, name)
) STRICT;

CREATE TABLE ai_profile_pictures (
    id         TEXT PRIMARY KEY,
    profile_id TEXT NOT NULL REFERENCES ai_profiles(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,                 -- relative to the memory folder
    width      INTEGER NOT NULL,
    height     INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL,
    source     TEXT NOT NULL CHECK (source IN ('upload', 'event')),
    event_id   TEXT NOT NULL DEFAULT '',
    face_state TEXT NOT NULL DEFAULT '' CHECK (face_state IN ('', 'pending', 'ok', 'no_face')),
    face_model TEXT NOT NULL DEFAULT '',
    embedding  BLOB,                          -- 128 float32, little endian, unit length
    created_at TEXT NOT NULL
) STRICT;
CREATE INDEX ai_profile_pictures_profile ON ai_profile_pictures (profile_id, created_at);

-- The id lists are JSON text and not link tables: an id that no longer
-- exists (a removed camera) then never matches, which is the safe
-- direction. A link row that cascaded away would widen "greet Makayla at
-- the doorbell" into "greet everyone everywhere".
CREATE TABLE ai_instructions (
    id               TEXT PRIMARY KEY,
    text             TEXT NOT NULL,
    repeat           TEXT NOT NULL CHECK (repeat IN ('each_time', 'hourly', 'daily', 'once')),
    profile_ids_json TEXT NOT NULL DEFAULT '[]',
    camera_ids_json  TEXT NOT NULL DEFAULT '[]',
    last_done_at     TEXT,
    last_event_id    TEXT NOT NULL DEFAULT '',
    last_note        TEXT NOT NULL DEFAULT '',
    written_by_json  TEXT NOT NULL DEFAULT '{}',
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
) STRICT;

ALTER TABLE events ADD COLUMN recognised_json TEXT;            -- defs.EventRecognition; NULL: nothing was recognised
ALTER TABLE events ADD COLUMN known TEXT NOT NULL DEFAULT '';  -- ' <profile id> <profile id> '
ALTER TABLE events ADD COLUMN plate TEXT NOT NULL DEFAULT '';  -- plate key read on this event
CREATE INDEX events_plate ON events (plate) WHERE plate <> '';

-- +goose Down
DROP INDEX IF EXISTS events_plate;
ALTER TABLE events DROP COLUMN plate;
ALTER TABLE events DROP COLUMN known;
ALTER TABLE events DROP COLUMN recognised_json;
DROP TABLE IF EXISTS ai_instructions;
DROP INDEX IF EXISTS ai_profile_pictures_profile;
DROP TABLE IF EXISTS ai_profile_pictures;
DROP TABLE IF EXISTS ai_profiles;
DROP INDEX IF EXISTS ai_notes_scope;
DROP TABLE IF EXISTS ai_notes;
