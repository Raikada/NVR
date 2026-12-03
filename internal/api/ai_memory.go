// Package api: what the assistant remembers.
//
// Four kinds of thing are kept, all in the recorder's own database:
// notes (something to know about the site or one camera), people and
// vehicles the owner wants recognised (a profile, with pictures), and
// standing instructions (something the owner asked for in advance,
// such as "welcome Makayla home"). The owner reads and changes all of
// it on the Memory screen; the assistant reaches it through five tools
// (ai_memory_tools.go) and is shown it at the start of its work
// (ai_memory_block.go).
//
// This file holds the rules every writer goes through, a person's
// request and the assistant's tool alike: what is valid, how many of
// each there may be, and the audit entry. Nothing here is a setting:
// every number is a constant.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	aiMemoryBlockChars     = 8_000 // the memory block never exceeds this
	aiNoteMaxChars         = 400
	aiNotesLearnedPerScope = 12 // notes the assistant wrote itself, per camera (and for the whole site)
	aiNotesLearnedKeep     = 6  // what consolidation brings them down to
	aiNotesToldPerScope    = 40 // notes a person wrote or told, per camera (and whole site)
	aiProfilesPerKind      = 50
	aiProfilePicturesMax   = 8
	aiProfileNameMax       = 60
	aiProfileDescMax       = 600
	aiProfileNotesMax      = 1_000
	aiInstructionsMax      = 30
	aiInstructionMaxChars  = 600
	aiPictureMaxBytes      = 10 << 20
	aiPictureLongSide      = 1280
	aiRecallPictureWidth   = 512
	aiRecallResults        = 8
	faceMatchSure          = 0.45  // cosine; above the model's documented same-person line
	faceMatchPossible      = 0.363 // OpenCV's documented cosine threshold for SFace
	faceMatchLead          = 0.05  // a sure match must beat the next profile by this much

	// aiInstructionNoteMax is the longest note kept about a standing
	// instruction that was carried out.
	aiInstructionNoteMax = 200
	// aiMemoryAuditText is how much of a text an audit entry carries.
	aiMemoryAuditText = 80
)

// The audit actions of the assistant's memory. Their details carry the
// kind, the id and a name or the start of a text; never a picture and
// never a face embedding.
const (
	auditActionMemoryRemembered      = "memory.remembered"
	auditActionMemoryUpdated         = "memory.updated"
	auditActionMemoryForgotten       = "memory.forgotten"
	auditActionMemoryPictureAdded    = "memory.picture.added"
	auditActionMemoryPictureRemoved  = "memory.picture.removed"
	auditActionMemoryInstructionDone = "memory.instruction.done"
	auditActionMemoryConsolidated    = "memory.consolidated"

	auditResourceMemory = "ai_memory"
)

// FoundFace is one face in a picture.
type FoundFace struct {
	Box       [4]float64 // x, y, width, height as fractions of the picture
	Score     float64
	Embedding []float32 // unit length
}

// FaceFinder is local face recognition; nil on a recorder without it.
type FaceFinder interface {
	// Faces finds the faces in a JPEG. regions are x, y, width, height
	// as fractions of the picture; none means the whole picture.
	Faces(ctx context.Context, jpeg []byte, regions [][4]float64) ([]FoundFace, error)
	FaceStatus() defs.AIFaceStatus
}

// memoryError is a refusal with the HTTP status a request gets for it.
// Its sentence is what a person reads and what the assistant is told.
type memoryError struct {
	status int
	text   string
}

func (e *memoryError) Error() string { return e.text }

func memErrf(status int, format string, args ...any) error {
	return &memoryError{status: status, text: fmt.Sprintf(format, args...)}
}

var errMemoryUnavailable = &memoryError{
	status: http.StatusServiceUnavailable,
	text:   "The assistant's memory is not available: the recorder database is not open.",
}

// memoryBy is who is writing to the memory: a signed-in person, or the
// assistant with who it worked for.
type memoryBy struct {
	actor         defs.CaseActor
	kind          defs.AuditActorKind
	sourceIP      string
	correlationID string
}

