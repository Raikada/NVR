-- +goose Up
-- A spoken conversation held at a camera (the conversational doorbell):
-- what was said is kept as text on the event it belongs to. No sound is
-- stored. conversation_active marks the conversations still going on, so
-- that the recorder can close them when it starts again.
ALTER TABLE events ADD COLUMN conversation_json TEXT;                          -- defs.EventConversation; NULL: nobody was spoken with
ALTER TABLE events ADD COLUMN conversation_active INTEGER NOT NULL DEFAULT 0;  -- 1 while the conversation is going on
CREATE INDEX events_conversation_active ON events (id) WHERE conversation_active = 1;

-- +goose Down
DROP INDEX IF EXISTS events_conversation_active;
ALTER TABLE events DROP COLUMN conversation_active;
ALTER TABLE events DROP COLUMN conversation_json;
