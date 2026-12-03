-- +goose Up

-- One row per built-in extension that has ever been switched on or
-- configured. An extension with no row is off with default settings.
-- Written by the Extensions page (PATCH /v1/extensions/{id}).
CREATE TABLE extensions (
    id TEXT PRIMARY KEY,
    enabled INTEGER NOT NULL DEFAULT 0,
    settings_json TEXT NOT NULL DEFAULT '{}',
    updated_at TEXT NOT NULL
) STRICT;

-- +goose Down
DROP TABLE IF EXISTS extensions;
