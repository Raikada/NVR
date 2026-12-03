-- +goose Up
-- A profile's picture can be a frame the assistant chose from recorded
-- footage (source 'footage'), not only an upload or an event's picture.
-- SQLite cannot change a CHECK, so the table is rebuilt. Nothing
-- references it.
-- +goose StatementBegin
CREATE TABLE ai_profile_pictures_new (
    id         TEXT PRIMARY KEY,
    profile_id TEXT NOT NULL REFERENCES ai_profiles(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,
    width      INTEGER NOT NULL,
    height     INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL,
    source     TEXT NOT NULL CHECK (source IN ('upload', 'event', 'footage')),
    event_id   TEXT NOT NULL DEFAULT '',
    face_state TEXT NOT NULL DEFAULT '' CHECK (face_state IN ('', 'pending', 'ok', 'no_face')),
    face_model TEXT NOT NULL DEFAULT '',
    embedding  BLOB,
    created_at TEXT NOT NULL
) STRICT;
-- +goose StatementEnd
INSERT INTO ai_profile_pictures_new
    (id, profile_id, path, width, height, size_bytes, source, event_id, face_state, face_model, embedding, created_at)
SELECT id, profile_id, path, width, height, size_bytes, source, event_id, face_state, face_model, embedding, created_at
FROM ai_profile_pictures;
DROP TABLE ai_profile_pictures;
ALTER TABLE ai_profile_pictures_new RENAME TO ai_profile_pictures;
CREATE INDEX ai_profile_pictures_profile ON ai_profile_pictures (profile_id, created_at);

-- +goose Down
DELETE FROM ai_profile_pictures WHERE source = 'footage';
-- +goose StatementBegin
CREATE TABLE ai_profile_pictures_old (
    id         TEXT PRIMARY KEY,
    profile_id TEXT NOT NULL REFERENCES ai_profiles(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,
    width      INTEGER NOT NULL,
    height     INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL,
    source     TEXT NOT NULL CHECK (source IN ('upload', 'event')),
    event_id   TEXT NOT NULL DEFAULT '',
    face_state TEXT NOT NULL DEFAULT '' CHECK (face_state IN ('', 'pending', 'ok', 'no_face')),
    face_model TEXT NOT NULL DEFAULT '',
    embedding  BLOB,
    created_at TEXT NOT NULL
) STRICT;
-- +goose StatementEnd
INSERT INTO ai_profile_pictures_old
    (id, profile_id, path, width, height, size_bytes, source, event_id, face_state, face_model, embedding, created_at)
SELECT id, profile_id, path, width, height, size_bytes, source, event_id, face_state, face_model, embedding, created_at
FROM ai_profile_pictures;
DROP TABLE ai_profile_pictures;
ALTER TABLE ai_profile_pictures_old RENAME TO ai_profile_pictures;
CREATE INDEX ai_profile_pictures_profile ON ai_profile_pictures (profile_id, created_at);
