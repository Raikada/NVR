package defs

import "time"

// SmartDecisionAction is what smart notifications did with one event.
type SmartDecisionAction string

const (
	// SmartDecisionSendNow: a notification went out at once.
	SmartDecisionSendNow SmartDecisionAction = "send_now"
	// SmartDecisionGroup: the event was put with a notification that
	// was waiting or had already gone out. Without a model it is a
	// repeat that joined the notification of the event it repeats.
	SmartDecisionGroup SmartDecisionAction = "group"
	// SmartDecisionSuppress: nothing was sent. Without a model it is a
	// repeat of an event the assistant decided not to send.
	SmartDecisionSuppress SmartDecisionAction = "suppress"
	// SmartDecisionPassed: the assistant did not decide (the event is
	// plain motion or a camera going offline or coming back, which it
	// is never shown; or it was off, too slow, or its answer could not
	// be used), so the ordinary notification was sent.
	SmartDecisionPassed SmartDecisionAction = "passed"
)

// SmartDecision is what smart notifications decided about one event
// that would have sent a notification, and why. Every decision is
// kept; together they are the notification triage log.
type SmartDecision struct {
	EventID    string              `json:"event_id"`
	CameraID   string              `json:"camera_id"`
	EventKind  string              `json:"event_kind"`
	OccurredAt time.Time           `json:"occurred_at"`
	Action     SmartDecisionAction `json:"action"`
	// Urgency is low, normal or high.
	Urgency string `json:"urgency,omitempty"`
	// Title and Summary are the assistant's words for the notification.
	// When the assistant itself decided (Model is set), they are also
	// stored on the event, as its "assistant" (EventAssistant).
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Model is the model that was asked about this event. It is absent
	// when none was asked: the event was not shown to the assistant by
	// rule (plain motion, a camera going offline or coming back), it
	// repeats an event already decided on and follows that decision, or
	// the assistant was off or too slow.
	Model string `json:"model,omitempty"`
	// NotificationID is the combined notification the event ended in.
	NotificationID string `json:"notification_id,omitempty"`
	// NotificationState is where that notification stands now:
	// "pending" or "sent".
	NotificationState string `json:"notification_state,omitempty"`
	// AfterSent is true when the event was put with a notification
	// that had already gone out, so nothing was sent for this event:
	// its title and summary reached nobody.
	AfterSent bool `json:"after_sent,omitempty"`
	// Actions is what the assistant did about it afterwards, one
	// sentence each.
	Actions   []string  `json:"actions,omitempty"`
	DecidedAt time.Time `json:"decided_at"`
}

// SmartDecisionList is the reply of GET /v1/ai/notification-decisions,
// newest first. NextBefore, when set, is the `before` value that
// fetches the next page.
type SmartDecisionList struct {
	Items      []SmartDecision `json:"items"`
	NextBefore *time.Time      `json:"next_before,omitempty"`
}
