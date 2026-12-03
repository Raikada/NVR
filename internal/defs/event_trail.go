package defs

import "time"

// Who a step of an event's trail is by.
const (
	EventByCamera         = "camera"
	EventByLocalDetection = "local_detection"
	EventByAssistant      = "assistant"
	EventByUser           = "user"
	EventByRecorder       = "recorder"
)

// What the assistant was doing when it judged an event.
const (
	EventTaskNotification = "notification"
	EventTaskTriage       = "triage"
)

// EventStep is one entry of an event's trail: who said what about it, and when.
type EventStep struct {
	At time.Time `json:"at"` // the recorder's clock
	By string    `json:"by"` // camera | local_detection | assistant | user | recorder
	// Source is, for a camera, the channel it reported on ("amcrest", "onvif").
	Source string `json:"source,omitempty"`
	// Said is the event type the reporter gave ("motion", "person"); for the
	// assistant it is the task: "notification" or "triage".
	Said string `json:"said"`
	// Label, Score, TrackID and Box are local detection's: the model's word,
	// its score 0..1, the track, and the box as fractions of the picture.
	Label   string      `json:"label,omitempty"`
	Score   float64     `json:"score,omitempty"`
	TrackID string      `json:"track_id,omitempty"`
	Box     *[4]float64 `json:"box,omitempty"`
	// Model is the detector's id (local detection) or the model's id (assistant).
	Model string `json:"model,omitempty"`
	// Title, Text and Urgency are the assistant's: Text is what it said in a
	// sentence or two, Urgency low | normal | high.
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Urgency string `json:"urgency,omitempty"`
	// Count is how many reports the step stands for when more than one;
	// LastAt is when the latest of them came.
	Count  int        `json:"count,omitempty"`
	LastAt *time.Time `json:"last_at,omitempty"`
}

// EventAssistant is what the assistant made of an event.
type EventAssistant struct {
	Task     string    `json:"task"`               // notification | triage
	Title    string    `json:"title,omitempty"`    // a few words; from a notification decision
	Summary  string    `json:"summary"`            // a sentence or two
	Urgency  string    `json:"urgency,omitempty"`  // low | normal | high; from a notification decision
	Score    *int      `json:"score,omitempty"`    // 0..100; from triage
	Category string    `json:"category,omitempty"` // from triage
	Model    string    `json:"model"`
	At       time.Time `json:"at"`
}
