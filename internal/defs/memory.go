package defs

import "time"

// The kinds of thing the assistant remembers.
const (
	AIMemoryNote        = "note"
	AIMemoryPerson      = "person"
	AIMemoryVehicle     = "vehicle"
	AIMemoryInstruction = "instruction"
)

// Where a note comes from: a person wrote or told it, or the assistant
// learned it from watching.
const (
	AINoteByPerson    = "person"
	AINoteByAssistant = "assistant"
)

// How often a standing instruction may be carried out.
const (
	AIRepeatEachTime = "each_time"
	AIRepeatHourly   = "hourly"
	AIRepeatDaily    = "daily"
	AIRepeatOnce     = "once"
)

// The states of local face recognition (AIFaceStatus.State).
const (
	AIFaceReady        = "ready"
	AIFaceNotInstalled = "not_installed"
	AIFaceDetectionOff = "detection_off"
	AIFaceStarting     = "starting"
	AIFaceError        = "error"
)

// What face recognition made of a profile picture (AIProfilePicture.Face).
const (
	AIPictureFaceOK      = "ok"
	AIPictureFaceNone    = "no_face"
	AIPictureFacePending = "pending"
)

// AINote is one thing the assistant keeps in mind about the site or
// about one camera.
type AINote struct {
	ID        string    `json:"id"`
	CameraID  string    `json:"camera_id"` // "" = the whole site
	Text      string    `json:"text"`
	Source    string    `json:"source"` // person | assistant
	WrittenBy CaseActor `json:"written_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AIProfilePicture is one picture of a person or vehicle profile. The
// picture itself is served by GET /v1/ai/memory/pictures/{id}. A face's
// embedding is never on the wire.
type AIProfilePicture struct {
	ID        string    `json:"id"`
	ProfileID string    `json:"profile_id"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Source    string    `json:"source"` // upload | event | footage
	EventID   string    `json:"event_id,omitempty"`
	Face      string    `json:"face"` // "" (a vehicle) | ok | no_face | pending
	CreatedAt time.Time `json:"created_at"`
}

// How far a profile is trusted (AIProfile.Trust). What the assistant
// makes by itself is suggested; a profile a person made or confirmed is
// confirmed, and only that gives anyone standing.
const (
	AITrustSuggested = "suggested"
	AITrustConfirmed = "confirmed"
)

// AIProfile is a person or a vehicle the assistant knows: one the owner
// put there or confirmed, or one the assistant made by itself.
type AIProfile struct {
	ID          string             `json:"id"`
	Kind        string             `json:"kind"` // person | vehicle
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Notes       string             `json:"notes"`
	OwnerID     string             `json:"owner_id,omitempty"` // a vehicle's person
	OwnerName   string             `json:"owner_name,omitempty"`
	Plate       string             `json:"plate,omitempty"` // as the owner wrote it
	Pictures    []AIProfilePicture `json:"pictures"`        // never null
	Faces       int                `json:"faces"`           // pictures whose face is on file
	WrittenBy   CaseActor          `json:"written_by"`
	CreatedAt   time.Time          `json:"created_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
	Trust       string             `json:"trust"`      // suggested | confirmed
	SeenCount   int                `json:"seen_count"` // sightings the assistant counted
	SeenDays    int                `json:"seen_days"`  // on how many different days
	FirstSeenAt *time.Time         `json:"first_seen_at,omitempty"`
	LastSeenAt  *time.Time         `json:"last_seen_at,omitempty"`
	// LastSeenCameraID is the camera of the latest sighting.
	LastSeenCameraID string `json:"last_seen_camera_id,omitempty"`
}

// AIInstruction is something the owner told the assistant to do whenever
// it applies ("welcome Makayla home").
type AIInstruction struct {
	ID          string     `json:"id"`
	Text        string     `json:"text"`
	Repeat      string     `json:"repeat"`      // each_time | hourly | daily | once
	ProfileIDs  []string   `json:"profile_ids"` // never null
	CameraIDs   []string   `json:"camera_ids"`  // never null; empty = every camera
	LastDoneAt  *time.Time `json:"last_done_at,omitempty"`
	LastEventID string     `json:"last_event_id,omitempty"`
	LastNote    string     `json:"last_note,omitempty"`
	Due         bool       `json:"due"` // it may be carried out the next time it applies
	WrittenBy   CaseActor  `json:"written_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// AIFaceStatus says whether local face recognition is working.
type AIFaceStatus struct {
	State  string `json:"state"`            // ready | not_installed | detection_off | starting | error
	Detail string `json:"detail,omitempty"` // a plain sentence
	Model  string `json:"model,omitempty"`
}

// AIMemory is the answer of GET /v1/ai/memory: everything the assistant
// remembers. No list is ever null. People and Vehicles hold the
// suggested and the confirmed profiles alike.
type AIMemory struct {
	Notes        []AINote        `json:"notes"`
	People       []AIProfile     `json:"people"`
	Vehicles     []AIProfile     `json:"vehicles"`
	Instructions []AIInstruction `json:"instructions"`
	Face         AIFaceStatus    `json:"face"`
}

// AIProfileDeleted is the answer of DELETE /v1/ai/memory/profiles/{id}:
// the standing instructions that named the profile and went with it.
type AIProfileDeleted struct {
	DeletedInstructions []string `json:"deleted_instructions"` // never null
}
