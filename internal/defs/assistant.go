package defs

import "time"

// Kinds of kept conversation: a chat a person started, and the inbox,
// where the assistant writes to the owner on its own.
const (
	AIConversationChat  = "chat"
	AIConversationInbox = "inbox"
)

// What a question is about (AIAbout.Kind).
const (
	AIAboutEvent   = "event"
	AIAboutCamera  = "camera"
	AIAboutProfile = "profile"
)

// The kinds of thing in a conversation (AIChatItem.Kind).
const (
	AIChatItemMessage  = "message"
	AIChatItemQuestion = "question"
	AIChatItemApproval = "approval"
)

// The states of a question the assistant asked (AIQuestion.State).
const (
	AIQuestionOpen      = "open"
	AIQuestionAnswered  = "answered"
	AIQuestionDismissed = "dismissed"
	AIQuestionWithdrawn = "withdrawn"
	AIQuestionExpired   = "expired"
)

// What the assistant may ask approval for (AIApproval.Action), and the
// states of such a request (AIApproval.State).
const (
	AIApprovalInstallModel = "install_model"
	AIApprovalRemoveModel  = "remove_model"
	// AIApprovalSetRetention: keep a recording rule's footage for fewer
	// days. AIApproval.Model.Name is then the whole question.
	AIApprovalSetRetention = "set_retention"

	AIApprovalPending  = "pending"
	AIApprovalDeclined = "declined"
	AIApprovalExpired  = "expired"
	AIApprovalWorking  = "working"
	AIApprovalDone     = "done"
	AIApprovalFailed   = "failed"
)

// AIConversationSummary is one row of the chat list.
type AIConversationSummary struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`  // chat | inbox
	Title string `json:"title"` // never empty
	State string `json:"state"` // idle | running | interrupted
	// Waiting is what waits for the owner in it: open questions and
	// requests not yet decided.
	Waiting       int        `json:"waiting"`
	CreatedAt     time.Time  `json:"created_at"`
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
}

// AIConversationList is the reply of GET /v1/ai/conversations: the
// inbox first when the caller may see it, then the chats, the one with
// the newest message first. Items is never null.
type AIConversationList struct {
	Items []AIConversationSummary `json:"items"`
}

// AIConversationDetail is the reply of GET /v1/ai/conversations/{id}.
type AIConversationDetail struct {
	AIConversationSummary
	// Items is everything in the conversation, oldest first; never null.
	Items []AIChatItem `json:"items"`
}

// AIChatItem is one thing in a conversation. Exactly one of Message,
// Question and Approval is set, and Kind says which.
type AIChatItem struct {
	Kind     string         `json:"kind"` // message | question | approval
	At       time.Time      `json:"at"`
	Message  *AIChatMessage `json:"message,omitempty"`
	Question *AIQuestion    `json:"question,omitempty"`
	Approval *AIApproval    `json:"approval,omitempty"`
}

// AIChatMessage is what a person sent, or everything the assistant
// answered in one turn.
type AIChatMessage struct {
	Turn int    `json:"turn"`
	Role string `json:"role"` // user | assistant
	// Text is a user message: the person's own words.
	Text string `json:"text,omitempty"`
	// Pictures are the pictures sent with a user message: ids for
	// GET /v1/ai/conversations/{id}/pictures/{pid}.
	Pictures []string `json:"pictures,omitempty"`
	// QuestionID is the question a user message answered.
	QuestionID string `json:"question_id,omitempty"`
	// Parts is an assistant message: text and tool calls, in order.
	Parts []CaseMessagePart `json:"parts,omitempty"`
	// Ended says why an assistant message stopped: answered | steps |
	// refused | truncated.
	Ended string `json:"ended,omitempty"`
	// Cut: the assistant's turn was stopped or failed before it ended.
	Cut bool `json:"cut,omitempty"`
	// Error is why a cut turn failed, in a sentence, when the recorder
	// knows: only on the newest turn, and not when a person stopped it.
	Error string `json:"error,omitempty"`
}

// AIAbout names what a question is about.
type AIAbout struct {
	Kind string `json:"kind"` // event | camera | profile
	ID   string `json:"id"`
	// Name is the camera's or the profile's name; for an event, its
	// camera's name.
	Name string `json:"name,omitempty"`
	// ProfileKind is person | vehicle when Kind is profile.
	ProfileKind string `json:"profile_kind,omitempty"`
	// CameraID and At are an event's: its camera, and when it happened.
	CameraID string     `json:"camera_id,omitempty"`
	At       *time.Time `json:"at,omitempty"`
	// PictureIDs are memory pictures (GET /v1/ai/memory/pictures/{id})
	// of the profile, all of them (a profile holds at most 8), the
	// oldest first; never null.
	PictureIDs []string `json:"picture_ids"`
	// Gone: it no longer exists.
	Gone bool `json:"gone,omitempty"`
}

// AIQuestion is something the assistant asked the owner.
type AIQuestion struct {
	ID    string `json:"id"`
	State string `json:"state"` // open | answered | dismissed | withdrawn | expired
	Text  string `json:"text"`
	// Choices are answers offered as buttons; never null.
	Choices []string `json:"choices"`
	About   *AIAbout `json:"about,omitempty"`
	Answer  string   `json:"answer,omitempty"`
	// AnsweredBy is a user's name.
	AnsweredBy string `json:"answered_by,omitempty"`
	// ClosedWhy says in a sentence why a question that was not
	// answered is closed.
	ClosedWhy string     `json:"closed_why,omitempty"`
	AskedAt   time.Time  `json:"asked_at"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
}