func (by memoryBy) writtenBy() string {
	b, err := json.Marshal(by.actor)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// memoryBy is the assistant as the memory sees it: the AI actor,
// working for the person asking, or for nobody ("auto").
func (t *aiToolbox) memoryBy() memoryBy {
	name := t.actorName
	if name == "" {
		name = aiCaseActorName
	}
	return memoryBy{
		actor:         defs.CaseActor{Kind: defs.CaseActorAI, ID: t.actorID, Name: name, OnBehalfOf: t.onBehalfOf},
		kind:          defs.AuditActorKindAI,
		sourceIP:      t.sourceIP,
		correlationID: t.correlationID,
	}
}

// auditMemory writes one of the memory.* entries. label is a name or a
// text; only its first 80 characters are kept.
func (a *API) auditMemory(by memoryBy, action, kind, id, label string, extra map[string]string) {
	attrs := map[string]string{"kind": kind}
	if label = oneLine(label); label != "" {
		key := "text"
		if kind == defs.AIMemoryPerson || kind == defs.AIMemoryVehicle {
			key = "name"
		}
		attrs[key] = cutRunes(label, aiMemoryAuditText)
	}
	for k, v := range extra {
		if v != "" {
			attrs[k] = v
		}
	}
	if by.kind == defs.AuditActorKindAI {
		attrs["on_behalf_of"] = by.actor.OnBehalfOf
	}
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     by.kind,
		ActorID:       by.actor.ID,
		Action:        action,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  auditResourceMemory,
		ResourceID:    id,
		CorrelationID: by.correlationID,
		SourceIP:      by.sourceIP,
		Attributes:    attrs,
	})
}

// oneLine puts a text on one line: every run of spaces and line breaks
// becomes one space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// cutRunes cuts a text to at most n characters.
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}

// memoryText trims a text and checks its length. what names it in the
// refusal ("The note").
func memoryText(s string, limit int, what string, required bool) (string, error) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	switch {
	case n == 0 && required:
		return "", memErrf(http.StatusBadRequest, "%s must not be empty.", what)
	case n > limit:
		return "", memErrf(http.StatusBadRequest, "%s must be at most %d characters; it is %d.", what, limit, n)
	}
	return s, nil
}

// plateKey is a number plate as it is compared: upper case, letters
// and digits only. ok says whether 2 to 10 characters remain.
func plateKey(s string) (key string, ok bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	key = b.String()
	return key, len(key) >= 2 && len(key) <= 10
}

// ---- faces ---------------------------------------------------------------

// faceStatus is the state of local face recognition; "not installed"
// on a recorder without it.
func (a *API) faceStatus() defs.AIFaceStatus {
	if a.Faces == nil {
		return defs.AIFaceStatus{
			State:  defs.AIFaceNotInstalled,
			Detail: "Face recognition is not installed.",
		}
	}
	return a.Faces.FaceStatus()
}

// faceSimilarity is how alike two faces are: the dot product of their
// unit vectors. 0 when they are not the same length.
func faceSimilarity(x, y []float32) float64 {
	if len(x) == 0 || len(x) != len(y) {
		return 0
	}
	var sum float64
	for i := range x {
		sum += float64(x[i]) * float64(y[i])
	}
	return sum
}

// enrolledFaces counts the faces on file for the face model in use. 0
// means there is nobody to recognise, so there is no point in looking.
func (a *API) enrolledFaces(ctx context.Context) (int, error) {
	if a.Store == nil {
		return 0, nil
	}
	st := a.faceStatus()
	if st.State != defs.AIFaceReady || st.Model == "" {
		return 0, nil
	}
	list, err := a.Store.AIProfiles.FaceEmbeddings(ctx, st.Model)
	if err != nil {
		return 0, err
	}
	return len(list), nil
}

