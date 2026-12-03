package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CameraCapabilities is a row in camera_capabilities. Populated by the
// capability probe background worker.
type CameraCapabilities struct {
	CameraID               string
	ProfilesJSON           string
	SelectedProfileToken   string
	HasAudio               bool
	HasPTZ                 bool
	HasMotion              bool
	HasIO                  bool
	HasImaging             bool
	VendorCapabilitiesJSON string
	ProbedAt               time.Time
}

// CameraCapabilitiesRepo provides upsert/get/delete of capability snapshots.
type CameraCapabilitiesRepo struct {
	db *sql.DB
}

// ErrCameraCapabilitiesNotFound is returned by Get when no row matches.
var ErrCameraCapabilitiesNotFound = errors.New("camera capabilities not found")

// Upsert inserts or replaces the capability row for a camera; sets
// ProbedAt = Now() if zero.
func (r *CameraCapabilitiesRepo) Upsert(ctx context.Context, c *CameraCapabilities) error {
	if c.ProbedAt.IsZero() {
		c.ProbedAt = time.Now().UTC()
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO camera_capabilities
		    (camera_id, profiles_json, selected_profile_token,
		     has_audio, has_ptz, has_motion, has_io, has_imaging,
		     vendor_capabilities_json, probed_at)
		VALUES (?, ?, NULLIF(?, ''),
		        ?, ?, ?, ?, ?,
		        NULLIF(?, ''), ?)
		ON CONFLICT(camera_id) DO UPDATE SET
		    profiles_json = excluded.profiles_json,
		    selected_profile_token = excluded.selected_profile_token,
		    has_audio = excluded.has_audio,
		    has_ptz = excluded.has_ptz,
		    has_motion = excluded.has_motion,
		    has_io = excluded.has_io,
		    has_imaging = excluded.has_imaging,
		    vendor_capabilities_json = excluded.vendor_capabilities_json,
		    probed_at = excluded.probed_at
	`,
		c.CameraID, c.ProfilesJSON, c.SelectedProfileToken,
		boolToInt(c.HasAudio), boolToInt(c.HasPTZ), boolToInt(c.HasMotion),
		boolToInt(c.HasIO), boolToInt(c.HasImaging),
		c.VendorCapabilitiesJSON, FormatTime(c.ProbedAt),
	)
	return err
}

// Get fetches the capability row for a camera.
func (r *CameraCapabilitiesRepo) Get(ctx context.Context, cameraID string) (*CameraCapabilities, error) {
	row := r.db.QueryRowContext(ctx, cameraCapabilitiesSelect+` WHERE camera_id = ?`, cameraID)
	c, err := scanCameraCapabilities(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCameraCapabilitiesNotFound
	}
	return c, err
}

// Delete removes the capability row for a camera. Cascade from cameras
// also fires; this is for diagnostics only.
func (r *CameraCapabilitiesRepo) Delete(ctx context.Context, cameraID string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM camera_capabilities WHERE camera_id = ?`, cameraID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrCameraCapabilitiesNotFound
	}
	return nil
}

const cameraCapabilitiesSelect = `
SELECT camera_id, profiles_json, COALESCE(selected_profile_token, ''),
       has_audio, has_ptz, has_motion, has_io, has_imaging,
       COALESCE(vendor_capabilities_json, ''), probed_at
FROM camera_capabilities
`

func scanCameraCapabilities(row rowScanner) (*CameraCapabilities, error) {
	var c CameraCapabilities
	var hasAudio, hasPTZ, hasMotion, hasIO, hasImaging int
	var probedAt string
	if err := row.Scan(
		&c.CameraID, &c.ProfilesJSON, &c.SelectedProfileToken,
		&hasAudio, &hasPTZ, &hasMotion, &hasIO, &hasImaging,
		&c.VendorCapabilitiesJSON, &probedAt,
	); err != nil {
		return nil, err
	}
	c.HasAudio = hasAudio != 0
	c.HasPTZ = hasPTZ != 0
	c.HasMotion = hasMotion != 0
	c.HasIO = hasIO != 0
	c.HasImaging = hasImaging != 0
	t, err := ParseTime(probedAt)
	if err != nil {
		return nil, err
	}
	c.ProbedAt = t
	return &c, nil
}

