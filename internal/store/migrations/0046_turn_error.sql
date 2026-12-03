-- +goose Up
-- Why the newest turn of a conversation failed, in a sentence, so that
-- the conversation read back later still says it. '' when it did not
-- fail, and cleared when the next message is sent.
ALTER TABLE ai_conversations ADD COLUMN turn_error TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE ai_conversations DROP COLUMN turn_error;