// matchFaces says who each found face is. It compares with every
// enrolled face of the current model; it never stores anything.
//
// A profile's similarity to a face is the best over that profile's
// pictures. The best profile is a sure match when it reaches
// faceMatchSure and beats the next profile by faceMatchLead; a possible
// one when it reaches faceMatchPossible; otherwise the face is unknown
// and carries no name. When two faces in one picture claim the same
// profile, the lower one is only possible: a person is in a picture once.
func (a *API) matchFaces(ctx context.Context, faces []FoundFace) ([]defs.EventFace, error) {
	out := make([]defs.EventFace, len(faces))
	for i := range faces {
		out[i] = defs.EventFace{Box: faces[i].Box, Match: defs.FaceMatchUnknown}
	}
	if len(faces) == 0 || a.Store == nil {
		return out, nil
	}
	st := a.faceStatus()
	if st.Model == "" {
		return out, nil
	}
	enrolled, err := a.Store.AIProfiles.FaceEmbeddings(ctx, st.Model)
	if err != nil {
		return nil, err
	}
	raw := make([]float64, len(faces))
	for i := range faces {
		best := map[string]float64{}
		names := map[string]string{}
		for _, e := range enrolled {
			sim := faceSimilarity(faces[i].Embedding, e.Embedding)
			if cur, ok := best[e.ProfileID]; !ok || sim > cur {
				best[e.ProfileID] = sim
			}
			names[e.ProfileID] = e.ProfileName
		}
		var topID string
		top, second := math.Inf(-1), math.Inf(-1)
		ids := make([]string, 0, len(best))
		for id := range best {
			ids = append(ids, id)
		}
		sort.Strings(ids) // the same answer every time on a tie
		for _, id := range ids {
			switch sim := best[id]; {
			case sim > top:
				second, top, topID = top, sim, id
			case sim > second:
				second = sim
			}
		}
		if topID == "" {
			continue
		}
		switch {
		case top >= faceMatchSure && top-second >= faceMatchLead:
			out[i].Match = defs.FaceMatchSure
		case top >= faceMatchPossible:
			out[i].Match = defs.FaceMatchPossible
		default:
			continue
		}
		raw[i] = top
		out[i].ProfileID, out[i].Name = topID, names[topID]
		out[i].Similarity = math.Round(math.Min(top, 1)*100) / 100
	}
	// One person, one sure face.
	bestOf := map[string]int{}
	for i := range out {
		if out[i].Match != defs.FaceMatchSure {
			continue
		}
		j, taken := bestOf[out[i].ProfileID]
		switch {
		case !taken:
			bestOf[out[i].ProfileID] = i
		case raw[i] > raw[j]:
			out[j].Match = defs.FaceMatchPossible
			bestOf[out[i].ProfileID] = i
		default:
			out[i].Match = defs.FaceMatchPossible
		}
	}
	return out, nil
}

// ---- standing instructions: when one is due ------------------------------

// instructionDue says whether a standing instruction may be carried
// out now: each_time always; hourly when it was never done or last
// done more than an hour ago; daily when never done or last done on an
// earlier calendar day in loc; once only when never done. The clock and
// the zone are the recorder's. The code keeps "once a day", not the
// model.
func instructionDue(in *store.AIInstruction, now time.Time, loc *time.Location) bool {
	if in == nil {
		return false
	}
	if loc == nil {
		loc = time.Local
	}
	done := in.LastDoneAt
	switch in.Repeat {
	case defs.AIRepeatEachTime:
		return true
	case defs.AIRepeatHourly:
		return done == nil || now.Sub(*done) > time.Hour
	case defs.AIRepeatDaily:
		if done == nil {
			return true
		}
		return done.In(loc).Format("2006-01-02") < now.In(loc).Format("2006-01-02")
	case defs.AIRepeatOnce:
		return done == nil
	}
	return false
}

// markInstructionDone records that a standing instruction was carried
// out, and writes the audit entry.
func (a *API) markInstructionDone(ctx context.Context, id string, at time.Time, eventID, note string, by defs.CaseActor) error {
	if a.Store == nil {
		return errMemoryUnavailable
	}
	in, err := a.Store.AIInstructions.Get(ctx, id)
	if err != nil {
		return memoryNotFound(err, defs.AIMemoryInstruction)
	}
	note = cutRunes(oneLine(note), aiInstructionNoteMax)
	if err := a.Store.AIInstructions.MarkDone(ctx, id, at, eventID, note); err != nil {
		return memoryNotFound(err, defs.AIMemoryInstruction)
	}
	kind := defs.AuditActorKindLocalUser
	if by.Kind == defs.CaseActorAI {
		kind = defs.AuditActorKindAI
	}
	a.auditMemory(memoryBy{actor: by, kind: kind, correlationID: eventID}, auditActionMemoryInstructionDone,
		defs.AIMemoryInstruction, id, in.Text, map[string]string{"event_id": eventID})
	return nil
}

// ---- lookups --------------------------------------------------------------

// memoryNotFound turns the store's "not found" into the sentence for
// one kind of thing; any other error is returned as it is.
func memoryNotFound(err error, kind string) error {
	if !errors.Is(err, store.ErrAIMemoryNotFound) {
		return err
	}
	what := map[string]string{
		defs.AIMemoryNote:        "note",
		defs.AIMemoryPerson:      "person",
		defs.AIMemoryVehicle:     "vehicle",
		defs.AIMemoryInstruction: "standing instruction",
		"profile":                "person or vehicle",
		"picture":                "picture",
	}[kind]
	return memErrf(http.StatusNotFound, "There is no %s with that id in the assistant's memory.", what)
}

