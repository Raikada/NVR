-- +goose Up

-- What local detection saw at a camera in one minute. Kept for two
-- days: long enough to sum up the segment the minute falls in.
CREATE TABLE footage_minutes (
    camera_id      TEXT    NOT NULL,
    minute         INTEGER NOT NULL,            -- unix seconds / 60
    samples        INTEGER NOT NULL,            -- pictures examined
    motion_samples INTEGER NOT NULL,            -- of those, pictures with motion
    objects_json   TEXT    NOT NULL DEFAULT '{}', -- label -> {"kind":..,"ids":[track ids of the moving ones]}
    peak_at        TEXT,                        -- first picture with a moving object, else the first with motion
    PRIMARY KEY (camera_id, minute)
) STRICT, WITHOUT ROWID;

-- One row for each recorded segment file: what was in it.
CREATE TABLE footage_segments (
    id             INTEGER PRIMARY KEY,
    camera_id      TEXT    NOT NULL,
    path           TEXT    NOT NULL UNIQUE,     -- the segment file, absolute
    started_at     TEXT    NOT NULL,
    ended_at       TEXT    NOT NULL,
    final          INTEGER NOT NULL DEFAULT 0,  -- 1: the file is closed and its numbers are settled
    watched_pct    INTEGER NOT NULL DEFAULT 0,  -- 0..100
    motion_pct     INTEGER NOT NULL DEFAULT 0,  -- 0..100, active minutes of the watched ones
    active_minutes INTEGER NOT NULL DEFAULT 0,
    objects_json   TEXT    NOT NULL DEFAULT '[]',
    events_json    TEXT    NOT NULL DEFAULT '[]',
    kinds          TEXT    NOT NULL DEFAULT ' ', -- ' person vehicle doorbell motion ': space before and after each
    moments_json   TEXT    NOT NULL DEFAULT '[]',
    class          TEXT    NOT NULL DEFAULT 'unknown',
    description    TEXT    NOT NULL DEFAULT '',
    desc_state     TEXT    NOT NULL DEFAULT '', -- '' | wanted | done | failed | skipped
    desc_attempts  INTEGER NOT NULL DEFAULT 0,
    desc_model     TEXT    NOT NULL DEFAULT '',
    described_at   TEXT,
    updated_at     TEXT    NOT NULL
) STRICT;
CREATE INDEX idx_footage_segments_camera_time ON footage_segments(camera_id, started_at);
CREATE INDEX idx_footage_segments_time ON footage_segments(started_at);
CREATE INDEX idx_footage_segments_wanted ON footage_segments(desc_state) WHERE desc_state = 'wanted';

-- Words to search: the description, and what was seen (labels and kinds).
-- rowid is footage_segments.id.
CREATE VIRTUAL TABLE footage_fts USING fts5(description, seen, tokenize = 'porter unicode61 remove_diacritics 2');

INSERT INTO system_settings (key, value, updated_at) VALUES
    ('retention_keep_interesting', 'false', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- +goose Down
DELETE FROM system_settings WHERE key IN (
    'retention_keep_interesting', 'retention_tiers_last_run_at',
    'retention_tiers_last_removed_segments', 'retention_tiers_last_freed_bytes');
DROP TABLE IF EXISTS footage_fts;
DROP INDEX IF EXISTS idx_footage_segments_wanted;
DROP INDEX IF EXISTS idx_footage_segments_time;
DROP INDEX IF EXISTS idx_footage_segments_camera_time;
DROP TABLE IF EXISTS footage_segments;
DROP TABLE IF EXISTS footage_minutes;
