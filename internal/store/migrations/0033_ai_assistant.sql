-- +goose Up

-- Connections to AI providers. The API key is encrypted with the
-- credential vault; only its last four characters are kept readable.
-- Written by the Extensions page (the AI assistant card).
CREATE TABLE ai_connections (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    provider TEXT NOT NULL, -- anthropic
    base_url TEXT NOT NULL DEFAULT '',
    key_ciphertext BLOB NOT NULL,
    key_nonce BLOB NOT NULL,
    key_last4 TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;

-- +goose Down
DROP TABLE IF EXISTS ai_connections;
