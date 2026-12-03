-- +goose Up
-- The Assistant page as the assistant's home (ADR 0001 decision 23).
--
-- From here on a plain chat (kind 'chat') and the inbox (kind 'inbox')
-- are a record: their rows in ai_conversations, ai_messages and
-- ai_tool_calls are kept until the owner deletes the conversation.
-- Everything else in ai_conversations (case chats, investigations,
-- guard turns, helpers, jobs, spoken conversations) is still working
-- state and is deleted when it ends, as 0040 says. No trigger.
ALTER TABLE ai_conversations ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE ai_conversations ADD COLUMN title_by TEXT NOT NULL DEFAULT '';   -- '' | auto | model | person
-- 1: the audit log has an ai.session.started for it with no ai.session.ended after it.
ALTER TABLE ai_conversations ADD COLUMN live INTEGER NOT NULL DEFAULT 1;
ALTER TABLE ai_conversations ADD COLUMN last_message_at TEXT;                -- newest message; NULL before the first
CREATE INDEX idx_ai_conversations_kept ON ai_conversations(kind, user_id, last_message_at);

-- Small copies of the pictures of a kept conversation: the ones a person sent, and the first few
-- a tool call looked at. Never the full frames. They go with the conversation.
CREATE TABLE ai_chat_pictures (
    id              TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES ai_conversations(id) ON DELETE CASCADE,
    seq             INTEGER NOT NULL,   -- the user message, or the assistant message whose call saw it
    position        INTEGER NOT NULL,   -- -1: sent with the user message; else the tool call's position
    idx             INTEGER NOT NULL,   -- order within that message or call, from 0
    jpeg            BLOB NOT NULL,
    created_at      TEXT NOT NULL
) STRICT;
CREATE INDEX idx_ai_chat_pictures_conv ON ai_chat_pictures(conversation_id, seq, position, idx);

-- Questions the assistant put to the owner while working on its own.
CREATE TABLE ai_questions (
    id             TEXT PRIMARY KEY,
    state          TEXT NOT NULL CHECK (state IN ('open','answered','dismissed','withdrawn','expired')),
    text           TEXT NOT NULL,
    choices_json   TEXT NOT NULL DEFAULT '[]',
    about_kind     TEXT NOT NULL DEFAULT '' CHECK (about_kind IN ('','event','camera','profile')),
    about_id       TEXT NOT NULL DEFAULT '',
    topic          TEXT NOT NULL,                 -- what is asked, for "never the same thing twice"
    asked_by       TEXT NOT NULL,                 -- the AI actor, "<task>:<model>"
    correlation_id TEXT NOT NULL DEFAULT '',
    answer         TEXT NOT NULL DEFAULT '',
    answered_by    TEXT NOT NULL DEFAULT '',      -- user id
    answer_seq     INTEGER NOT NULL DEFAULT 0,    -- the inbox message that gave the assistant the answer; 0: not given yet
    closed_why     TEXT NOT NULL DEFAULT '',
    asked_at       TEXT NOT NULL,
    closed_at      TEXT
) STRICT;
CREATE INDEX idx_ai_questions_state ON ai_questions(state, asked_at);
CREATE INDEX idx_ai_questions_topic ON ai_questions(topic, asked_at);

-- Requests to install or remove a model. Nothing happens until a person approves one.
CREATE TABLE ai_approvals (
    id              TEXT PRIMARY KEY,
    action          TEXT NOT NULL CHECK (action IN ('install_model','remove_model')),
    model_id        TEXT NOT NULL,
    reason          TEXT NOT NULL,
    state           TEXT NOT NULL CHECK (state IN ('pending','declined','expired','working','done','failed')),
    conversation_id TEXT NOT NULL,                -- the chat it was asked in, or the inbox
    asked_by        TEXT NOT NULL,                -- the AI actor
    correlation_id  TEXT NOT NULL DEFAULT '',
    decided_by      TEXT NOT NULL DEFAULT '',     -- user id
    detail          TEXT NOT NULL DEFAULT '',     -- done / failed: one plain sentence
    told            INTEGER NOT NULL DEFAULT 0,   -- 1: the assistant has been told how it ended
    asked_at        TEXT NOT NULL,
    expires_at      TEXT NOT NULL,
    decided_at      TEXT,
    finished_at     TEXT
) STRICT;
CREATE INDEX idx_ai_approvals_state ON ai_approvals(state, asked_at);
CREATE INDEX idx_ai_approvals_conv ON ai_approvals(conversation_id, asked_at);

-- Who made a profile trustworthy, and how often the assistant has seen it.
-- Every profile from before this migration is 'confirmed': a person put it there.
ALTER TABLE ai_profiles ADD COLUMN trust TEXT NOT NULL DEFAULT 'confirmed' CHECK (trust IN ('suggested','confirmed'));
ALTER TABLE ai_profiles ADD COLUMN seen_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ai_profiles ADD COLUMN seen_days INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ai_profiles ADD COLUMN first_seen_at TEXT;
ALTER TABLE ai_profiles ADD COLUMN last_seen_at TEXT;
ALTER TABLE ai_profiles ADD COLUMN last_seen_day TEXT NOT NULL DEFAULT '';     -- YYYY-MM-DD, the recorder's zone
ALTER TABLE ai_profiles ADD COLUMN last_seen_camera TEXT NOT NULL DEFAULT '';
ALTER TABLE ai_profiles ADD COLUMN confirmed_at TEXT;
ALTER TABLE ai_profiles ADD COLUMN confirmed_by TEXT NOT NULL DEFAULT '';
CREATE INDEX ai_profiles_trust ON ai_profiles(kind, trust, last_seen_at);

-- +goose Down
-- In reverse: the indexes, the tables, then the columns.
DROP INDEX IF EXISTS ai_profiles_trust;
DROP INDEX IF EXISTS idx_ai_approvals_conv;
DROP INDEX IF EXISTS idx_ai_approvals_state;
DROP INDEX IF EXISTS idx_ai_questions_topic;
DROP INDEX IF EXISTS idx_ai_questions_state;
DROP INDEX IF EXISTS idx_ai_chat_pictures_conv;
DROP INDEX IF EXISTS idx_ai_conversations_kept;
DROP TABLE IF EXISTS ai_approvals;
DROP TABLE IF EXISTS ai_questions;
DROP TABLE IF EXISTS ai_chat_pictures;
ALTER TABLE ai_profiles DROP COLUMN confirmed_by;
ALTER TABLE ai_profiles DROP COLUMN confirmed_at;
ALTER TABLE ai_profiles DROP COLUMN last_seen_camera;
ALTER TABLE ai_profiles DROP COLUMN last_seen_day;
ALTER TABLE ai_profiles DROP COLUMN last_seen_at;
ALTER TABLE ai_profiles DROP COLUMN first_seen_at;
ALTER TABLE ai_profiles DROP COLUMN seen_days;
ALTER TABLE ai_profiles DROP COLUMN seen_count;
ALTER TABLE ai_profiles DROP COLUMN trust;
ALTER TABLE ai_conversations DROP COLUMN last_message_at;
ALTER TABLE ai_conversations DROP COLUMN live;
ALTER TABLE ai_conversations DROP COLUMN title_by;
ALTER TABLE ai_conversations DROP COLUMN title;
