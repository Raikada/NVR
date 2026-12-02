-- +goose Up

-- Two-way audio: each time an operator speaks through a camera, a
-- `talk` event records who did and for how long. When the
-- `talk_record_audio` setting is on, what was said is kept with the
-- event as an event_snapshots row of kind 'audio', so it expires with
-- the event. A snapshot is captured so the event shows who was there.
INSERT INTO event_types (id, display_name, vendor, description, capture_snapshot) VALUES
    ('talk', 'Talk', 'internal', 'An operator spoke through the camera', 1);
INSERT INTO event_retention (type_id, keep_duration_seconds, updated_at) VALUES
    ('talk', 7776000, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));  -- 90d
-- Off until the owner turns it on: recording a conversation can need
-- the consent of the people in it.
INSERT INTO system_settings (key, value, updated_at) VALUES
    ('talk_record_audio', 'false', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- +goose Down
DELETE FROM system_settings WHERE key = 'talk_record_audio';
DELETE FROM event_retention WHERE type_id = 'talk';
DELETE FROM event_types WHERE id = 'talk';
