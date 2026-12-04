package defs

import "time"

// AIConnection is a stored connection to an AI provider. The key is
// write-only: only its last four characters ever leave the recorder.
type AIConnection struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Provider is one of the ids of GET /v1/ai/providers.
	Provider string `json:"provider"`
	// BaseURL is the address the recorder talks to. It is empty for a
	// Claude connection that uses Anthropic's own service.
	BaseURL string `json:"base_url,omitempty"`
	// KeyLast4 is empty for a connection with no key.
	KeyLast4 string `json:"key_last4"`
	// Local is true when the endpoint is on this network, so nothing
	// sent to it leaves.
	Local bool `json:"local"`
	// DefaultModel is the model the assistant uses on this connection
	// until one is chosen; empty when the server did not say what it has.
	DefaultModel string    `json:"default_model,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// AIConnectionList is the reply of GET /v1/ai/connections.
type AIConnectionList struct {
	Items []AIConnection `json:"items"`
}

// AIConnectionCreate is the body of POST /v1/ai/connections. The
// connection is checked with the provider before it is stored.
// Provider is one of the ids of GET /v1/ai/providers. APIKey may be
// empty where the provider says key_optional. BaseURL is required
// where it says needs_address and refused for the other
// OpenAI-compatible providers.
type AIConnectionCreate struct {
	// Name may be left out; the connection is then named after its
	// provider ("Claude" for anthropic), or after the host of its
	// address for "other".
	Name     string `json:"name,omitempty"`
	Provider string `json:"provider"`
	APIKey   string `json:"api_key,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
}

// AIProviderPreset is one choice in the "Provider" list of the AI
// assistant card.
type AIProviderPreset struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NeedsAddress is true when the person must say where the server is.
	NeedsAddress bool `json:"needs_address"`
	// AddressExample shows what such an address looks like.
	AddressExample string `json:"address_example,omitempty"`
	// KeyOptional is true when a connection may be added with no key.
	KeyOptional bool `json:"key_optional"`
	// Hint is the sentence shown under the form.
	Hint string `json:"hint"`
}

// AIProviderPresetList is the reply of GET /v1/ai/providers.
type AIProviderPresetList struct {
	Items []AIProviderPreset `json:"items"`
}

// AIConnectionUpdate is the body of PATCH /v1/ai/connections/{id}:
// a new name, a replacement key, or both.
type AIConnectionUpdate struct {
	Name   *string `json:"name,omitempty"`
	APIKey *string `json:"api_key,omitempty"`
}

// AIModel is one model a connection can use.
type AIModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// AIModelList is the reply of GET /v1/ai/connections/{id}/models.
type AIModelList struct {
	Items []AIModel `json:"items"`
}

// AIChatRequest is the body of POST /v1/ai/chat.
type AIChatRequest struct {
	// SessionID continues a conversation; empty starts one.
	SessionID string `json:"session_id,omitempty"`
	Message   string `json:"message"`
	// Images are pictures sent with the message: JPEG or PNG, base64
	// in JSON, at most 4, each at most 4 MiB.
	Images [][]byte `json:"images,omitempty"`
	// QuestionID, in the inbox only: the message answers this question.
	QuestionID string `json:"question_id,omitempty"`
	// Retry asks the last message of the conversation again, in place
	// of its answer. Message and Images are then left out.
	Retry bool `json:"retry,omitempty"`
}

// AIChatEventType names an event of the chat stream.
type AIChatEventType string

// The events of POST /v1/ai/chat, sent as server-sent events whose
// data is an AIChatEvent.
const (
	// AIChatEventSession opens the stream and names the session.
	AIChatEventSession AIChatEventType = "session"
	// AIChatEventText is a piece of the answer.
	AIChatEventText AIChatEventType = "text"
	// AIChatEventTool reports a tool call starting or finishing.
	AIChatEventTool AIChatEventType = "tool"
	// AIChatEventDone closes the stream.
	AIChatEventDone AIChatEventType = "done"
	// AIChatEventError closes the stream after a failure.
	AIChatEventError AIChatEventType = "error"
	// AIChatEventCompacted: older parts of the conversation were replaced
	// by a summary to save space. Message says so in a sentence.
	AIChatEventCompacted AIChatEventType = "compacted"
	// AIChatEventApproval: a request for the owner's approval was made
	// in this turn. Approval holds it.
	AIChatEventApproval AIChatEventType = "approval"
)

// AIChatTool is one tool call as the client shows it.
type AIChatTool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// State is "started" or "finished".
	State string `json:"state"`
	// Summary says what the call did, once finished.
	Summary string `json:"summary,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
	// Thumbnails are small JPEGs of pictures the call looked at, on
	// the live stream.
	Thumbnails [][]byte `json:"thumbnails,omitempty"`
	// Pictures are ids of the stored copies of what the call looked
	// at, when a kept conversation is read back
	// (GET /v1/ai/conversations/{id}/pictures/{pid}).
	Pictures []string `json:"pictures,omitempty"`
}

// AIChatEvent is one event of the chat stream.
type AIChatEvent struct {
	Type      AIChatEventType `json:"type"`
	SessionID string          `json:"session_id,omitempty"`
	Text      string          `json:"text,omitempty"`
	Tool      *AIChatTool     `json:"tool,omitempty"`
	// Approval is the request, on an approval event.
	Approval *AIApproval `json:"approval,omitempty"`
	// Ended says why the answer stopped: answered, steps, refused,
	// truncated. Set on done.
	Ended string `json:"ended,omitempty"`
	// Message is the failure, on error, or a note to show, on done or
	// compacted.
	Message string `json:"message,omitempty"`
	// Resumable: the conversation with this session_id is kept and the
	// next message continues it. Sent on the session event of every
	// turn; on an error event when the turn failed or was stopped and
	// the conversation was kept; on a done event whose ended is
	// "steps". A recorder that does not send it ends the conversation
	// on an error and on "steps".
	Resumable bool `json:"resumable,omitempty"`
}

// AIVoiceService says which voice the assistant speaks with through a
// camera's loudspeaker: the recorder's own ("local"), or a voice at
// ElevenLabs ("elevenlabs"). It is the reply of GET /v1/ai/voice and of
// PUT /v1/ai/voice/elevenlabs. The key is never sent back.
type AIVoiceService struct {
	Service   string `json:"service"`
	KeyLast4  string `json:"key_last4,omitempty"`
	VoiceID   string `json:"voice_id,omitempty"`
	VoiceName string `json:"voice_name,omitempty"`
}

// Values of AIVoiceService.Service.
const (
	AIVoiceServiceLocal      = "local"
	AIVoiceServiceElevenLabs = "elevenlabs"
)

// AIVoiceServiceUpdate is the body of PUT /v1/ai/voice/elevenlabs: a
// key (the first, or a replacement), a choice of voice, or both.
type AIVoiceServiceUpdate struct {
	APIKey  *string `json:"api_key,omitempty"`
	VoiceID *string `json:"voice_id,omitempty"`
}

// AIVoiceChoice is one voice the connected account can speak with.
type AIVoiceChoice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category,omitempty"`
	About    string `json:"about,omitempty"`
}

// AIVoiceChoiceList is the reply of GET /v1/ai/voice/elevenlabs/voices.
type AIVoiceChoiceList struct {
	Items []AIVoiceChoice `json:"items"`
}
