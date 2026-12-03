package defs

import "time"

// AuditCount is how often one value (an action, an actor, an address,
// an hour of the day) appears in an audit summary's window, next to
// how often it appeared per day over the baseline before it.
type AuditCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
	// BaselinePerDay is the average per day over the baseline window.
	BaselinePerDay float64 `json:"baseline_per_day"`
}

// AuditSummary is the reply of GET /v1/audit/summary: counts over a
// window compared with the 30 days before it.
type AuditSummary struct {
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	BaselineFrom time.Time `json:"baseline_from"`
	// BaselineDays is how many days of the baseline the log actually
	// covers; less than 30 on a young log or after a purge.
	BaselineDays float64 `json:"baseline_days"`
	Total        int     `json:"total"`

	ByAction []AuditCount `json:"by_action"`
	// ByActor keys are "<actor_kind>:<actor_id>".
	ByActor    []AuditCount `json:"by_actor"`
	BySourceIP []AuditCount `json:"by_source_ip"`
	// ByHour keys are "00".."23", in the recorder's time zone.
	ByHour    []AuditCount `json:"by_hour"`
	ByOutcome []AuditCount `json:"by_outcome"`
}

// AuditAnomalyKind names what the recorder flagged.
type AuditAnomalyKind string

// Audit anomaly kinds.
const (
	// A successful sign-in from an address not seen in the baseline.
	AuditAnomalyNewIP AuditAnomalyKind = "new_ip"
	// A successful sign-in from a client not seen in the baseline.
	AuditAnomalyNewDevice AuditAnomalyKind = "new_device"
	// A sign-in at an hour this actor has not used in the baseline.
	AuditAnomalyOddHourLogin AuditAnomalyKind = "odd_hour_login"
	// Several failed sign-ins from one address in a short time.
	AuditAnomalyFailureBurst AuditAnomalyKind = "failure_burst"
	// A camera that records went offline.
	AuditAnomalyCameraOffline AuditAnomalyKind = "camera_offline"
	// Retention was changed, then footage was removed.
	AuditAnomalyRetentionThenRemoval AuditAnomalyKind = "retention_changed_before_removal"
)

// AuditAnomaly is one thing the recorder flagged in the audit log.
// The recorder only points; whether it matters is for a person (or
// the copilot, for a person) to judge.
type AuditAnomaly struct {
	Kind       AuditAnomalyKind `json:"kind"`
	OccurredAt time.Time        `json:"occurred_at"`
	// Summary is one plain sentence.
	Summary   string `json:"summary"`
	ActorKind string `json:"actor_kind,omitempty"`
	ActorID   string `json:"actor_id,omitempty"`
	SourceIP  string `json:"source_ip,omitempty"`
	CameraID  string `json:"camera_id,omitempty"`
	// EntryIDs are the audit entries behind the flag, oldest first.
	EntryIDs []string `json:"entry_ids,omitempty"`
	// Count is how many entries or occurrences the flag covers.
	Count int `json:"count,omitempty"`
}

// AuditAnomalies is the reply of GET /v1/audit/anomalies.
type AuditAnomalies struct {
	From         time.Time      `json:"from"`
	To           time.Time      `json:"to"`
	BaselineFrom time.Time      `json:"baseline_from"`
	BaselineDays float64        `json:"baseline_days"`
	Items        []AuditAnomaly `json:"items"`
}

// AuditChainVerification is the reply of GET /v1/audit/verify.
type AuditChainVerification struct {
	// Intact is true when every entry checked has the hash its
	// contents give and links to the entry before it.
	Intact         bool `json:"intact"`
	EntriesChecked int  `json:"entries_checked"`
	// Durable is false when the recorder holds the log only in memory,
	// so only the most recent entries could be checked.
	Durable bool `json:"durable"`
	// First/Last are the times of the oldest and newest entry checked.
	First *time.Time `json:"first,omitempty"`
	Last  *time.Time `json:"last,omitempty"`
	// BreakAtID and BreakReason describe the first problem found.
	BreakAtID   string `json:"break_at_id,omitempty"`
	BreakReason string `json:"break_reason,omitempty"`
}