// memoryCamera returns a camera's row and the name people know it by.
func (a *API) memoryCamera(ctx context.Context, id string) (*store.Camera, string, bool) {
	if id == "" || a.Store == nil {
		return nil, "", false
	}
	row, err := a.Store.Cameras.GetByID(ctx, id)
	if err != nil || row == nil {
		return nil, "", false
	}
	return row, cameraRowName(row), true
}

func cameraRowName(c *store.Camera) string {
	switch {
	case c.DisplayName != "":
		return c.DisplayName
	case c.Name != "":
		return c.Name
	}
	return c.ID
}

// memoryLocation is the recorder's time zone.
func (a *API) memoryLocation(ctx context.Context) *time.Location {
	return (&autoPipeline{api: a}).location(ctx)
}

// ---- notes ----------------------------------------------------------------

// memoryAddNote stores a note. id is the id to give it; empty makes
// one up. A note from a person counts against that scope's limit; the
// notes the assistant wrote itself are kept in bounds by
// memoryCapLearned, which the caller runs afterwards.
func (a *API) memoryAddNote(ctx context.Context, by memoryBy, id, text, cameraID, source string, extra map[string]string) (*store.AINote, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	text, err := memoryText(text, aiNoteMaxChars, "The note", true)
	if err != nil {
		return nil, err
	}
	if cameraID != "" {
		if _, _, ok := a.memoryCamera(ctx, cameraID); !ok {
			return nil, memErrf(http.StatusBadRequest, "There is no camera with that id.")
		}
	}
	if source == defs.AINoteByPerson {
		if err := a.memoryNoteRoom(ctx, cameraID); err != nil {
			return nil, err
		}
	}
	n := &store.AINote{ID: id, CameraID: cameraID, Text: text, Source: source, WrittenBy: by.writtenBy()}
	if err := a.Store.AINotes.Insert(ctx, n); err != nil {
		return nil, err
	}
	attrs := map[string]string{"camera": cameraID, "source": source}
	for k, v := range extra {
		attrs[k] = v
	}
	a.auditMemory(by, auditActionMemoryRemembered, defs.AIMemoryNote, n.ID, n.Text, attrs)
	return n, nil
}

// memoryNoteRoom refuses one more note from a person in a scope that is full.
func (a *API) memoryNoteRoom(ctx context.Context, cameraID string) error {
	have, err := a.Store.AINotes.ListScope(ctx, cameraID, defs.AINoteByPerson)
	if err != nil {
		return err
	}
	if len(have) >= aiNotesToldPerScope {
		where := "the whole site"
		if cameraID != "" {
			where = "this camera"
		}
		return memErrf(http.StatusConflict, "There are already %d notes about %s. Remove one first.", aiNotesToldPerScope, where)
	}
	return nil
}

// memoryUpdateNote changes a note's text, the camera it is about, or
// both. A nil field stays as it is.
func (a *API) memoryUpdateNote(ctx context.Context, by memoryBy, id string, text, cameraID *string) (*store.AINote, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	n, err := a.Store.AINotes.Get(ctx, id)
	if err != nil {
		return nil, memoryNotFound(err, defs.AIMemoryNote)
	}
	if text != nil {
		if n.Text, err = memoryText(*text, aiNoteMaxChars, "The note", true); err != nil {
			return nil, err
		}
	}
	if cameraID != nil && *cameraID != n.CameraID {
		if *cameraID != "" {
			if _, _, ok := a.memoryCamera(ctx, *cameraID); !ok {
				return nil, memErrf(http.StatusBadRequest, "There is no camera with that id.")
			}
		}
		if n.Source == defs.AINoteByPerson {
			if err := a.memoryNoteRoom(ctx, *cameraID); err != nil {
				return nil, err
			}
		}
		n.CameraID = *cameraID
	}
	if err := a.Store.AINotes.Update(ctx, n); err != nil {
		return nil, memoryNotFound(err, defs.AIMemoryNote)
	}
	a.auditMemory(by, auditActionMemoryUpdated, defs.AIMemoryNote, n.ID, n.Text, map[string]string{"camera": n.CameraID})
	return n, nil
}

