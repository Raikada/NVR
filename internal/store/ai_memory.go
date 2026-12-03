package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrAIMemoryNotFound is returned when there is no such note, profile,
// picture or standing instruction.
var ErrAIMemoryNotFound = errors.New("not found in the assistant's memory")

// ErrAIProfileExists is returned when another profile of the same kind
// already has the name (case does not count).
var ErrAIProfileExists = errors.New("a profile with this name already exists")

// isUniqueErr reports whether err is a broken UNIQUE or PRIMARY KEY
// rule, and not a broken foreign key or CHECK.
func isUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE") || strings.Contains(msg, "PRIMARY KEY")
}

// writtenBy is the stored form of who wrote something: the JSON of a
// defs.CaseActor, or an empty object.
func writtenBy(s string) string {
	if s == "" {
		return "{}"
	}
	return s
}

// stamp fills what a new row needs and the caller left out: an id, the
// time it was created (now), and updated at that same moment.
func stamp(id *string, created, updated *time.Time) {
	if *id == "" {
		*id = uuid.NewString()
	}
	if created.IsZero() {
		*created = time.Now().UTC()
	}
	if updated != nil && updated.IsZero() {
		*updated = *created
	}
}

// affected turns "no row was changed" into ErrAIMemoryNotFound.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAIMemoryNotFound
	}
	return nil
}

// ---- notes ----

// AINote is one thing the assistant keeps in mind about the site or
// about one camera.
type AINote struct {
	ID, CameraID, Text, Source string // CameraID "" = the whole site (NULL in the table)
	WrittenBy                  string // JSON of defs.CaseActor
	CreatedAt, UpdatedAt       time.Time
}

// AINotesRepo reads and writes ai_notes.
type AINotesRepo struct {
	db *sql.DB
}

const aiNoteColumns = `id, COALESCE(camera_id, ''), text, source, written_by_json, created_at, updated_at`

func scanAINote(row rowScanner) (*AINote, error) {
	var n AINote
	var created, updated string
	if err := row.Scan(&n.ID, &n.CameraID, &n.Text, &n.Source, &n.WrittenBy, &created, &updated); err != nil {
		return nil, err
	}
	var err error
	if n.CreatedAt, err = ParseTime(created); err != nil {
		return nil, err
	}
	if n.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, err
	}
	return &n, nil
}

