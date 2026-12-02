-- +goose Up
-- Event lists are newest-first across cameras; without this the
-- recorder sorts every event to return a page.
CREATE INDEX idx_events_time ON events(occurred_at);

-- +goose Down
DROP INDEX idx_events_time;