// CameraGuardAction is something the assistant switched on or moved
// that the recorder must put back at UndoAt: a siren or a light to
// switch off, or a camera to send back to where it was pointing. It is
// stored, not held in memory, so it is still put back after a restart.
type CameraGuardAction struct {
	CameraID string
	// Kind is one of the GuardAction constants; a camera has at most
	// one action of each kind.
	Kind string
	// DetailJSON is what the undo needs: the output to switch off or
	// the preset to return to, and the AI actor to record it under.
	DetailJSON string
	UndoAt     time.Time
	CreatedAt  time.Time
}

// The kinds of CameraGuardAction.
const (
	GuardActionSiren     = "siren"
	GuardActionLight     = "light"
	GuardActionPTZReturn = "ptz_return"
)

// GetGuardOutputs returns what a camera was last found to have that
// can be switched (a JSON list of outputs) and when it was asked. A
// camera that was never asked returns "", the zero time and no error.
func (r *CameraCapabilitiesRepo) GetGuardOutputs(ctx context.Context, cameraID string) (string, time.Time, error) {
	var outputs, probedAt string
	err := r.db.QueryRowContext(ctx,
		`SELECT outputs_json, probed_at FROM camera_guard WHERE camera_id = ?`, cameraID).Scan(&outputs, &probedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	at, err := ParseTime(probedAt)
	if err != nil {
		return "", time.Time{}, err
	}
	return outputs, at, nil
}

// SetGuardOutputs stores what a camera has that can be switched,
// replacing what was stored before. An empty list is "[]".
func (r *CameraCapabilitiesRepo) SetGuardOutputs(ctx context.Context, cameraID, outputsJSON string, probedAt time.Time) error {
	if outputsJSON == "" {
		outputsJSON = "[]"
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO camera_guard (camera_id, outputs_json, probed_at) VALUES (?, ?, ?)
		ON CONFLICT(camera_id) DO UPDATE SET
		    outputs_json = excluded.outputs_json,
		    probed_at = excluded.probed_at
	`, cameraID, outputsJSON, FormatTime(probedAt))
	return err
}

// PutGuardAction stores an action to undo, replacing the camera's
// action of the same kind. CreatedAt is set to now when zero.
func (r *CameraCapabilitiesRepo) PutGuardAction(ctx context.Context, a *CameraGuardAction) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	if a.DetailJSON == "" {
		a.DetailJSON = "{}"
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO camera_guard_actions (camera_id, kind, detail_json, undo_at, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(camera_id, kind) DO UPDATE SET
		    detail_json = excluded.detail_json,
		    undo_at = excluded.undo_at
	`, a.CameraID, a.Kind, a.DetailJSON, FormatTime(a.UndoAt), FormatTime(a.CreatedAt))
	return err
}

const cameraGuardActionSelect = `SELECT camera_id, kind, detail_json, undo_at, created_at FROM camera_guard_actions`

func scanCameraGuardAction(row rowScanner) (*CameraGuardAction, error) {
	var a CameraGuardAction
	var undoAt, createdAt string
	if err := row.Scan(&a.CameraID, &a.Kind, &a.DetailJSON, &undoAt, &createdAt); err != nil {
		return nil, err
	}
	var err error
	if a.UndoAt, err = ParseTime(undoAt); err != nil {
		return nil, err
	}
	if a.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	return &a, nil
}

// GetGuardAction returns a camera's action of one kind, or nil and no
// error when there is none.
func (r *CameraCapabilitiesRepo) GetGuardAction(ctx context.Context, cameraID, kind string) (*CameraGuardAction, error) {
	a, err := scanCameraGuardAction(r.db.QueryRowContext(ctx,
		cameraGuardActionSelect+` WHERE camera_id = ? AND kind = ?`, cameraID, kind))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// DeleteGuardAction removes a camera's action of one kind and reports
// whether there was one.
func (r *CameraCapabilitiesRepo) DeleteGuardAction(ctx context.Context, cameraID, kind string) (bool, error) {
	res, err := r.db.ExecContext(ctx,
		`DELETE FROM camera_guard_actions WHERE camera_id = ? AND kind = ?`, cameraID, kind)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListGuardActionsDue returns the actions whose undo time has come,
// the longest overdue first.
func (r *CameraCapabilitiesRepo) ListGuardActionsDue(ctx context.Context, now time.Time) ([]*CameraGuardAction, error) {
	rows, err := r.db.QueryContext(ctx,
		cameraGuardActionSelect+` WHERE undo_at <= ? ORDER BY undo_at, camera_id, kind`, FormatTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CameraGuardAction
	for rows.Next() {
		a, err := scanCameraGuardAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
