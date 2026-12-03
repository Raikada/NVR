-- +goose Up
-- Rules for this and every later migration: no migration up to here
-- has a trigger. One that adds a trigger must wrap each CREATE TRIGGER
-- statement, up to and including its END, in goose's StatementBegin
-- and StatementEnd annotation lines, or goose splits the statement at
-- the semicolon inside it. (The annotations are not spelled out here:
-- goose reads its marker in any comment line as an annotation.)

-- The assistant's conversations with a model, written down step by
-- step so that one survives a restart, a failed turn, and growing too
-- long for the model. id is the session id the audit log carries. A
-- row and its messages are deleted when the conversation ends: this
-- is working state, not a record. Pictures and reasoning are never
-- stored here.
CREATE TABLE ai_conversations (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,                  -- chat|case_chat|investigation|guard|helper|job
    state TEXT NOT NULL,                 -- idle|running|interrupted
    task TEXT NOT NULL,                  -- copilot|investigation|notifications|helper
    user_id TEXT NOT NULL DEFAULT '',    -- the person asking, or 'auto'
    role TEXT NOT NULL DEFAULT '',
    connection_id TEXT NOT NULL,
    model TEXT NOT NULL,
    effort TEXT NOT NULL DEFAULT '',
    case_id TEXT NOT NULL DEFAULT '',    -- not a foreign key: checked when used
    job_key TEXT NOT NULL DEFAULT '',    -- investigation: the case id; guard: the event id
    parent_id TEXT NOT NULL DEFAULT '',  -- helper: the conversation that started it
    correlation_id TEXT NOT NULL DEFAULT '',
    subjects TEXT NOT NULL DEFAULT '',   -- investigation: the ids of the incidents it was briefed with, comma-separated
    actor_name TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0,     -- user messages so far
    next_seq INTEGER NOT NULL DEFAULT 1,
    turn_ended TEXT NOT NULL DEFAULT '', -- '' while the newest turn is unfinished; else answered|truncated|refused|steps
    compacted TEXT NOT NULL DEFAULT '',  -- the block that stands for every message up to compacted_seq
    compacted_seq INTEGER NOT NULL DEFAULT 0,
    kept_json TEXT NOT NULL DEFAULT '',  -- ai.Kept: what compaction carries forward by code
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;
CREATE INDEX idx_ai_conversations_case ON ai_conversations(kind, case_id, user_id);
CREATE INDEX idx_ai_conversations_job ON ai_conversations(kind, job_key);

-- What was said. A user message is lead + text: lead is what the
-- recorder put in front (the time, a note that the last answer was
-- cut off, the description of a case), text is the person's own words
-- or a job's brief. An assistant message is its complete reply.
-- Tool results are in ai_tool_calls.
CREATE TABLE ai_messages (
    conversation_id TEXT NOT NULL REFERENCES ai_conversations(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    turn INTEGER NOT NULL,               -- the turn it belongs to
    role TEXT NOT NULL,                  -- user|assistant
    lead TEXT NOT NULL DEFAULT '',       -- user only
    text TEXT NOT NULL DEFAULT '',
    pictures INTEGER NOT NULL DEFAULT 0, -- user: pictures sent with it (not kept)
    replay TEXT NOT NULL DEFAULT '',     -- assistant: ai.Turn.Replay, sent back unchanged
    created_at TEXT NOT NULL,
    PRIMARY KEY (conversation_id, seq)
) STRICT;

-- One row per tool call the model asked for. state says how far it
-- got; a call is 'started' on disk before the tool touches anything.
CREATE TABLE ai_tool_calls (
    conversation_id TEXT NOT NULL REFERENCES ai_conversations(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,                -- the assistant message that asked
    position INTEGER NOT NULL,           -- order within that message, from 0
    call_id TEXT NOT NULL,               -- the provider's id; unique within one message only
    name TEXT NOT NULL,
    input_json TEXT NOT NULL,
    state TEXT NOT NULL,                 -- asked|started|finished
    outcome TEXT NOT NULL DEFAULT '',    -- once finished: ok|failed|not_run|unknown
    result_text TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    pictures INTEGER NOT NULL DEFAULT 0, -- pictures the result had (not kept)
    acts INTEGER NOT NULL DEFAULT 0,     -- 1: the tool changes something (a camera, an investigation)
    started_at TEXT,
    finished_at TEXT,
    PRIMARY KEY (conversation_id, seq, position)
) STRICT;

-- +goose Down
DROP TABLE IF EXISTS ai_tool_calls;
DROP TABLE IF EXISTS ai_messages;
DROP INDEX IF EXISTS idx_ai_conversations_job;
DROP INDEX IF EXISTS idx_ai_conversations_case;
DROP TABLE IF EXISTS ai_conversations;