// AIApprovalModel is what a request would install or remove, as the
// card shows it.
type AIApprovalModel struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
	// SizeBytes is everything that would be downloaded, together.
	SizeBytes int64 `json:"size_bytes"`
	// SourceHost names the hosts the files are downloaded from, in one
	// phrase ("github.com", "huggingface.co and files.pythonhosted.org"):
	// every host of every entry counted in SizeBytes. "" when nothing
	// is downloaded.
	SourceHost string `json:"source_host"`
	// Also are the names of the other entries downloaded with it; never null.
	Also []string `json:"also"`
	// Effects are plain sentences about what else changes ("Switches
	// Local detection on."); never null.
	Effects []string `json:"effects"`
}

// AIApproval is a request by the assistant to install or remove one
// model. Nothing happens until a person approves it.
type AIApproval struct {
	ID             string          `json:"id"`
	Action         string          `json:"action"` // install_model | remove_model
	State          string          `json:"state"`  // pending | declined | expired | working | done | failed
	Reason         string          `json:"reason"`
	Model          AIApprovalModel `json:"model"`
	ConversationID string          `json:"conversation_id"`
	AskedAt        time.Time       `json:"asked_at"`
	ExpiresAt      time.Time       `json:"expires_at"`
	// DecidedBy is a user's name.
	DecidedBy  string     `json:"decided_by,omitempty"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// Detail is one plain sentence about how it went, once done or failed.
	Detail string `json:"detail,omitempty"`
	// DoneBytes and TotalBytes are the download so far, while working.
	DoneBytes  int64 `json:"done_bytes,omitempty"`
	TotalBytes int64 `json:"total_bytes,omitempty"`
}

// AIInboxStatus is the reply of GET /v1/ai/inbox.
type AIInboxStatus struct {
	// ConversationID is empty until the assistant first wrote to the inbox.
	ConversationID string `json:"conversation_id,omitempty"`
	// Waiting is Questions + Approvals.
	Waiting int `json:"waiting"`
	// Questions are the open ones.
	Questions int `json:"questions"`
	// Approvals are the pending ones, in any conversation the caller may see.
	Approvals int `json:"approvals"`
}

// AIConversationPatch is the body of PATCH /v1/ai/conversations/{id}.
type AIConversationPatch struct {
	Title string `json:"title"`
}

// AIProfileMerge is the body of POST /v1/ai/memory/profiles/{id}/merge:
// the profile that is folded into {id} and then removed.
type AIProfileMerge struct {
	OtherID string `json:"other_id"`
}

// AIPictureMove is the body of POST /v1/ai/memory/pictures/{id}/move:
// the profile the picture goes to.
type AIPictureMove struct {
	ProfileID string `json:"profile_id"`
}
