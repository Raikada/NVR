package defs

import "time"

// DetectedObject is one thing local detection is following at a camera.
type DetectedObject struct {
	TrackID     string     `json:"track_id"`
	Label       string     `json:"label"`      // the model's word: "person", "truck", "dog"
	Kind        string     `json:"kind"`       // the event type it counts as: person|vehicle|animal
	Score       float64    `json:"score"`      // 0..1
	Box         [4]float64 `json:"box"`        // x, y, width, height as fractions of the picture
	Stationary  bool       `json:"stationary"` // it has stayed where it is for a while
	SeenSeconds int        `json:"seen_seconds"`
}

// LocalDetectionPayload is the payload of an event raised by local detection
// (events with source "local_detection").
type LocalDetectionPayload struct {
	Detection DetectedObject   `json:"detection"`
	Others    []DetectedObject `json:"others,omitempty"` // what else is in view at that moment
	Model     string           `json:"model"`
}

// LocalDetections is what local detection sees at one camera at one moment. It is what
// smart notifications are given with an event.
type LocalDetections struct {
	Model   string           `json:"model"`
	AsOf    time.Time        `json:"as_of"`
	Objects []DetectedObject `json:"objects"` // empty: it looked and saw nothing it follows
}
