package defs

import "time"

// FootageCount is how many of one thing a stretch of footage has.
type FootageCount struct {
	Label string `json:"label"`          // "person", "truck", "chair", or an event type id such as "doorbell"
	Kind  string `json:"kind,omitempty"` // objects only: person | vehicle | animal | object
	Count int    `json:"count"`
}

// FootageMoment is a time inside a stretch of footage worth opening the player at.
type FootageMoment struct {
	At   time.Time `json:"at"`
	What string    `json:"what"` // an event type id, an object kind, or "motion"
}

// FootageMatch is one result of a footage search: what the recorder noted about one
// recorded segment (a RecordingSegment; SegmentID is that entity's id).
type FootageMatch struct {
	SegmentID  string    `json:"segment_id"`
	CameraID   string    `json:"camera_id"`
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	InProgress bool      `json:"in_progress,omitempty"` // still being recorded; the numbers will grow
	// OpenAt is where to open the player: the first moment that fits the search, else From.
	OpenAt time.Time `json:"open_at"`
	// Watched: local detection watched at least 90% of it, so MotionPercent means something.
	Watched       bool            `json:"watched"`
	MotionPercent int             `json:"motion_percent"` // 0..100 of the watched time
	Objects       []FootageCount  `json:"objects"`
	Events        []FootageCount  `json:"events"`
	Moments       []FootageMoment `json:"moments"`
	Description   string          `json:"description,omitempty"`
	// DescriptionState: none (no description is coming), waiting, done, failed.
	DescriptionState string `json:"description_state"`
}

// FootageSearchResult is the reply of GET /v1/footage/search.
type FootageSearchResult struct {
	Items      []FootageMatch `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
}
