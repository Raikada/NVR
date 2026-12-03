-- +goose Up

-- Disk-full cleanup: when a recording volume has less free space than
-- `storage_pressure_min_free_gb` (or than two hours of writing, if that
-- is more), the recorder removes the oldest footage on it until there
-- is room again, so recording does not stop. Footage newer than
-- `storage_pressure_min_keep_hours`, footage being written and footage
-- a clip or case holds are never removed this way.
INSERT INTO system_settings (key, value, updated_at) VALUES
    ('storage_pressure_enabled',        'true', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('storage_pressure_min_free_gb',    '10',   strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('storage_pressure_min_keep_hours', '1',    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- +goose Down
DELETE FROM system_settings WHERE key IN (
    'storage_pressure_enabled', 'storage_pressure_min_free_gb', 'storage_pressure_min_keep_hours',
    'storage_pressure_last_run_at', 'storage_pressure_last_freed_bytes',
    'storage_pressure_last_removed_segments', 'storage_pressure_last_volume',
    'storage_pressure_last_still_low');
