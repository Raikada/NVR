-- +goose Up
-- The assistant may also ask to shorten how long a recording rule
-- keeps footage (action set_retention), because that deletes footage.
-- For such a request model_id holds "<rule id>|<days>". SQLite cannot
-- change a CHECK, so the table is made again with its rows.
CREATE TABLE ai_approvals_new (
    id              TEXT PRIMARY KEY,
    action          TEXT NOT NULL CHECK (action IN ('install_model','remove_model','set_retention')),
    model_id        TEXT NOT NULL,
    reason          TEXT NOT NULL,
    state           TEXT NOT NULL CHECK (state IN ('pending','declined','expired','working','done','failed')),
    conversation_id TEXT NOT NULL,
    asked_by        TEXT NOT NULL,
    correlation_id  TEXT NOT NULL DEFAULT '',
    decided_by      TEXT NOT NULL DEFAULT '',
    detail          TEXT NOT NULL DEFAULT '',
    told            INTEGER NOT NULL DEFAULT 0,
    asked_at        TEXT NOT NULL,
    expires_at      TEXT NOT NULL,
    decided_at      TEXT,
    finished_at     TEXT
) STRICT;
INSERT INTO ai_approvals_new (id, action, model_id, reason, state, conversation_id, asked_by, correlation_id, decided_by, detail, told, asked_at, expires_at, decided_at, finished_at)
    SELECT id, action, model_id, reason, state, conversation_id, asked_by, correlation_id, decided_by, detail, told, asked_at, expires_at, decided_at, finished_at FROM ai_approvals;
DROP TABLE ai_approvals;
ALTER TABLE ai_approvals_new RENAME TO ai_approvals;
CREATE INDEX idx_ai_approvals_state ON ai_approvals(state, asked_at);
CREATE INDEX idx_ai_approvals_conv ON ai_approvals(conversation_id, asked_at);

-- +goose Down
DELETE FROM ai_approvals WHERE action = 'set_retention';
CREATE TABLE ai_approvals_old (
    id              TEXT PRIMARY KEY,
    action          TEXT NOT NULL CHECK (action IN ('install_model','remove_model')),
    model_id        TEXT NOT NULL,
    reason          TEXT NOT NULL,
    state           TEXT NOT NULL CHECK (state IN ('pending','declined','expired','working','done','failed')),
    conversation_id TEXT NOT NULL,
    asked_by        TEXT NOT NULL,
    correlation_id  TEXT NOT NULL DEFAULT '',
    decided_by      TEXT NOT NULL DEFAULT '',
    detail          TEXT NOT NULL DEFAULT '',
    told            INTEGER NOT NULL DEFAULT 0,
    asked_at        TEXT NOT NULL,
    expires_at      TEXT NOT NULL,
    decided_at      TEXT,
    finished_at     TEXT
) STRICT;
INSERT INTO ai_approvals_old SELECT id, action, model_id, reason, state, conversation_id, asked_by, correlation_id, decided_by, detail, told, asked_at, expires_at, decided_at, finished_at FROM ai_approvals;
DROP TABLE ai_approvals;
ALTER TABLE ai_approvals_old RENAME TO ai_approvals;
CREATE INDEX idx_ai_approvals_state ON ai_approvals(state, asked_at);
CREATE INDEX idx_ai_approvals_conv ON ai_approvals(conversation_id, asked_at);
