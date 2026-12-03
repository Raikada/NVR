package defs

import "time"

// CaseState says where a case stands. An open case holds the footage
// its items use; closing it releases the holds and keeps the folder.
type CaseState string

const (
	CaseStateOpen   CaseState = "open"
	CaseStateClosed CaseState = "closed"
)

// CaseActorKind says who did something to a case: a person, or the
// AI assistant acting for one.
type CaseActorKind string

const (
	CaseActorUser CaseActorKind = "user"
	CaseActorAI   CaseActorKind = "ai"
)

// CaseActor is who opened a case or added an item. For the AI, ID is
// the task and model ("copilot:claude-opus-5-5") and OnBehalfOf names
// the user who asked.
type CaseActor struct {
	Kind       CaseActorKind `json:"kind"`
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	OnBehalfOf string        `json:"on_behalf_of,omitempty"`
}

// CaseItemKind is what an item in a case folder is.
type CaseItemKind string

const (
	CaseItemClip          CaseItemKind = "clip"
	CaseItemSnapshot      CaseItemKind = "snapshot"
	CaseItemFrameSequence CaseItemKind = "frame_sequence"
	CaseItemEvent         CaseItemKind = "event"
	CaseItemAuditExcerpt  CaseItemKind = "audit_excerpt"
	CaseItemNote          CaseItemKind = "note"
)

// CaseCrop is a region of a frame, in pixels of the recording.
type CaseCrop struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// CaseAuditQuery is the search an audit excerpt was taken with.
type CaseAuditQuery struct {
	From    *time.Time `json:"from,omitempty"`
	To      *time.Time `json:"to,omitempty"`
	Action  string     `json:"action,omitempty"`
	Actor   string     `json:"actor,omitempty"`
	IP      string     `json:"ip,omitempty"`
	Outcome string     `json:"outcome,omitempty"`
}

// CaseItem is one piece of evidence in a case folder.
//
// Which fields are set depends on Kind:
//
//	clip            CameraID, From, To
//	snapshot        CameraID, From (the instant; To equals From), Crop optional
//	frame_sequence  CameraID, From, To, EverySeconds
//	event           Event (a copy taken when it was added, so it outlives
//	                event retention), CameraID and From from that event
//	audit_excerpt   AuditQuery and AuditEntries (the entries as they
//	                were when the excerpt was taken, at most 200)
//	note            Text
//
// Clip, snapshot and frame-sequence items hold the recording segments
// they use for as long as their case is open. HeldBytes is the size
// of those segments now; HasFootage is false once none are left.
type CaseItem struct {
	ID       string       `json:"id"`
	CaseID   string       `json:"case_id"`
	Kind     CaseItemKind `json:"kind"`
	Position int          `json:"position"`
	Caption  string       `json:"caption"`

	CameraID string     `json:"camera_id,omitempty"`
	From     *time.Time `json:"from,omitempty"`
	To       *time.Time `json:"to,omitempty"`
	// EverySeconds is the spacing of a frame sequence.
	EverySeconds float64   `json:"every_seconds,omitempty"`
	Crop         *CaseCrop `json:"crop,omitempty"`

	Event        *Event          `json:"event,omitempty"`
	AuditQuery   *CaseAuditQuery `json:"audit_query,omitempty"`
	AuditEntries []AuditLogEntry `json:"audit_entries,omitempty"`
	Text         string          `json:"text,omitempty"`

	HeldBytes  int64 `json:"held_bytes"`
	HasFootage bool  `json:"has_footage"`

	AddedBy   CaseActor `json:"added_by"`
	CreatedAt time.Time `json:"created_at"`
}

// CaseItemCreate is the body of POST /v1/cases/{id}/items. Set the
// fields the kind needs (see CaseItem); EventID names the event for an
// event item.
type CaseItemCreate struct {
	Kind         CaseItemKind    `json:"kind"`
	Caption      string          `json:"caption,omitempty"`
	CameraID     string          `json:"camera_id,omitempty"`
	From         *time.Time      `json:"from,omitempty"`
	To           *time.Time      `json:"to,omitempty"`
	EverySeconds float64         `json:"every_seconds,omitempty"`
	Crop         *CaseCrop       `json:"crop,omitempty"`
	EventID      string          `json:"event_id,omitempty"`
	AuditQuery   *CaseAuditQuery `json:"audit_query,omitempty"`
	Text         string          `json:"text,omitempty"`
}

// CaseItemUpdate is the body of PATCH /v1/cases/{id}/items/{item}.
// For a note, Text replaces its text.
type CaseItemUpdate struct {
	Caption *string `json:"caption,omitempty"`
	Text    *string `json:"text,omitempty"`
}

// CaseItemOrder is the body of PUT /v1/cases/{id}/items/order: every
// item id of the case, in the order wanted.
type CaseItemOrder struct {
	IDs []string `json:"ids"`
}

// Case groups evidence about one incident across cameras: clips,
// snapshots, frame sequences, events, audit excerpts and notes, with
// a summary and the assistant conversation that built it.
type Case struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	State CaseState `json:"state"`
	// Summary is the written account of what happened. SummaryBy is
	// who last wrote it; absent while it is empty.
	Summary   string     `json:"summary"`
	SummaryBy *CaseActor `json:"summary_by,omitempty"`
	// WindowStart and WindowEnd bound the time the case is about. The
	// player opens on it. Absent until set or until an item gives one.
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	// CameraIDs are the cameras its items use, in first-use order.
	CameraIDs []string `json:"camera_ids"`
	ItemCount int      `json:"item_count"`
	// HeldBytes is how much footage the case keeps from being
	// removed. Zero when the case is closed.
	HeldBytes int64      `json:"held_bytes"`
	OpenedBy  CaseActor  `json:"opened_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`

	// Origin is "auto" for a case auto investigations opened.
	Origin CaseOrigin `json:"origin"`
	// Review is where a person's review of an auto case stands;
	// empty for a case a person opened.
	Review     CaseReview `json:"review,omitempty"`
	ReviewedBy *CaseActor `json:"reviewed_by,omitempty"`
	ReviewedAt *time.Time `json:"reviewed_at,omitempty"`
	// Score (0 to 100) and Category are the triage result that
	// opened an auto case; the highest when incidents were merged.
	Score    int    `json:"score,omitempty"`
	Category string `json:"category,omitempty"`
}

