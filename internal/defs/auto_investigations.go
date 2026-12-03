package defs

import "time"

// AIIncidentKind is what an incident is made of.
type AIIncidentKind string

const (
	// AIIncidentEvents is camera events close together in time.
	AIIncidentEvents AIIncidentKind = "events"
	// AIIncidentAudit is one anomaly found in the audit log.
	AIIncidentAudit AIIncidentKind = "audit"
)

// AIIncidentState says how far an incident got.
type AIIncidentState string

const (
	// AIIncidentPending is waiting for triage.
	AIIncidentPending AIIncidentState = "pending"
	// AIIncidentTriaged was scored below the threshold; nothing followed.
	AIIncidentTriaged AIIncidentState = "triaged"
	// AIIncidentInvestigating has an investigation running.
	AIIncidentInvestigating AIIncidentState = "investigating"
	// AIIncidentCaseOpened opened a case, or added to one.
	AIIncidentCaseOpened AIIncidentState = "case_opened"
	// AIIncidentFailed could not be triaged or investigated.
	AIIncidentFailed AIIncidentState = "failed"
)

// AIIncident is one incident auto investigations looked at, with its
// triage result. Every incident is kept, whether or not a case
// followed. Outcome is one plain sentence saying what happened after
// triage and why.
type AIIncident struct {
	ID         string          `json:"id"`
	Kind       AIIncidentKind  `json:"kind"`
	State      AIIncidentState `json:"state"`
	StartedAt  time.Time       `json:"started_at"`
	EndedAt    time.Time       `json:"ended_at"`
	CameraIDs  []string        `json:"camera_ids"`
	EventIDs   []string        `json:"event_ids"`
	EventKinds []string        `json:"event_kinds"`
	Anomaly    *AuditAnomaly   `json:"anomaly,omitempty"`
	// Score is absent until triage has run.
	Score    *int   `json:"score,omitempty"`
	Category string `json:"category,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// TriageModel is the model that scored the incident. It is always
	// the model chosen on the AI assistant card: the recorder uses one
	// model for everything. An incident scored by an older version
	// may name another.
	TriageModel string    `json:"triage_model,omitempty"`
	Outcome     string    `json:"outcome,omitempty"`
	CaseID      string    `json:"case_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// AIIncidentList is the reply of GET /v1/ai/incidents, newest first.
// NextBefore, when set, is the `before` value that fetches the next
// page.
type AIIncidentList struct {
	Items      []AIIncident `json:"items"`
	NextBefore *time.Time   `json:"next_before,omitempty"`
}
