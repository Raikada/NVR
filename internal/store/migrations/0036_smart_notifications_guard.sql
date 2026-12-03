-- +goose Up

-- Smart notifications. With the switch on, the assistant looks at each
-- event that would send a notification and decides: send now, hold it
-- briefly so related events go out as one message, or do not send.
-- A row here is one message to people; it may cover several events.
CREATE TABLE smart_notifications (
    id TEXT PRIMARY KEY,
    state TEXT NOT NULL,                  -- pending|sent
    urgency TEXT NOT NULL,                -- low|normal|high
    title TEXT NOT NULL,
    summary TEXT NOT NULL DEFAULT '',
    follows TEXT NOT NULL DEFAULT '',     -- id of the sent notification this one adds to
    model TEXT NOT NULL DEFAULT '',
    target_ids_json TEXT NOT NULL DEFAULT '[]',
    send_at TEXT NOT NULL,                -- pending: goes out then unless a decision changes it
    hold_until TEXT NOT NULL,             -- pending: the latest send_at may ever become
    sent_at TEXT,
    sent_by TEXT NOT NULL DEFAULT '',     -- decision|quiet|limit
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;
CREATE INDEX idx_smart_notifications_state ON smart_notifications(state, send_at);

-- One row per event the assistant was asked about: what it decided and
-- why. This is the triage log for notifications.
CREATE TABLE smart_notification_decisions (
    event_id TEXT PRIMARY KEY,            -- not a foreign key: the log outlives the event
    camera_id TEXT NOT NULL,
    event_kind TEXT NOT NULL,
    occurred_at TEXT NOT NULL,
    action TEXT NOT NULL,                 -- send_now|group|suppress|passed
    urgency TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    notification_id TEXT NOT NULL DEFAULT '',
    after_sent INTEGER NOT NULL DEFAULT 0, -- 1: put with a notification that had already gone out, so nothing was sent for it
    actions_json TEXT NOT NULL DEFAULT '[]', -- what the guard turn did, one sentence each
    decided_at TEXT NOT NULL
) STRICT;
CREATE INDEX idx_smart_decisions_decided ON smart_notification_decisions(decided_at);
CREATE INDEX idx_smart_decisions_notification ON smart_notification_decisions(notification_id);

-- Guard tools: what a camera can switch, and what is switched on or
-- moved right now and when it must be put back.
CREATE TABLE camera_guard (
    camera_id TEXT PRIMARY KEY REFERENCES cameras(id) ON DELETE CASCADE,
    outputs_json TEXT NOT NULL DEFAULT '[]', -- []camvendor.Output
    probed_at TEXT NOT NULL
) STRICT;
CREATE TABLE camera_guard_actions (
    camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,                   -- siren|light|ptz_return
    detail_json TEXT NOT NULL DEFAULT '{}',
    undo_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (camera_id, kind)
) STRICT;
CREATE INDEX idx_camera_guard_actions_undo ON camera_guard_actions(undo_at);

-- notification_outbox needs no change to its columns. From here on its
-- kind may also be 'smart' (one combined notification, no event id),
-- and its state may also be 'held' (an event notification waiting for
-- the assistant; it goes out by itself at next_attempt_at), 'merged'
-- (its event went out inside a combined notification) or 'suppressed'
-- (the assistant decided not to send it).

-- +goose Down
-- A combined notification cannot exist without these tables, and a
-- held one must not be left waiting for a decision that cannot come.
DELETE FROM notification_outbox WHERE kind = 'smart';
UPDATE notification_outbox SET state = 'pending' WHERE state = 'held';
DROP INDEX IF EXISTS idx_camera_guard_actions_undo;
DROP TABLE IF EXISTS camera_guard_actions;
DROP TABLE IF EXISTS camera_guard;
DROP INDEX IF EXISTS idx_smart_decisions_notification;
DROP INDEX IF EXISTS idx_smart_decisions_decided;
DROP TABLE IF EXISTS smart_notification_decisions;
DROP INDEX IF EXISTS idx_smart_notifications_state;
DROP TABLE IF EXISTS smart_notifications;