func (r *AINotesRepo) query(ctx context.Context, q string, args ...any) ([]*AINote, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AINote{}
	for rows.Next() {
		n, err := scanAINote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

const aiNoteInsert = `
	INSERT INTO ai_notes (id, camera_id, text, source, written_by_json, created_at, updated_at)
	VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?)`

func aiNoteArgs(n *AINote) []any {
	return []any{
		n.ID, n.CameraID, n.Text, n.Source, writtenBy(n.WrittenBy),
		FormatTime(n.CreatedAt), FormatTime(n.UpdatedAt),
	}
}

// Insert stores a note. An empty id is made up and zero times become now.
func (r *AINotesRepo) Insert(ctx context.Context, n *AINote) error {
	stamp(&n.ID, &n.CreatedAt, &n.UpdatedAt)
	_, err := r.db.ExecContext(ctx, aiNoteInsert, aiNoteArgs(n)...)
	return err
}

// Get returns one note. ErrAIMemoryNotFound.
func (r *AINotesRepo) Get(ctx context.Context, id string) (*AINote, error) {
	n, err := scanAINote(r.db.QueryRowContext(ctx, `SELECT `+aiNoteColumns+` FROM ai_notes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return n, err
}

// List returns every note, the most recently updated first.
func (r *AINotesRepo) List(ctx context.Context) ([]*AINote, error) {
	return r.query(ctx, `SELECT `+aiNoteColumns+` FROM ai_notes ORDER BY updated_at DESC, id DESC`)
}

// ListScope returns the notes of one scope (a camera, or "" for the
// whole site) from one source ("" for both), the oldest first.
func (r *AINotesRepo) ListScope(ctx context.Context, cameraID, source string) ([]*AINote, error) {
	return r.query(ctx, `SELECT `+aiNoteColumns+` FROM ai_notes
		WHERE COALESCE(camera_id, '') = ? AND (? = '' OR source = ?)
		ORDER BY updated_at, id`, cameraID, source, source)
}

// Update writes a note's text, camera and updated_at (now).
// ErrAIMemoryNotFound.
func (r *AINotesRepo) Update(ctx context.Context, n *AINote) error {
	n.UpdatedAt = time.Now().UTC()
	return affected(r.db.ExecContext(ctx, `
		UPDATE ai_notes SET text = ?, camera_id = NULLIF(?, ''), updated_at = ? WHERE id = ?`,
		n.Text, n.CameraID, FormatTime(n.UpdatedAt), n.ID))
}

// Delete removes a note. ErrAIMemoryNotFound.
func (r *AINotesRepo) Delete(ctx context.Context, id string) error {
	return affected(r.db.ExecContext(ctx, `DELETE FROM ai_notes WHERE id = ?`, id))
}

// ReplaceLearned swaps every source='assistant' note of one scope for the
// given ones in a single transaction (consolidation). The given notes are
// stored with that scope and source whatever they say themselves.
func (r *AINotesRepo) ReplaceLearned(ctx context.Context, cameraID string, notes []*AINote) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM ai_notes WHERE COALESCE(camera_id, '') = ? AND source = 'assistant'`, cameraID); err != nil {
		return err
	}
	for _, n := range notes {
		n.CameraID, n.Source = cameraID, "assistant"
		stamp(&n.ID, &n.CreatedAt, &n.UpdatedAt)
		if _, err := tx.ExecContext(ctx, aiNoteInsert, aiNoteArgs(n)...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- profiles ----

// How far a profile is trusted. What the assistant makes by itself is
// suggested; only a confirmed profile gives anyone standing. The values
// are defs.AITrustSuggested and defs.AITrustConfirmed.
const (
	aiTrustSuggested = "suggested"
	aiTrustConfirmed = "confirmed"
)

// AIProfile is a person or a vehicle the assistant knows: one the owner
// put there or confirmed, or one the assistant made by itself.
type AIProfile struct {
	ID, Kind, Name, Description, Notes, OwnerID, Plate, PlateKey, WrittenBy string
	CreatedAt, UpdatedAt                                                    time.Time
	// Trust is suggested or confirmed; "" on Insert means confirmed.
	Trust string
	// SeenCount is how many sightings the assistant counted, SeenDays on
	// how many different days.
	SeenCount, SeenDays int
	// FirstSeenAt and LastSeenAt are zero while it was never seen.
	FirstSeenAt, LastSeenAt time.Time
	// LastSeenDay is YYYY-MM-DD in the recorder's zone.
	LastSeenDay, LastSeenCamera string
	// ConfirmedAt and ConfirmedBy (a user id) say who made it trusted.
	ConfirmedAt time.Time
	ConfirmedBy string
}

// AIProfilePicture is one picture of a profile. The file itself is in
// the memory folder; Path is relative to it.
type AIProfilePicture struct {
	ID, ProfileID, Path                   string
	Width, Height                         int
	SizeBytes                             int64
	Source, EventID, FaceState, FaceModel string
	Embedding                             []float32 // nil unless FaceState == "ok"
	CreatedAt                             time.Time
}

// AIFaceEmbedding is one face on file: whose it is, the picture it is
// from, and how far that profile is trusted (suggested | confirmed).
type AIFaceEmbedding struct {
	ProfileID, ProfileName, PictureID string
	Embedding                         []float32
	Trust                             string
}

// AIProfilesRepo reads and writes ai_profiles and ai_profile_pictures.
type AIProfilesRepo struct {
	db *sql.DB
}

const aiProfileColumns = `id, kind, name, description, notes, COALESCE(owner_id, ''), plate, plate_key,
	written_by_json, created_at, updated_at, trust, seen_count, seen_days, first_seen_at, last_seen_at,
	last_seen_day, last_seen_camera, confirmed_at, confirmed_by`

func scanAIProfile(row rowScanner) (*AIProfile, error) {
	var p AIProfile
	var created, updated string
	var firstSeen, lastSeen, confirmed sql.NullString
	if err := row.Scan(&p.ID, &p.Kind, &p.Name, &p.Description, &p.Notes, &p.OwnerID, &p.Plate, &p.PlateKey,
		&p.WrittenBy, &created, &updated, &p.Trust, &p.SeenCount, &p.SeenDays, &firstSeen, &lastSeen,
		&p.LastSeenDay, &p.LastSeenCamera, &confirmed, &p.ConfirmedBy); err != nil {
		return nil, err
	}
	if err := scanTime(firstSeen, &p.FirstSeenAt); err != nil {
		return nil, err
	}
	if err := scanTime(lastSeen, &p.LastSeenAt); err != nil {
		return nil, err
	}
	if err := scanTime(confirmed, &p.ConfirmedAt); err != nil {
		return nil, err
	}
	var err error
	if p.CreatedAt, err = ParseTime(created); err != nil {
		return nil, err
	}
	if p.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, err
	}
	return &p, nil
}

// nullTime is a time for a column that is NULL while it is not set.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return FormatTime(t)
}

// Insert stores a profile. An empty id is made up and zero times become
// now. An empty Trust means confirmed. Trust, ConfirmedBy and
// ConfirmedAt are stored as given, and so are the seen numbers (zero
// for a profile that was never seen). ErrAIProfileExists when the name
// is taken.
func (r *AIProfilesRepo) Insert(ctx context.Context, p *AIProfile) error {
	stamp(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	if p.Trust == "" {
		p.Trust = aiTrustConfirmed
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_profiles (id, kind, name, description, notes, owner_id, plate, plate_key,
			written_by_json, created_at, updated_at, trust, seen_count, seen_days, first_seen_at, last_seen_at,
			last_seen_day, last_seen_camera, confirmed_at, confirmed_by)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Kind, p.Name, p.Description, p.Notes, p.OwnerID, p.Plate, p.PlateKey,
		writtenBy(p.WrittenBy), FormatTime(p.CreatedAt), FormatTime(p.UpdatedAt),
		p.Trust, p.SeenCount, p.SeenDays, nullTime(p.FirstSeenAt), nullTime(p.LastSeenAt),
		p.LastSeenDay, p.LastSeenCamera, nullTime(p.ConfirmedAt), p.ConfirmedBy)
	if isUniqueErr(err) {
		return ErrAIProfileExists
	}
	return err
}

func getAIProfile(ctx context.Context, q dbtx, id string) (*AIProfile, error) {
	p, err := scanAIProfile(q.QueryRowContext(ctx, `SELECT `+aiProfileColumns+` FROM ai_profiles WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return p, err
}

// Get returns one profile. ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Get(ctx context.Context, id string) (*AIProfile, error) {
	return getAIProfile(ctx, r.db, id)
}

// List returns the profiles of one kind ("" for both), by name: the
// suggested and the confirmed alike.
func (r *AIProfilesRepo) List(ctx context.Context, kind string) ([]*AIProfile, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiProfileColumns+` FROM ai_profiles
		WHERE ? = '' OR kind = ? ORDER BY name, id`, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIProfile{}
	for rows.Next() {
		p, err := scanAIProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ErrAIProfileNotSuggested is returned by the writes that only a
// suggested profile takes (UpdateSuggested, AddPictureToSuggested,
// MergeSuggested) when the profile is confirmed: a person confirmed it,
// perhaps a moment ago, and the assistant on its own may not change it.
var ErrAIProfileNotSuggested = errors.New("the profile is confirmed")

// Update writes a profile's name, description, notes, owner, plate and
// updated_at (now). The kind never changes, and neither do the trust
// and the seen numbers: those have Confirm, Seen and Merge. ErrAIProfileExists when the
// name is taken; ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Update(ctx context.Context, p *AIProfile) error {
	return r.update(ctx, p, false)
}

// UpdateSuggested is Update for the assistant working on its own: the
// write happens only while the profile is still suggested, checked in
// the same statement. ErrAIProfileNotSuggested when it is confirmed.
func (r *AIProfilesRepo) UpdateSuggested(ctx context.Context, p *AIProfile) error {
	return r.update(ctx, p, true)
}

func (r *AIProfilesRepo) update(ctx context.Context, p *AIProfile, suggestedOnly bool) error {
	p.UpdatedAt = time.Now().UTC()
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_profiles SET name = ?, description = ?, notes = ?, owner_id = NULLIF(?, ''),
			plate = ?, plate_key = ?, updated_at = ?
		WHERE id = ? AND (? = 0 OR trust = ?)`,
		p.Name, p.Description, p.Notes, p.OwnerID, p.Plate, p.PlateKey, FormatTime(p.UpdatedAt), p.ID,
		suggestedOnly, aiTrustSuggested)
	if isUniqueErr(err) {
		return ErrAIProfileExists
	}
	if !suggestedOnly {
		return affected(res, err)
	}
	ok, err := changedAny(ctx, r.db, res, err, "ai_profiles", p.ID, ErrAIMemoryNotFound)
	if err == nil && !ok {
		return ErrAIProfileNotSuggested
	}
	return err
}

// Delete removes the profile, its pictures and every instruction whose
// profile list names it, in one transaction. It returns the picture paths
// (for the caller to remove from disk) and the ids of the instructions.
// A vehicle that belonged to a deleted person stays, without an owner.
// ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Delete(ctx context.Context, id string) (paths []string, instructions []string, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	paths = []string{}
	instructions = []string{}
	rows, err := tx.QueryContext(ctx, `SELECT path FROM ai_profile_pictures WHERE profile_id = ? ORDER BY created_at, id`, id)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, nil, err
		}
		paths = append(paths, p)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}

	rows, err = tx.QueryContext(ctx, `SELECT id, profile_ids_json FROM ai_instructions ORDER BY created_at, id`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var inID, list string
		if err := rows.Scan(&inID, &list); err != nil {
			rows.Close()
			return nil, nil, err
		}
		for _, pid := range decodeStrings(list) {
			if pid == id {
				instructions = append(instructions, inID)
				break
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	for _, inID := range instructions {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ai_instructions WHERE id = ?`, inID); err != nil {
			return nil, nil, err
		}
	}
	// The pictures go with the profile (ON DELETE CASCADE).
	if err := affected(tx.ExecContext(ctx, `DELETE FROM ai_profiles WHERE id = ?`, id)); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return paths, instructions, nil
}

// Seen counts one sighting of a profile: seen_count goes up by one,
// seen_days by one when day differs from the day of the sighting
// before, first_seen_at is set the first time (or moved back by an
// earlier sighting), and last_seen_at, day and camera become this
// sighting's. updated_at stays: that is when the profile's own words
// last changed. It returns the profile as it then is.
// ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Seen(ctx context.Context, id string, at time.Time, day, cameraID string) (*AIProfile, error) {
	when := FormatTime(at)
	p, err := scanAIProfile(r.db.QueryRowContext(ctx, `
		UPDATE ai_profiles SET
			seen_count = seen_count + 1,
			seen_days = seen_days + (CASE WHEN last_seen_day = ? THEN 0 ELSE 1 END),
			first_seen_at = CASE WHEN first_seen_at IS NULL OR first_seen_at > ? THEN ? ELSE first_seen_at END,
			last_seen_at = ?, last_seen_day = ?, last_seen_camera = ?
		WHERE id = ?
		RETURNING `+aiProfileColumns, day, when, when, when, day, cameraID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return p, err
}

// Confirm makes a suggested profile confirmed and stores who did it and
// when (also as updated_at). ok is false when it already was confirmed:
// nothing changed. ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Confirm(ctx context.Context, id, by string, at time.Time) (ok bool, err error) {
	when := FormatTime(at)
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_profiles SET trust = ?, confirmed_by = ?, confirmed_at = ?, updated_at = ?
		WHERE id = ? AND trust = ?`, aiTrustConfirmed, by, when, when, id, aiTrustSuggested)
	return changedAny(ctx, r.db, res, err, "ai_profiles", id, ErrAIMemoryNotFound)
}

// MovePicture gives a picture to another profile under a new path
// (relative to the memory folder). The caller moves the file.
// ErrAIMemoryNotFound when the picture or the profile is missing.
func (r *AIProfilesRepo) MovePicture(ctx context.Context, pictureID, toProfileID, newPath string) error {
	return inTx(ctx, r.db, func(tx *sql.Tx) error {
		if _, err := getAIProfile(ctx, tx, toProfileID); err != nil {
			return err
		}
		return affected(tx.ExecContext(ctx, `
			UPDATE ai_profile_pictures SET profile_id = ?, path = ? WHERE id = ?`, toProfileID, newPath, pictureID))
	})
}

// ErrAIProfileMerge is returned when two profiles cannot be folded into
// one: they are the same profile, or one is a person and the other a vehicle.
var ErrAIProfileMerge = errors.New("these two profiles cannot be merged")

// Merge folds other into keep in one transaction:
//   - the pictures in moved (picture id -> new path) go to keep; each
//     must be a picture of other;
//   - other's remaining pictures are deleted and their paths returned,
//     for the caller to remove the files;
//   - the seen numbers are added: seen_count summed, seen_days the
//     larger of the two, first seen the earlier, last seen the later
//     with its day and camera;
//   - vehicles owned by other are given to keep;
//   - every standing instruction that names other names keep instead, once;
//   - other is deleted.
//
// keep's name, words and trust stay as they are. ErrAIMemoryNotFound
// when either profile (or a picture in moved) is missing;
// ErrAIProfileMerge when they are the same or of different kinds.
func (r *AIProfilesRepo) Merge(ctx context.Context, keepID, otherID string, moved map[string]string) (removedPaths []string, err error) {
	return r.merge(ctx, keepID, otherID, moved, false)
}

// MergeSuggested is Merge for the assistant working on its own: both
// profiles must still be suggested, checked inside the transaction
// that merges them. ErrAIProfileNotSuggested when either is confirmed;
// nothing is changed then.
func (r *AIProfilesRepo) MergeSuggested(ctx context.Context, keepID, otherID string, moved map[string]string) (removedPaths []string, err error) {
	return r.merge(ctx, keepID, otherID, moved, true)
}

func (r *AIProfilesRepo) merge(ctx context.Context, keepID, otherID string, moved map[string]string, suggestedOnly bool) (removedPaths []string, err error) {
	if keepID == otherID {
		return nil, ErrAIProfileMerge
	}
	removedPaths = []string{}
	err = inTx(ctx, r.db, func(tx *sql.Tx) error {
		// The first statement is a write, so the transaction holds the
		// write lock before anything is read: a confirm cannot land
		// between this check and the merge.
		var stillSuggested int64
		if suggestedOnly {
			res, err := tx.ExecContext(ctx, `
				UPDATE ai_profiles SET trust = trust WHERE id IN (?, ?) AND trust = ?`,
				keepID, otherID, aiTrustSuggested)
			if err != nil {
				return err
			}
			if stillSuggested, err = res.RowsAffected(); err != nil {
				return err
			}
		}
		keep, err := getAIProfile(ctx, tx, keepID)
		if err != nil {
			return err
		}
		other, err := getAIProfile(ctx, tx, otherID)
		if err != nil {
			return err
		}
		if suggestedOnly && stillSuggested != 2 {
			return ErrAIProfileNotSuggested
		}
		if keep.Kind != other.Kind {
			return ErrAIProfileMerge
		}

		// Pictures: the chosen ones move, the rest go.
		ids := make([]string, 0, len(moved))
		for id := range moved {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if err := affected(tx.ExecContext(ctx, `
				UPDATE ai_profile_pictures SET profile_id = ?, path = ? WHERE id = ? AND profile_id = ?`,
				keepID, moved[id], id, otherID)); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `
			DELETE FROM ai_profile_pictures WHERE profile_id = ? RETURNING path`, otherID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				rows.Close()
				return err
			}
			removedPaths = append(removedPaths, path)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		sort.Strings(removedPaths)

		// The seen numbers.
		count := keep.SeenCount + other.SeenCount
		days := keep.SeenDays
		if other.SeenDays > days {
			days = other.SeenDays
		}
		first := keep.FirstSeenAt
		if first.IsZero() || (!other.FirstSeenAt.IsZero() && other.FirstSeenAt.Before(first)) {
			first = other.FirstSeenAt
		}
		last, lastDay, lastCamera := keep.LastSeenAt, keep.LastSeenDay, keep.LastSeenCamera
		if other.LastSeenAt.After(last) {
			last, lastDay, lastCamera = other.LastSeenAt, other.LastSeenDay, other.LastSeenCamera
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_profiles SET seen_count = ?, seen_days = ?, first_seen_at = ?, last_seen_at = ?,
				last_seen_day = ?, last_seen_camera = ?, updated_at = ?
			WHERE id = ?`, count, days, nullTime(first), nullTime(last), lastDay, lastCamera, Now(), keepID); err != nil {
			return err
		}

		// Vehicles of other become keep's.
		if _, err := tx.ExecContext(ctx, `
			UPDATE ai_profiles SET owner_id = ? WHERE owner_id = ? AND id <> ?`, keepID, otherID, keepID); err != nil {
			return err
		}

		// Standing instructions that name other name keep, once.
		type renamed struct{ id, list string }
		var changed []renamed
		irows, err := tx.QueryContext(ctx, `SELECT id, profile_ids_json FROM ai_instructions ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		for irows.Next() {
			var inID, list string
			if err := irows.Scan(&inID, &list); err != nil {
				irows.Close()
				return err
			}
			names, hit := []string{}, false
			seen := map[string]bool{}
			for _, pid := range decodeStrings(list) {
				if pid == otherID {
					pid, hit = keepID, true
				}
				if seen[pid] {
					continue
				}
				seen[pid] = true
				names = append(names, pid)
			}
			if hit {
				changed = append(changed, renamed{inID, encodeStrings(names)})
			}
		}
		if err := irows.Close(); err != nil {
			return err
		}
		for _, c := range changed {
			if _, err := tx.ExecContext(ctx, `UPDATE ai_instructions SET profile_ids_json = ? WHERE id = ?`, c.list, c.id); err != nil {
				return err
			}
		}

		return affected(tx.ExecContext(ctx, `DELETE FROM ai_profiles WHERE id = ?`, otherID))
	})
	if err != nil {
		return nil, err
	}
	return removedPaths, nil
}

// SuggestedSeenBefore lists the suggested profiles whose last sighting
// (or creation, when never seen) is before t, the longest unseen first.
// Never nil.
func (r *AIProfilesRepo) SuggestedSeenBefore(ctx context.Context, t time.Time) ([]*AIProfile, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiProfileColumns+` FROM ai_profiles
		WHERE trust = ? AND COALESCE(last_seen_at, created_at) < ?
		ORDER BY COALESCE(last_seen_at, created_at), id`, aiTrustSuggested, FormatTime(t))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIProfile{}
	for rows.Next() {
		p, err := scanAIProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const aiPictureColumns = `p.id, p.profile_id, p.path, p.width, p.height, p.size_bytes, p.source, p.event_id,
	p.face_state, p.face_model, p.created_at`

// scanAIPicture reads aiPictureColumns, followed by the embedding when
// withEmbedding is set.
func scanAIPicture(row rowScanner, withEmbedding bool) (*AIProfilePicture, error) {
	var p AIProfilePicture
	var created string
	var blob []byte
	dest := []any{
		&p.ID, &p.ProfileID, &p.Path, &p.Width, &p.Height, &p.SizeBytes, &p.Source, &p.EventID,
		&p.FaceState, &p.FaceModel, &created,
	}
	if withEmbedding {
		dest = append(dest, &blob)
	}
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	var err error
	if p.CreatedAt, err = ParseTime(created); err != nil {
		return nil, err
	}
	if p.FaceState == "ok" && len(blob) > 0 {
		if p.Embedding, err = DecodeEmbedding(blob); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

func (r *AIProfilesRepo) pictures(ctx context.Context, withEmbedding bool, q string, args ...any) ([]*AIProfilePicture, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIProfilePicture{}
	for rows.Next() {
		p, err := scanAIPicture(rows, withEmbedding)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddPicture stores a picture's row (an empty id is made up). The embedding is kept only when
// FaceState is "ok". ErrAIMemoryNotFound when there is no such profile.
func (r *AIProfilesRepo) AddPicture(ctx context.Context, p *AIProfilePicture) error {
	return r.addPicture(ctx, p, false)
}

// AddPictureToSuggested is AddPicture for the assistant working on its
// own: the row is stored only while the profile is still suggested,
// checked in the same statement. ErrAIProfileNotSuggested when it is
// confirmed.
func (r *AIProfilesRepo) AddPictureToSuggested(ctx context.Context, p *AIProfilePicture) error {
	return r.addPicture(ctx, p, true)
}

func (r *AIProfilesRepo) addPicture(ctx context.Context, p *AIProfilePicture, suggestedOnly bool) error {
	stamp(&p.ID, &p.CreatedAt, nil)
	var blob any
	if p.FaceState == "ok" && len(p.Embedding) > 0 {
		blob = EncodeEmbedding(p.Embedding)
	}
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_profile_pictures (id, profile_id, path, width, height, size_bytes, source, event_id,
			face_state, face_model, embedding, created_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE ? = 0 OR EXISTS (SELECT 1 FROM ai_profiles WHERE id = ? AND trust = ?)`,
		p.ID, p.ProfileID, p.Path, p.Width, p.Height, p.SizeBytes, p.Source, p.EventID,
		p.FaceState, p.FaceModel, blob, FormatTime(p.CreatedAt),
		suggestedOnly, p.ProfileID, aiTrustSuggested)
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return ErrAIMemoryNotFound
	}
	if err != nil || !suggestedOnly {
		return err
	}
	ok, err := changedAny(ctx, r.db, res, nil, "ai_profiles", p.ProfileID, ErrAIMemoryNotFound)
	if err == nil && !ok {
		return ErrAIProfileNotSuggested
	}
	return err
}

// GetPicture returns one picture with its embedding. ErrAIMemoryNotFound.
func (r *AIProfilesRepo) GetPicture(ctx context.Context, id string) (*AIProfilePicture, error) {
	p, err := scanAIPicture(r.db.QueryRowContext(ctx,
		`SELECT `+aiPictureColumns+`, p.embedding FROM ai_profile_pictures p WHERE p.id = ?`, id), true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return p, err
}

// Pictures returns a profile's pictures with their embeddings, the oldest first.
func (r *AIProfilesRepo) Pictures(ctx context.Context, profileID string) ([]*AIProfilePicture, error) {
	return r.pictures(ctx, true, `SELECT `+aiPictureColumns+`, p.embedding FROM ai_profile_pictures p
		WHERE p.profile_id = ? ORDER BY p.created_at, p.id`, profileID)
}

// AllPictures returns every picture of every profile, without
// embeddings, the oldest first.
func (r *AIProfilesRepo) AllPictures(ctx context.Context) ([]*AIProfilePicture, error) {
	return r.pictures(ctx, false, `SELECT `+aiPictureColumns+` FROM ai_profile_pictures p
		ORDER BY p.created_at, p.id`)
}

// DeletePicture removes a picture's row and returns its path, for the
// caller to remove the file. ErrAIMemoryNotFound.
func (r *AIProfilesRepo) DeletePicture(ctx context.Context, id string) (path string, err error) {
	err = r.db.QueryRowContext(ctx, `DELETE FROM ai_profile_pictures WHERE id = ? RETURNING path`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAIMemoryNotFound
	}
	return path, err
}

// SetPictureFace stores what face recognition made of a picture: the
// state, the model that looked, and the embedding, which is kept only
// when the state is "ok". ErrAIMemoryNotFound.
func (r *AIProfilesRepo) SetPictureFace(ctx context.Context, pictureID, state, model string, embedding []float32) error {
	var blob any
	if state == "ok" && len(embedding) > 0 {
		blob = EncodeEmbedding(embedding)
	}
	return affected(r.db.ExecContext(ctx, `
		UPDATE ai_profile_pictures SET face_state = ?, face_model = ?, embedding = ? WHERE id = ?`,
		state, model, blob, pictureID))
}

// FaceEmbeddings returns the faces on file: pictures of person profiles
// with face_state 'ok' and this face_model, by profile name and then
// age. Every enrolled face is there, each with its profile's trust: the
// caller decides what a suggested profile's face may be used for.
func (r *AIProfilesRepo) FaceEmbeddings(ctx context.Context, model string) ([]AIFaceEmbedding, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT pr.id, pr.name, p.id, p.embedding, pr.trust
		FROM ai_profile_pictures p JOIN ai_profiles pr ON pr.id = p.profile_id
		WHERE pr.kind = 'person' AND p.face_state = 'ok' AND p.face_model = ? AND p.embedding IS NOT NULL
		ORDER BY pr.name, pr.id, p.created_at, p.id`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AIFaceEmbedding{}
	for rows.Next() {
		var e AIFaceEmbedding
		var blob []byte
		if err := rows.Scan(&e.ProfileID, &e.ProfileName, &e.PictureID, &blob, &e.Trust); err != nil {
			return nil, err
		}
		if e.Embedding, err = DecodeEmbedding(blob); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PendingFacePictures returns the pictures face recognition still has to
// look at: pictures of person profiles that are 'pending', or 'ok' or
// 'no_face' under another model. Without embeddings, the oldest first.
func (r *AIProfilesRepo) PendingFacePictures(ctx context.Context, model string) ([]*AIProfilePicture, error) {
	return r.pictures(ctx, false, `SELECT `+aiPictureColumns+`
		FROM ai_profile_pictures p JOIN ai_profiles pr ON pr.id = p.profile_id
		WHERE pr.kind = 'person'
		  AND (p.face_state = 'pending' OR (p.face_state IN ('ok', 'no_face') AND p.face_model <> ?))
		ORDER BY p.created_at, p.id`, model)
}

// EncodeEmbedding writes a face embedding as float32 values, little endian.
func EncodeEmbedding(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// DecodeEmbedding reads what EncodeEmbedding wrote. It is an error
// unless len(b) is a positive multiple of 4.
func DecodeEmbedding(b []byte) ([]float32, error) {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil, errors.New("a stored face embedding has the wrong length")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}

// ---- standing instructions ----

// AIInstruction is something the owner told the assistant to do whenever
// it applies ("welcome Makayla home").
type AIInstruction struct {
	ID, Text, Repeat                 string
	ProfileIDs, CameraIDs            []string
	LastDoneAt                       *time.Time
	LastEventID, LastNote, WrittenBy string
	CreatedAt, UpdatedAt             time.Time
}

// AIInstructionsRepo reads and writes ai_instructions.
type AIInstructionsRepo struct {
	db *sql.DB
}

const aiInstructionColumns = `id, text, repeat, profile_ids_json, camera_ids_json, COALESCE(last_done_at, ''),
	last_event_id, last_note, written_by_json, created_at, updated_at`

func scanAIInstruction(row rowScanner) (*AIInstruction, error) {
	var in AIInstruction
	var profiles, cameras, done, created, updated string
	if err := row.Scan(&in.ID, &in.Text, &in.Repeat, &profiles, &cameras, &done,
		&in.LastEventID, &in.LastNote, &in.WrittenBy, &created, &updated); err != nil {
		return nil, err
	}
	in.ProfileIDs, in.CameraIDs = decodeStrings(profiles), decodeStrings(cameras)
	if done != "" {
		t, err := ParseTime(done)
		if err != nil {
			return nil, err
		}
		in.LastDoneAt = &t
	}
	var err error
	if in.CreatedAt, err = ParseTime(created); err != nil {
		return nil, err
	}
	if in.UpdatedAt, err = ParseTime(updated); err != nil {
		return nil, err
	}
	return &in, nil
}

// Insert stores an instruction. An empty id is made up and zero times become now.
func (r *AIInstructionsRepo) Insert(ctx context.Context, in *AIInstruction) error {
	stamp(&in.ID, &in.CreatedAt, &in.UpdatedAt)
	var done any
	if in.LastDoneAt != nil {
		done = FormatTime(*in.LastDoneAt)
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_instructions (id, text, repeat, profile_ids_json, camera_ids_json, last_done_at,
			last_event_id, last_note, written_by_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.Text, in.Repeat, encodeStrings(in.ProfileIDs), encodeStrings(in.CameraIDs), done,
		in.LastEventID, in.LastNote, writtenBy(in.WrittenBy), FormatTime(in.CreatedAt), FormatTime(in.UpdatedAt))
	return err
}

// Get returns one instruction. ErrAIMemoryNotFound.
func (r *AIInstructionsRepo) Get(ctx context.Context, id string) (*AIInstruction, error) {
	in, err := scanAIInstruction(r.db.QueryRowContext(ctx,
		`SELECT `+aiInstructionColumns+` FROM ai_instructions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return in, err
}

// List returns every instruction, the oldest first.
func (r *AIInstructionsRepo) List(ctx context.Context) ([]*AIInstruction, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+aiInstructionColumns+` FROM ai_instructions ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AIInstruction{}
	for rows.Next() {
		in, err := scanAIInstruction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// Update writes an instruction's text, repeat, the two lists and
// updated_at (now); never the last-done fields. ErrAIMemoryNotFound.
func (r *AIInstructionsRepo) Update(ctx context.Context, in *AIInstruction) error {
	in.UpdatedAt = time.Now().UTC()
	return affected(r.db.ExecContext(ctx, `
		UPDATE ai_instructions SET text = ?, repeat = ?, profile_ids_json = ?, camera_ids_json = ?, updated_at = ?
		WHERE id = ?`,
		in.Text, in.Repeat, encodeStrings(in.ProfileIDs), encodeStrings(in.CameraIDs),
		FormatTime(in.UpdatedAt), in.ID))
}

// Delete removes an instruction. ErrAIMemoryNotFound.
func (r *AIInstructionsRepo) Delete(ctx context.Context, id string) error {
	return affected(r.db.ExecContext(ctx, `DELETE FROM ai_instructions WHERE id = ?`, id))
}

// MarkDone records that the instruction was carried out: when, on which
// event, and the assistant's note about it. updated_at stays: that is
// when a person last changed the instruction. ErrAIMemoryNotFound.
func (r *AIInstructionsRepo) MarkDone(ctx context.Context, id string, at time.Time, eventID, note string) error {
	return affected(r.db.ExecContext(ctx, `
		UPDATE ai_instructions SET last_done_at = ?, last_event_id = ?, last_note = ? WHERE id = ?`,
		FormatTime(at), eventID, note, id))
}

// ClearDone forgets that the instruction was carried out, so it is due
// again. ErrAIMemoryNotFound.
func (r *AIInstructionsRepo) ClearDone(ctx context.Context, id string) error {
	return affected(r.db.ExecContext(ctx, `
		UPDATE ai_instructions SET last_done_at = NULL, last_event_id = '', last_note = '' WHERE id = ?`, id))
}
