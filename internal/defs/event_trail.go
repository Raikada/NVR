package defs

import "time"

// Who a step of an event's trail is by.
const (
	EventByCamera         = "camera"
	EventByLocalDetection = "local_detection"
	EventByAssistant      = "assistant"
	EventByUser           = "user"
	EventByRecorder       = "recorder"
	// EventByFaceRecognition is the recorder's own face recognition,
	// which runs on the recorder and sends nothing anywhere.
	EventByFaceRecognition = "face_recognition"
)

// What a recognition step says (EventStep.Said): whose face it is,
// which vehicle, or who a person looks like. A face step is by
// face_recognition; a vehicle step and a person step are by the assistant.
const (
	EventSaidFace    = "face"
	EventSaidVehicle = "vehicle"
	// EventSaidPersonLook is a step by the assistant: who a person looks like.
	EventSaidPersonLook = "person_look"
	// EventSaidConversation is the step of a spoken conversation held on
	// the event (by the assistant); what was said is in the event's
	// conversation, the step's Text only says that it took place.
	EventSaidConversation = "conversation"
)

// How sure a face match is (EventFace.Match).
const (
	FaceMatchSure     = "sure"
	FaceMatchPossible = "possible"
	FaceMatchUnknown  = "unknown"
)

// How sure a vehicle match is (EventVehicle.Match), and what it rests on
// (EventVehicle.How).
const (
	VehicleMatchSure   = "sure"
	VehicleMatchLikely = "likely"
	VehicleMatchNone   = "none"

	VehicleHowLook         = "look"
	VehicleHowPlate        = "plate"
	VehicleHowLookAndPlate = "look_and_plate"
)

// How sure the assistant is who a person is (EventPerson.Match), and
// what that rests on (EventPerson.How). "sure" only ever rests on a face.
const (
	PersonMatchSure   = "sure"
	PersonMatchLikely = "likely"
	PersonMatchUnsure = "unsure"
	PersonMatchNone   = "none"

	PersonHowFace = "face"
	PersonHowLook = "look"
)

// What the assistant was doing when it judged an event.
const (
	EventTaskNotification = "notification"
	EventTaskTriage       = "triage"
	// EventTaskAlert is the assistant raising an event to an alert by
	// its own choice (the raise_alert tool), with one line on why.
	EventTaskAlert = "alert"
)

// EventStep is one entry of an event's trail: who said what about it, and when.
type EventStep struct {
	At time.Time `json:"at"` // the recorder's clock
	By string    `json:"by"` // camera | local_detection | assistant | user | recorder | face_recognition
	// Source is, for a camera, the channel it reported on ("amcrest", "onvif").
	Source string `json:"source,omitempty"`
	// Said is the event type the reporter gave ("motion", "person"); for the
	// assistant it is the task: "notification" or "triage". A recognition
	// step says "face" (by face_recognition), or "vehicle" or "person_look"
	// (by the assistant); its Label is the name, Score the similarity of a
	// face, and Text a plain sentence. A spoken conversation's step says "conversation".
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
	Task     string `json:"task"`               // notification | triage
	Title    string `json:"title,omitempty"`    // a few words; from a notification decision
	Summary  string `json:"summary"`            // a sentence or two
	Urgency  string `json:"urgency,omitempty"`  // low | normal | high; from a notification decision
	Score    *int   `json:"score,omitempty"`    // 0..100; from triage
	Category string `json:"category,omitempty"` // from triage
	// Alert: the assistant found the event worth the owner's attention
	// (a notification it sent, or a triage score at the threshold).
	Alert bool      `json:"alert,omitempty"`
	Model string    `json:"model"`
	At    time.Time `json:"at"`
}

// EventRecognition is who and what was recognised on an event.
type EventRecognition struct {
	Faces   []EventFace   `json:"faces,omitempty"`
	Vehicle *EventVehicle `json:"vehicle,omitempty"`
	Person  *EventPerson  `json:"person,omitempty"`
}

// EventPerson is what the assistant made of the person on an event.
// "sure" only ever rests on a face.
type EventPerson struct {
	Match       string `json:"match"`         // sure | likely | unsure | none
	How         string `json:"how,omitempty"` // face | look; absent when none
	ProfileID   string `json:"profile_id,omitempty"`
	Name        string `json:"name,omitempty"`
	Trust       string `json:"trust,omitempty"` // of the profile: suggested | confirmed
	Description string `json:"description,omitempty"`
	Model       string `json:"model,omitempty"`
}

// EventFace is one face found on an event's face picture. A face that
// matches no confirmed person on file is a box with match "unknown" and
// nothing else: a face never names a suggested profile.
type EventFace struct {
	Box        [4]float64 `json:"box"`                  // x, y, width, height as fractions of the face picture
	Match      string     `json:"match"`                // sure | possible | unknown
	ProfileID  string     `json:"profile_id,omitempty"` // never set when match is unknown
	Name       string     `json:"name,omitempty"`
	Similarity float64    `json:"similarity,omitempty"` // 0..1, two decimals; absent when unknown
}

// EventVehicle is what the assistant made of the vehicle on an event.
type EventVehicle struct {
	Match         string `json:"match"`         // sure | likely | none
	How           string `json:"how,omitempty"` // look | plate | look_and_plate; absent when none
	ProfileID     string `json:"profile_id,omitempty"`
	Name          string `json:"name,omitempty"`
	OwnerID       string `json:"owner_id,omitempty"` // the person profile the vehicle belongs to
	OwnerName     string `json:"owner_name,omitempty"`
	Plate         string `json:"plate,omitempty"` // plate key; absent when not readable
	PlateReadable bool   `json:"plate_readable"`
	Description   string `json:"description,omitempty"` // "white pickup"
	Model         string `json:"model,omitempty"`
	Trust         string `json:"trust,omitempty"` // of the profile: suggested | confirmed
}
