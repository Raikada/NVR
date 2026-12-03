package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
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

// AIProfile is a person or a vehicle the owner wants the assistant to know.
type AIProfile struct {
	ID, Kind, Name, Description, Notes, OwnerID, Plate, PlateKey, WrittenBy string
	CreatedAt, UpdatedAt                                                    time.Time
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

// AIFaceEmbedding is one face on file: whose it is and the picture it is from.
type AIFaceEmbedding struct {
	ProfileID, ProfileName, PictureID string
	Embedding                         []float32
}

// AIProfilesRepo reads and writes ai_profiles and ai_profile_pictures.
type AIProfilesRepo struct {
	db *sql.DB
}

const aiProfileColumns = `id, kind, name, description, notes, COALESCE(owner_id, ''), plate, plate_key,
	written_by_json, created_at, updated_at`

func scanAIProfile(row rowScanner) (*AIProfile, error) {
	var p AIProfile
	var created, updated string
	if err := row.Scan(&p.ID, &p.Kind, &p.Name, &p.Description, &p.Notes, &p.OwnerID, &p.Plate, &p.PlateKey,
		&p.WrittenBy, &created, &updated); err != nil {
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

// Insert stores a profile. An empty id is made up and zero times become
// now. ErrAIProfileExists when the name is taken.
func (r *AIProfilesRepo) Insert(ctx context.Context, p *AIProfile) error {
	stamp(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_profiles (id, kind, name, description, notes, owner_id, plate, plate_key,
			written_by_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?)`,
		p.ID, p.Kind, p.Name, p.Description, p.Notes, p.OwnerID, p.Plate, p.PlateKey,
		writtenBy(p.WrittenBy), FormatTime(p.CreatedAt), FormatTime(p.UpdatedAt))
	if isUniqueErr(err) {
		return ErrAIProfileExists
	}
	return err
}

// Get returns one profile. ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Get(ctx context.Context, id string) (*AIProfile, error) {
	p, err := scanAIProfile(r.db.QueryRowContext(ctx, `SELECT `+aiProfileColumns+` FROM ai_profiles WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAIMemoryNotFound
	}
	return p, err
}

// List returns the profiles of one kind ("" for both), by name.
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

// Update writes a profile's name, description, notes, owner, plate and
// updated_at (now). The kind never changes. ErrAIProfileExists when the
// name is taken; ErrAIMemoryNotFound.
func (r *AIProfilesRepo) Update(ctx context.Context, p *AIProfile) error {
	p.UpdatedAt = time.Now().UTC()
	res, err := r.db.ExecContext(ctx, `
		UPDATE ai_profiles SET name = ?, description = ?, notes = ?, owner_id = NULLIF(?, ''),
			plate = ?, plate_key = ?, updated_at = ?
		WHERE id = ?`,
		p.Name, p.Description, p.Notes, p.OwnerID, p.Plate, p.PlateKey, FormatTime(p.UpdatedAt), p.ID)
	if isUniqueErr(err) {
		return ErrAIProfileExists
	}
	return affected(res, err)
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
	stamp(&p.ID, &p.CreatedAt, nil)
	var blob any
	if p.FaceState == "ok" && len(p.Embedding) > 0 {
		blob = EncodeEmbedding(p.Embedding)
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO ai_profile_pictures (id, profile_id, path, width, height, size_bytes, source, event_id,
			face_state, face_model, embedding, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ProfileID, p.Path, p.Width, p.Height, p.SizeBytes, p.Source, p.EventID,
		p.FaceState, p.FaceModel, blob, FormatTime(p.CreatedAt))
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return ErrAIMemoryNotFound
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
// with face_state 'ok' and this face_model, by profile name and then age.
func (r *AIProfilesRepo) FaceEmbeddings(ctx context.Context, model string) ([]AIFaceEmbedding, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT pr.id, pr.name, p.id, p.embedding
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
		if err := rows.Scan(&e.ProfileID, &e.ProfileName, &e.PictureID, &blob); err != nil {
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
