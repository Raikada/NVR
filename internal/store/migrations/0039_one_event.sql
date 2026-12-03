-- +goose Up
-- One event per occurrence: later reports of the same thing join the
-- event instead of becoming new ones (ADR 0001 decision 19).
ALTER TABLE events ADD COLUMN label TEXT;                      -- the specific thing: 'dog', 'backpack'; NULL when the type says it all
ALTER TABLE events ADD COLUMN last_at TEXT;                    -- recorder's clock of the latest report that joined; NULL: one report
ALTER TABLE events ADD COLUMN first_at TEXT;                   -- recorder's clock of the earliest picture a joined report is about, when before received_at; NULL otherwise
ALTER TABLE events ADD COLUMN reports INTEGER NOT NULL DEFAULT 1; -- how many reports it stands for
ALTER TABLE events ADD COLUMN steps_json TEXT;                 -- []defs.EventStep, oldest first; NULL on rows from before
ALTER TABLE events ADD COLUMN assistant_json TEXT;             -- defs.EventAssistant; NULL: the assistant has not judged it
ALTER TABLE events ADD COLUMN updated_at TEXT;                 -- NULL: never changed after it was stored
CREATE INDEX idx_events_label ON events(label, occurred_at) WHERE label IS NOT NULL;
-- A thing local detection follows that is not a person, a vehicle or an
-- animal. DO NOTHING: an operator may have made a custom type with this id.
INSERT INTO event_types (id, display_name, vendor, description, capture_snapshot) VALUES
    ('object', 'Object', 'internal', 'A thing local detection found: a bag, a knife, a bat', 1)
    ON CONFLICT(id) DO NOTHING;

-- +goose Down
DELETE FROM notification_subscriptions WHERE event_type_id = 'object'
    AND EXISTS (SELECT 1 FROM event_types WHERE id = 'object' AND vendor = 'internal');
DELETE FROM events WHERE type_id = 'object'
    AND EXISTS (SELECT 1 FROM event_types WHERE id = 'object' AND vendor = 'internal');
DELETE FROM event_types WHERE id = 'object' AND vendor = 'internal';
DROP INDEX IF EXISTS idx_events_label;
ALTER TABLE events DROP COLUMN updated_at;
ALTER TABLE events DROP COLUMN assistant_json;
ALTER TABLE events DROP COLUMN steps_json;
ALTER TABLE events DROP COLUMN reports;
ALTER TABLE events DROP COLUMN first_at;
ALTER TABLE events DROP COLUMN last_at;
ALTER TABLE events DROP COLUMN label;