// CaseOrigin says who opened a case: a person, or auto investigations.
type CaseOrigin string

const (
	CaseOriginUser CaseOrigin = "user"
	CaseOriginAuto CaseOrigin = "auto"
)

// CaseReview is where the review of an auto case stands. A case that
// needs review is open and holds its footage. Confirming keeps it as
// an ordinary open case. Dismissing closes it and releases its holds.
// Expired means nobody reviewed it within the hold period, so the
// recorder closed it.
type CaseReview string

const (
	CaseReviewNeeded    CaseReview = "needs_review"
	CaseReviewConfirmed CaseReview = "confirmed"
	CaseReviewDismissed CaseReview = "dismissed"
	CaseReviewExpired   CaseReview = "expired"
)

// CaseReviewDecision is the body of POST /v1/cases/{id}/review.
type CaseReviewDecision struct {
	Decision string `json:"decision"` // confirm | dismiss
}

// CaseList is the reply of GET /v1/cases, newest first.
type CaseList struct {
	Items []Case `json:"items"`
}

// CaseDetail is the reply of GET /v1/cases/{id}: the case, its folder
// in order, and its latest export if it has one.
type CaseDetail struct {
	Case
	Items  []CaseItem  `json:"items"`
	Export *CaseExport `json:"export,omitempty"`
}

// CaseCreate is the body of POST /v1/cases. EventID starts the case
// from an event: the event becomes its first item and the window is
// set around it.
type CaseCreate struct {
	Title       string     `json:"title"`
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	EventID     string     `json:"event_id,omitempty"`
}

// CaseUpdate is the body of PATCH /v1/cases/{id}. State closes or
// reopens the case.
type CaseUpdate struct {
	Title       *string    `json:"title,omitempty"`
	Summary     *string    `json:"summary,omitempty"`
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	State       *CaseState `json:"state,omitempty"`
}

// CaseExportState says how far a case download has got.
type CaseExportState string

const (
	CaseExportBuilding CaseExportState = "building"
	CaseExportReady    CaseExportState = "ready"
	CaseExportFailed   CaseExportState = "failed"
)

// CaseExport is one build of a case's ZIP. Progress runs from 0 to 1
// and Stage says what is being written. SHA256 is of the whole file.
// Skipped lists items that could not be included and why (their
// footage is gone, say); the ZIP's manifest says the same.
type CaseExport struct {
	ID          string          `json:"id"`
	CaseID      string          `json:"case_id"`
	State       CaseExportState `json:"state"`
	Progress    float64         `json:"progress"`
	Stage       string          `json:"stage,omitempty"`
	SizeBytes   int64           `json:"size_bytes,omitempty"`
	SHA256      string          `json:"sha256,omitempty"`
	Error       string          `json:"error,omitempty"`
	Skipped     []string        `json:"skipped,omitempty"`
	RequestedBy string          `json:"requested_by"`
	CreatedAt   time.Time       `json:"created_at"`
	ReadyAt     *time.Time      `json:"ready_at,omitempty"`
}

// CaseMessage is one turn of the assistant conversation kept with a
// case. Parts is the turn as the client shows it: text and tool
// chips, in order. It is not what was sent to the model.
type CaseMessage struct {
	ID        string            `json:"id"`
	Role      string            `json:"role"` // user | assistant
	Author    string            `json:"author,omitempty"`
	Parts     []CaseMessagePart `json:"parts"`
	Ended     string            `json:"ended,omitempty"`
	Error     string            `json:"error,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// CaseMessagePart is a run of text, one tool call (without its
// thumbnails) or a note. A part has exactly one of Text, Tool, Note.
// A kept conversation read back (AIChatMessage.Parts) uses it too:
// there a tool call carries the ids of its stored pictures.
type CaseMessagePart struct {
	Text string      `json:"text,omitempty"`
	Tool *AIChatTool `json:"tool,omitempty"`
	// Note is a line from the recorder shown between the parts of an
	// answer (older parts of the conversation were summarised).
	Note string `json:"note,omitempty"`
}

// CaseMessageList is the reply of GET /v1/cases/{id}/messages, oldest
// first.
type CaseMessageList struct {
	Items []CaseMessage `json:"items"`
}

// CaseManifest is manifest.json in a case ZIP.
type CaseManifest struct {
	Case            Case               `json:"case"`
	RecorderID      string             `json:"recorder_id,omitempty"`
	RecorderVersion string             `json:"recorder_version"`
	TimeZone        string             `json:"time_zone"`
	ExportedAt      time.Time          `json:"exported_at"`
	ExportedBy      string             `json:"exported_by"`
	Items           []CaseManifestItem `json:"items"`
	Files           []CaseManifestFile `json:"files"`
}

// CaseManifestItem is one folder item and the files written for it.
type CaseManifestItem struct {
	Item    CaseItem `json:"item"`
	Camera  string   `json:"camera,omitempty"`
	Files   []string `json:"files"`
	Skipped string   `json:"skipped,omitempty"`
}

// CaseManifestFile is one file in the ZIP other than the manifest.
type CaseManifestFile struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}