func (a *API) memoryDeleteNote(ctx context.Context, by memoryBy, id string) error {
	if a.Store == nil {
		return errMemoryUnavailable
	}
	n, err := a.Store.AINotes.Get(ctx, id)
	if err != nil {
		return memoryNotFound(err, defs.AIMemoryNote)
	}
	if err := a.Store.AINotes.Delete(ctx, id); err != nil {
		return memoryNotFound(err, defs.AIMemoryNote)
	}
	a.auditMemory(by, auditActionMemoryForgotten, defs.AIMemoryNote, id, n.Text, map[string]string{"camera": n.CameraID})
	return nil
}

// ---- profiles -------------------------------------------------------------

// memoryProfileIn is a new person or vehicle.
type memoryProfileIn struct {
	Kind, Name, Description, Notes, OwnerID, Plate string
}

// memoryProfilePatch changes a profile; a nil field stays as it is.
type memoryProfilePatch struct {
	Name, Description, Notes, OwnerID, Plate *string
}

// memoryCheckProfile checks a profile as it is about to be stored, and
// fills in its plate key.
func (a *API) memoryCheckProfile(ctx context.Context, p *store.AIProfile) error {
	var err error
	if p.Name, err = memoryText(oneLine(p.Name), aiProfileNameMax, "The name", true); err != nil {
		return err
	}
	if p.Description, err = memoryText(p.Description, aiProfileDescMax, "The description", false); err != nil {
		return err
	}
	if p.Notes, err = memoryText(p.Notes, aiProfileNotesMax, "The notes", false); err != nil {
		return err
	}
	p.Plate = strings.TrimSpace(p.Plate)
	p.PlateKey = ""
	if p.Kind == defs.AIMemoryPerson {
		if p.OwnerID != "" {
			return memErrf(http.StatusBadRequest, "Only a vehicle belongs to a person.")
		}
		if p.Plate != "" {
			return memErrf(http.StatusBadRequest, "Only a vehicle has a plate.")
		}
		return nil
	}
	if p.OwnerID != "" {
		owner, err := a.Store.AIProfiles.Get(ctx, p.OwnerID)
		if err != nil || owner.Kind != defs.AIMemoryPerson {
			return memErrf(http.StatusBadRequest, "The owner of a vehicle must be a person in the assistant's memory.")
		}
	}
	if p.Plate != "" {
		key, ok := plateKey(p.Plate)
		if !ok {
			return memErrf(http.StatusBadRequest, "That is not a plate: 2 to 10 letters and digits are needed.")
		}
		p.PlateKey = key
	}
	return nil
}

func memoryProfileExists(p *store.AIProfile) error {
	return memErrf(http.StatusConflict, "A %s named %q is already in the assistant's memory.", p.Kind, p.Name)
}

// memoryAddProfile stores a new person or vehicle. id is the id to
// give it; empty makes one up.
func (a *API) memoryAddProfile(ctx context.Context, by memoryBy, id string, in memoryProfileIn) (*store.AIProfile, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	if in.Kind != defs.AIMemoryPerson && in.Kind != defs.AIMemoryVehicle {
		return nil, memErrf(http.StatusBadRequest, "The kind must be person or vehicle.")
	}
	p := &store.AIProfile{
		ID: id, Kind: in.Kind, Name: in.Name, Description: in.Description, Notes: in.Notes,
		OwnerID: in.OwnerID, Plate: in.Plate, WrittenBy: by.writtenBy(),
	}
	if err := a.memoryCheckProfile(ctx, p); err != nil {
		return nil, err
	}
	have, err := a.Store.AIProfiles.List(ctx, in.Kind)
	if err != nil {
		return nil, err
	}
	if len(have) >= aiProfilesPerKind {
		what := "people"
		if in.Kind == defs.AIMemoryVehicle {
			what = "vehicles"
		}
		return nil, memErrf(http.StatusConflict, "There are already %d %s in the assistant's memory. Remove one first.", aiProfilesPerKind, what)
	}
	if err := a.Store.AIProfiles.Insert(ctx, p); err != nil {
		if errors.Is(err, store.ErrAIProfileExists) {
			return nil, memoryProfileExists(p)
		}
		return nil, err
	}
	a.auditMemory(by, auditActionMemoryRemembered, p.Kind, p.ID, p.Name, nil)
	return p, nil
}

