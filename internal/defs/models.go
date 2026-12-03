package defs

import "time"

// ModelKind says what a model library entry is.
type ModelKind string

// Kinds of model library entries.
const (
	ModelKindRuntime  ModelKind = "runtime"
	ModelKindDetector ModelKind = "detector"
	ModelKindVoice    ModelKind = "voice"
	ModelKindFace     ModelKind = "face"
	ModelKindSpeech   ModelKind = "speech"
)

// ModelState says where a model library entry stands on this recorder.
type ModelState string

// States of a model library entry.
const (
	ModelStateAvailable  ModelState = "available"
	ModelStateInstalling ModelState = "installing"
	ModelStateInstalled  ModelState = "installed"
	ModelStateFailed     ModelState = "failed"
)

// What uses a model.
const (
	ModelUserLocalDetection  = "local_detection"
	ModelUserSpeak           = "speak"
	ModelUserFaceRecognition = "face_recognition"
	ModelUserConversation    = "doorbell_conversation"
)

// Model is one entry of the model library.
type Model struct {
	ID      string    `json:"id"`
	Kind    ModelKind `json:"kind"`
	Name    string    `json:"name"`
	Summary string    `json:"summary"`
	Version string    `json:"version"`
	// SizeBytes is the size of the download; of all of them together
	// when the entry has more than one file.
	SizeBytes int64  `json:"size_bytes"`
	Source    string `json:"source"`
	License   string `json:"license"`
	// SHA256 is the checksum of the download (of the first, when the
	// entry has more than one file); "" when there is no build for
	// this recorder's processor.
	SHA256 string `json:"sha256"`
	// Supported is false when there is no build for this recorder's
	// processor.
	Supported bool       `json:"supported"`
	State     ModelState `json:"state"`
	// DoneBytes and TotalBytes are set while installing.
	DoneBytes  int64 `json:"done_bytes,omitempty"`
	TotalBytes int64 `json:"total_bytes,omitempty"`
	// Error is set when the last install failed.
	Error       string     `json:"error,omitempty"`
	InstalledAt *time.Time `json:"installed_at,omitempty"`
	// UsedBy holds ModelUser* values; never null.
	UsedBy []string `json:"used_by"`
}

// ModelList is the reply of GET /v1/models.
type ModelList struct {
	Items []Model `json:"items"`
}
