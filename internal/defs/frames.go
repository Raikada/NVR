package defs

import "time"

// FrameMode says which frames a frame request returns.
type FrameMode string

const (
	// FrameModeExact returns the first frame at or after each time
	// asked for.
	FrameModeExact FrameMode = "exact"
	// FrameModeKeyframes returns keyframes only. It is fast, because
	// nothing between keyframes is decoded, and coarse, because a
	// camera sends a keyframe every second or few.
	FrameModeKeyframes FrameMode = "keyframes"
)

// DecodedFrame is one still picture decoded from a recording.
type DecodedFrame struct {
	// At is when the picture was recorded.
	At       time.Time `json:"at"`
	Keyframe bool      `json:"keyframe"`
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	// JPEG is the picture, base64 in JSON.
	JPEG []byte `json:"jpeg"`
}

// FrameSequence is the reply of GET /v1/cameras/{id}/frames: frames
// of one camera in time order. A time with no footage has no frame.
type FrameSequence struct {
	CameraID string         `json:"camera_id"`
	From     time.Time      `json:"from"`
	To       time.Time      `json:"to"`
	Mode     FrameMode      `json:"mode"`
	Items    []DecodedFrame `json:"items"`
}

// ContactSheetCell is where one frame sits on a contact sheet, in
// pixels from the sheet's top left.
type ContactSheetCell struct {
	// Index is the number drawn on the frame's label, from 1.
	Index  int       `json:"index"`
	At     time.Time `json:"at"`
	X      int       `json:"x"`
	Y      int       `json:"y"`
	Width  int       `json:"width"`
	Height int       `json:"height"`
}

// ContactSheet is the reply of GET /v1/cameras/{id}/contact-sheet:
// frames spread evenly over a range, tiled into one picture, each
// labelled with its number and time of day in the recorder's zone.
type ContactSheet struct {
	CameraID string    `json:"camera_id"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	// JPEG is the sheet, base64 in JSON.
	JPEG  []byte             `json:"jpeg"`
	Cells []ContactSheetCell `json:"cells"`
}
