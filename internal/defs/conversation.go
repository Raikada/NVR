package defs

import "time"

// EventConversation is a spoken conversation held at a camera, as text.
type EventConversation struct {
	State     string                  `json:"state"`              // ConversationActive | ConversationEnded
	StartedBy string                  `json:"started_by"`         // ConversationByDoorbell | ByAssistant | ByOperator
	StartedAt time.Time               `json:"started_at"`         // the recorder's clock
	EndedAt   *time.Time              `json:"ended_at,omitempty"` // absent while it is going on
	Ended     string                  `json:"ended,omitempty"`    // why it ended: a ConversationEnded* value
	Model     string                  `json:"model,omitempty"`    // the model that spoke
	Lines     []EventConversationLine `json:"lines"`              // oldest first; never null
}

// EventConversationLine is one thing said in a conversation.
type EventConversationLine struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"` // ConversationLineVisitor | Assistant | ToldOwner
	Text string    `json:"text"`
}

// The values of an EventConversation's fields, and its limits.
const (
	ConversationActive = "active"
	ConversationEnded  = "ended"

	ConversationByDoorbell  = "doorbell"
	ConversationByAssistant = "assistant"
	ConversationByOperator  = "operator"

	ConversationLineVisitor   = "visitor"
	ConversationLineAssistant = "assistant"
	ConversationLineToldOwner = "told_owner" // what tell_owner passed on

	ConversationEndedGoodbye  = "goodbye"  // the assistant closed it
	ConversationEndedSilence  = "silence"  // nobody spoke any more
	ConversationEndedTime     = "time"     // it reached the longest it may last
	ConversationEndedStopped  = "stopped"  // a person pressed End
	ConversationEndedOperator = "operator" // a person started talking through the camera themselves
	ConversationEndedRestart  = "restart"  // the recorder restarted
	ConversationEndedFailed   = "failed"   // the loudspeaker, the microphone, the hearing or the provider failed

	EventConversationMaxLines    = 60
	EventConversationMaxLineText = 500 // characters
)

// CameraConversation answers GET/POST /v1/cameras/{id}/conversation.
type CameraConversation struct {
	Available    bool               `json:"available"`
	Reason       string             `json:"reason,omitempty"` // when not available: one plain sentence
	Active       bool               `json:"active"`
	EventID      string             `json:"event_id,omitempty"` // the event the transcript is on
	Conversation *EventConversation `json:"conversation"`       // the live one, or null
}

// CameraConversationStart is the body of POST /v1/cameras/{id}/conversation.
type CameraConversationStart struct {
	Opening string `json:"opening,omitempty"` // what to say first; at most 300 characters
}
