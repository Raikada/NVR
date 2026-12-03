-- +goose Up

-- What a connection uses until the owner chooses otherwise. Both are
-- picked when the connection is added, from the models the provider
-- then lists. default_model: the assistant's model. triage_model: a
-- small, fast model for scoring incidents; empty means the assistant's.
ALTER TABLE ai_connections ADD COLUMN default_model TEXT NOT NULL DEFAULT '';
ALTER TABLE ai_connections ADD COLUMN triage_model TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE ai_connections DROP COLUMN triage_model;
ALTER TABLE ai_connections DROP COLUMN default_model;
