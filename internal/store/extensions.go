package store

import (
	"context"
	"database/sql"
	"errors"
)

// ExtensionState is the stored switch and settings of one extension.
type ExtensionState struct {
	ID           string
	Enabled      bool
	SettingsJSON string
	UpdatedAt    string
}

// ExtensionsRepo stores which built-in extensions are on and how they
// are set up.
type ExtensionsRepo struct {
	db *sql.DB
}

// Get returns the stored state, or nil when the extension has never
// been switched on or configured.
func (r *ExtensionsRepo) Get(ctx context.Context, id string) (*ExtensionState, error) {
	var s ExtensionState
	var enabled int
	err := r.db.QueryRowContext(ctx,
		`SELECT id, enabled, settings_json, updated_at FROM extensions WHERE id = ?`, id,
	).Scan(&s.ID, &enabled, &s.SettingsJSON, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.Enabled = enabled != 0
	return &s, nil
}

// Put stores the state of one extension.
func (r *ExtensionsRepo) Put(ctx context.Context, id string, enabled bool, settingsJSON string) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO extensions (id, enabled, settings_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			enabled = excluded.enabled,
			settings_json = excluded.settings_json,
			updated_at = excluded.updated_at
	`, id, boolToInt(enabled), settingsJSON, Now())
	return err
}