func (a *API) memoryUpdateProfile(ctx context.Context, by memoryBy, id string, patch memoryProfilePatch) (*store.AIProfile, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	p, err := a.Store.AIProfiles.Get(ctx, id)
	if err != nil {
		return nil, memoryNotFound(err, "profile")
	}
	for _, f := range []struct {
		from *string
		to   *string
	}{
		{patch.Name, &p.Name}, {patch.Description, &p.Description}, {patch.Notes, &p.Notes},
		{patch.OwnerID, &p.OwnerID}, {patch.Plate, &p.Plate},
	} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
	if p.OwnerID == p.ID {
		return nil, memErrf(http.StatusBadRequest, "The owner of a vehicle must be a person in the assistant's memory.")
	}
	if err := a.memoryCheckProfile(ctx, p); err != nil {
		return nil, err
	}
	if err := a.Store.AIProfiles.Update(ctx, p); err != nil {
		if errors.Is(err, store.ErrAIProfileExists) {
			return nil, memoryProfileExists(p)
		}
		return nil, memoryNotFound(err, "profile")
	}
	a.auditMemory(by, auditActionMemoryUpdated, p.Kind, p.ID, p.Name, nil)
	return p, nil
}

// memoryDeleteProfile removes a person or vehicle, its pictures (the
// rows, then the files) and every standing instruction that names it.
// It returns the ids of those instructions.
func (a *API) memoryDeleteProfile(ctx context.Context, by memoryBy, id string) (*store.AIProfile, []string, error) {
	if a.Store == nil {
		return nil, nil, errMemoryUnavailable
	}
	p, err := a.Store.AIProfiles.Get(ctx, id)
	if err != nil {
		return nil, nil, memoryNotFound(err, "profile")
	}
	gone := map[string]string{}
	if list, lerr := a.Store.AIInstructions.List(ctx); lerr == nil {
		for _, in := range list {
			gone[in.ID] = in.Text
		}
	}
	paths, instructions, err := a.Store.AIProfiles.Delete(ctx, id)
	if err != nil {
		return nil, nil, memoryNotFound(err, "profile")
	}
	for _, path := range paths {
		a.memoryRemoveFile(path)
	}
	a.memoryRemoveFolder(id)
	a.auditMemory(by, auditActionMemoryForgotten, p.Kind, p.ID, p.Name, map[string]string{
		"pictures": fmt.Sprint(len(paths)), "instructions": fmt.Sprint(len(instructions)),
	})
	for _, inID := range instructions {
		a.auditMemory(by, auditActionMemoryForgotten, defs.AIMemoryInstruction, inID, gone[inID],
			map[string]string{"with": p.Kind + ":" + p.ID})
	}
	if instructions == nil {
		instructions = []string{}
	}
	return p, instructions, nil
}

// ---- standing instructions -------------------------------------------------

// memoryInstructionIn is a new standing instruction.
type memoryInstructionIn struct {
	Text, Repeat          string
	ProfileIDs, CameraIDs []string
}

// memoryInstructionPatch changes one; a nil field stays as it is.
type memoryInstructionPatch struct {
	Text, Repeat          *string
	ProfileIDs, CameraIDs *[]string
	ClearDone             bool
}

func validRepeat(s string) bool {
	switch s {
	case defs.AIRepeatEachTime, defs.AIRepeatHourly, defs.AIRepeatDaily, defs.AIRepeatOnce:
		return true
	}
	return false
}

