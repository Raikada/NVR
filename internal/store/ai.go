package store

import (
	"context"
	"database/sql"
	"errors"
)

// AIConnection is one stored connection to an AI provider.
type AIConnection struct {
	ID   string
	Name string
	// Provider is the id of the provider choice the connection was
	// added with ("anthropic", "openai", "ollama", ...).
	Provider      string
	BaseURL       string
	KeyCiphertext []byte
	KeyNonce      []byte
	// KeyLast4 is empty for a connection with no key, or a very short one.
	KeyLast4 string
	// DefaultModel is the model the assistant uses on this connection
	// until one is chosen. It is picked when the connection is added;
	// empty when the provider did not say what it has.
	DefaultModel string
	CreatedAt    string
	UpdatedAt    string
}

// ErrAIConnectionNotFound is returned when no connection has the id.
var ErrAIConnectionNotFound = errors.New("AI connection not found")

// AIConnectionsRepo stores provider connections.
type AIConnectionsRepo struct {
	db *sql.DB
}

// The table has one more column, left over from a release that could
// score incidents with a second model. Nothing reads or writes it now
// (the recorder uses one model for everything); it keeps its default.
const aiConnectionCols = `id, name, provider, base_url, key_ciphertext, key_nonce, key_last4, default_model, created_at, updated_at`

func scanAIConnection(row rowScanner) (*AIConnection, error) {
	var c AIConnection
	if err := row.Scan(&c.ID, &c.Name, &c.Provider, &c.BaseURL, &c.KeyCiphertext, &c.KeyNonce,
		&c.KeyLast4, &c.DefaultModel, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// List returns every connection, oldest first.
func (r *AIConnectionsRepo) List(ctx context.Context) ([]*AIConnection, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiConnectionCols+` FROM ai_connections ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AIConnection
	for rows.Next() {
		c, err := scanAIConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Get returns one connection.
func (r *AIConnectionsRepo) Get(ctx context.Context, id string) (*AIConnection, error) {
	c, err := scanAIConnection(r.db.QueryRowContext(ctx,
		`SELECT `+aiConnectionCols+` FROM ai_connections WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIConnectionNotFound
	}
	return c, err
}

// Insert adds a connection.
func (r *AIConnectionsRepo) Insert(ctx context.Context, c *AIConnection) error {
	now := Now()
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_connections (`+aiConnectionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.Provider, c.BaseURL, c.KeyCiphertext, c.KeyNonce, c.KeyLast4,
		c.DefaultModel, now, now)
	return err
}

// Rename changes a connection's name.
func (r *AIConnectionsRepo) Rename(ctx context.Context, id, name string) error {
	return r.mustAffect(r.db.ExecContext(ctx,
		`UPDATE ai_connections SET name = ?, updated_at = ? WHERE id = ?`, name, Now(), id))
}

// ReplaceKey stores a new key for a connection.
func (r *AIConnectionsRepo) ReplaceKey(ctx context.Context, id string, ciphertext, nonce []byte, last4 string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `
		UPDATE ai_connections SET key_ciphertext = ?, key_nonce = ?, key_last4 = ?, updated_at = ? WHERE id = ?`,
		ciphertext, nonce, last4, Now(), id))
}

// Delete removes a connection.
func (r *AIConnectionsRepo) Delete(ctx context.Context, id string) error {
	return r.mustAffect(r.db.ExecContext(ctx, `DELETE FROM ai_connections WHERE id = ?`, id))
}

func (r *AIConnectionsRepo) mustAffect(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAIConnectionNotFound
	}
	return nil
}