// uniqueIDs drops empty and repeated ids, keeping the order.
func uniqueIDs(list []string) []string {
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, id := range list {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// memoryCheckInstruction checks a standing instruction before it is
// stored, and tidies its text and its lists.
//
// keepCameras are camera ids the instruction already had: a camera that
// was removed stays in a stored instruction and simply never matches,
// so such an id is not looked up again when the instruction is edited.
func (a *API) memoryCheckInstruction(ctx context.Context, in *store.AIInstruction, keepCameras ...string) error {
	var err error
	if in.Text, err = memoryText(in.Text, aiInstructionMaxChars, "The instruction", true); err != nil {
		return err
	}
	if !validRepeat(in.Repeat) {
		return memErrf(http.StatusBadRequest, "How often must be one of each_time, hourly, daily or once.")
	}
	in.ProfileIDs, in.CameraIDs = uniqueIDs(in.ProfileIDs), uniqueIDs(in.CameraIDs)
	for _, id := range in.ProfileIDs {
		if _, err := a.Store.AIProfiles.Get(ctx, id); err != nil {
			if errors.Is(err, store.ErrAIMemoryNotFound) {
				return memErrf(http.StatusBadRequest, "A person or vehicle the instruction names is not in the assistant's memory.")
			}
			return err
		}
	}
	for _, id := range in.CameraIDs {
		if slices.Contains(keepCameras, id) {
			continue
		}
		if _, _, ok := a.memoryCamera(ctx, id); !ok {
			return memErrf(http.StatusBadRequest, "A camera the instruction names does not exist.")
		}
	}
	return nil
}

// memoryAddInstruction stores a new standing instruction. id is the id
// to give it; empty makes one up.
func (a *API) memoryAddInstruction(ctx context.Context, by memoryBy, id string, in memoryInstructionIn) (*store.AIInstruction, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	row := &store.AIInstruction{
		ID: id, Text: in.Text, Repeat: in.Repeat, ProfileIDs: in.ProfileIDs, CameraIDs: in.CameraIDs,
		WrittenBy: by.writtenBy(),
	}
	if err := a.memoryCheckInstruction(ctx, row); err != nil {
		return nil, err
	}
	have, err := a.Store.AIInstructions.List(ctx)
	if err != nil {
		return nil, err
	}
	if len(have) >= aiInstructionsMax {
		return nil, memErrf(http.StatusConflict, "There are already %d standing instructions. Remove one first.", aiInstructionsMax)
	}
	if row.ID == "" {
		row.ID = uuid.NewString()
	}
	if err := a.Store.AIInstructions.Insert(ctx, row); err != nil {
		return nil, err
	}
	a.auditMemory(by, auditActionMemoryRemembered, defs.AIMemoryInstruction, row.ID, row.Text, map[string]string{"repeat": row.Repeat})
	return row, nil
}

// memoryUpdateInstruction changes a standing instruction. Changing its
// text, how often or who and where it is about does not make it due
// again; ClearDone does.
func (a *API) memoryUpdateInstruction(ctx context.Context, by memoryBy, id string, patch memoryInstructionPatch) (*store.AIInstruction, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	row, err := a.Store.AIInstructions.Get(ctx, id)
	if err != nil {
		return nil, memoryNotFound(err, defs.AIMemoryInstruction)
	}
	changed := false
	hadCameras := row.CameraIDs
	if patch.Text != nil {
		row.Text, changed = *patch.Text, true
	}
	if patch.Repeat != nil {
		row.Repeat, changed = *patch.Repeat, true
	}
	if patch.ProfileIDs != nil {
		row.ProfileIDs, changed = *patch.ProfileIDs, true
	}
	if patch.CameraIDs != nil {
		row.CameraIDs, changed = *patch.CameraIDs, true
	}
	if changed {
		if err := a.memoryCheckInstruction(ctx, row, hadCameras...); err != nil {
			return nil, err
		}
		if err := a.Store.AIInstructions.Update(ctx, row); err != nil {
			return nil, memoryNotFound(err, defs.AIMemoryInstruction)
		}
	}
	extra := map[string]string{"repeat": row.Repeat}
	if patch.ClearDone {
		if err := a.Store.AIInstructions.ClearDone(ctx, id); err != nil {
			return nil, memoryNotFound(err, defs.AIMemoryInstruction)
		}
		row.LastDoneAt, row.LastEventID, row.LastNote = nil, "", ""
		extra["due_again"] = "true"
	}
	a.auditMemory(by, auditActionMemoryUpdated, defs.AIMemoryInstruction, row.ID, row.Text, extra)
	return row, nil
}

func (a *API) memoryDeleteInstruction(ctx context.Context, by memoryBy, id string) error {
	if a.Store == nil {
		return errMemoryUnavailable
	}
	row, err := a.Store.AIInstructions.Get(ctx, id)
	if err != nil {
		return memoryNotFound(err, defs.AIMemoryInstruction)
	}
	if err := a.Store.AIInstructions.Delete(ctx, id); err != nil {
		return memoryNotFound(err, defs.AIMemoryInstruction)
	}
	a.auditMemory(by, auditActionMemoryForgotten, defs.AIMemoryInstruction, id, row.Text, nil)
	return nil
}

// ---- as the wire shows it --------------------------------------------------

func memoryActorOf(writtenBy string) defs.CaseActor {
	var actor defs.CaseActor
	_ = json.Unmarshal([]byte(writtenBy), &actor)
	return actor
}

func memoryNoteOut(n *store.AINote) defs.AINote {
	return defs.AINote{
		ID: n.ID, CameraID: n.CameraID, Text: n.Text, Source: n.Source,
		WrittenBy: memoryActorOf(n.WrittenBy), CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt,
	}
}

// memoryPictureOut is a picture as the wire shows it: never its file
// path and never its embedding.
func memoryPictureOut(p *store.AIProfilePicture) defs.AIProfilePicture {
	return defs.AIProfilePicture{
		ID: p.ID, ProfileID: p.ProfileID, Width: p.Width, Height: p.Height,
		Source: p.Source, EventID: p.EventID, Face: p.FaceState, CreatedAt: p.CreatedAt,
	}
}

// memoryProfileOut is a profile with its pictures. names gives the
// name of every profile, for the owner of a vehicle.
func memoryProfileOut(p *store.AIProfile, pictures []*store.AIProfilePicture, names map[string]string) defs.AIProfile {
	out := defs.AIProfile{
		ID: p.ID, Kind: p.Kind, Name: p.Name, Description: p.Description, Notes: p.Notes,
		OwnerID: p.OwnerID, OwnerName: names[p.OwnerID], Plate: p.Plate,
		Pictures:  []defs.AIProfilePicture{},
		WrittenBy: memoryActorOf(p.WrittenBy), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	for _, pic := range pictures {
		if pic.ProfileID != p.ID {
			continue
		}
		out.Pictures = append(out.Pictures, memoryPictureOut(pic))
		if pic.FaceState == defs.AIPictureFaceOK {
			out.Faces++
		}
	}
	return out
}

// memoryProfileWire loads what memoryProfileOut needs for one profile.
func (a *API) memoryProfileWire(ctx context.Context, p *store.AIProfile) (defs.AIProfile, error) {
	pictures, err := a.Store.AIProfiles.Pictures(ctx, p.ID)
	if err != nil {
		return defs.AIProfile{}, err
	}
	names := map[string]string{}
	if p.OwnerID != "" {
		if owner, err := a.Store.AIProfiles.Get(ctx, p.OwnerID); err == nil {
			names[owner.ID] = owner.Name
		}
	}
	return memoryProfileOut(p, pictures, names), nil
}

func memoryInstructionOut(in *store.AIInstruction, now time.Time, loc *time.Location) defs.AIInstruction {
	out := defs.AIInstruction{
		ID: in.ID, Text: in.Text, Repeat: in.Repeat,
		ProfileIDs: in.ProfileIDs, CameraIDs: in.CameraIDs,
		LastDoneAt: in.LastDoneAt, LastEventID: in.LastEventID, LastNote: in.LastNote,
		Due:       instructionDue(in, now, loc),
		WrittenBy: memoryActorOf(in.WrittenBy), CreatedAt: in.CreatedAt, UpdatedAt: in.UpdatedAt,
	}
	if out.ProfileIDs == nil {
		out.ProfileIDs = []string{}
	}
	if out.CameraIDs == nil {
		out.CameraIDs = []string{}
	}
	return out
}

// memoryAll is everything the assistant remembers, as GET
// /v1/ai/memory answers it.
func (a *API) memoryAll(ctx context.Context) (*defs.AIMemory, error) {
	if a.Store == nil {
		return nil, errMemoryUnavailable
	}
	out := &defs.AIMemory{
		Notes: []defs.AINote{}, People: []defs.AIProfile{}, Vehicles: []defs.AIProfile{},
		Instructions: []defs.AIInstruction{}, Face: a.faceStatus(),
	}
	notes, err := a.Store.AINotes.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range notes {
		out.Notes = append(out.Notes, memoryNoteOut(n))
	}
	profiles, err := a.Store.AIProfiles.List(ctx, "")
	if err != nil {
		return nil, err
	}
	pictures, err := a.Store.AIProfiles.AllPictures(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, p := range profiles {
		names[p.ID] = p.Name
	}
	for _, p := range profiles {
		row := memoryProfileOut(p, pictures, names)
		if p.Kind == defs.AIMemoryVehicle {
			out.Vehicles = append(out.Vehicles, row)
		} else {
			out.People = append(out.People, row)
		}
	}
	instructions, err := a.Store.AIInstructions.List(ctx)
	if err != nil {
		return nil, err
	}
	now, loc := time.Now(), a.memoryLocation(ctx)
	for _, in := range instructions {
		out.Instructions = append(out.Instructions, memoryInstructionOut(in, now, loc))
	}
	return out, nil
}
