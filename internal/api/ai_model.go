// Package api: which model a call to an AI provider uses.
//
// The owner chooses one model on the AI assistant card, and the
// recorder uses that model for everything: a chat, scoring an
// incident, building a case, deciding about a notification and
// describing footage, recognising a vehicle, carrying out a standing
// instruction, tidying its own notes and naming a conversation. Nothing else in the recorder
// picks a model, with one exception that is written down below: a live
// spoken turn at a camera.
package api //nolint:revive

import "github.com/bluenviron/mediamtx/internal/ai"

// aiPurpose names what a call to a provider is for.
type aiPurpose string

const (
	aiPurposeChat          aiPurpose = "chat"          // a person's conversation, plain or inside a case
	aiPurposeTriage        aiPurpose = "triage"        // scoring an incident
	aiPurposeInvestigation aiPurpose = "investigation" // building a case
	aiPurposeNotification  aiPurpose = "notification"  // deciding about an event, and the guard turn after an urgent one
	aiPurposeFootage       aiPurpose = "footage"       // describing recorded footage
	aiPurposeSummary       aiPurpose = "summary"       // writing the notes that replace the older part of a conversation
	aiPurposeHelper        aiPurpose = "helper"        // a looking job the assistant gave to a helper
	aiPurposeMemory        aiPurpose = "memory"        // merging the notes the assistant learned into fewer
	aiPurposeRecognition   aiPurpose = "recognition"   // looking at a vehicle: which one it is, and its plate
	aiPurposeInstruction   aiPurpose = "instruction"   // carrying out a standing instruction
	aiPurposeVoice         aiPurpose = "voice"         // one live spoken turn at a camera
	aiPurposeTitle         aiPurpose = "title"         // naming a kept conversation after its first answer
)

// The one exception to "one model for everything" (owner, 2026-12-03:
// "can you make the conversations use anthropics quickest modell too").
// A person is standing at the door waiting for the answer, so a live
// spoken turn on an Anthropic connection uses Anthropic's quickest
// model. Nothing else may: no other purpose, and no other file.
const (
	aiVoiceModelAnthropic = "claude-haiku-5-5"
	aiVoiceEffort         = "low"
)

// aiModelFor is the one place that says which model a provider call
// uses and how hard it thinks. The model is always the one chosen on
// the AI assistant card (assistant.Model, already resolved by
// aiAssistantSettings to the connection's default while none is
// chosen): the recorder never picks a second model, except for a live
// spoken turn on an Anthropic connection (see above). The effort is the
// card's, except where a fixed lower effort keeps a background step
// quick; those are listed here and nowhere else. The notes of a long
// conversation and a helper are given the conversation's own model and
// effort, so they work wherever the conversation itself works.
func aiModelFor(purpose aiPurpose, assistant aiSettings) (model, effort string) {
	switch purpose {
	case aiPurposeFootage:
		// One call for every stretch of footage, in the background:
		// being quick matters more here than thinking long.
		return assistant.Model, footageDescribeEffort
	case aiPurposeTitle:
		// A few words, written once, in the background.
		return assistant.Model, aiTitleEffort
	case aiPurposeVoice:
		if assistant.Provider == string(ai.ProviderAnthropic) {
			return aiVoiceModelAnthropic, aiVoiceEffort
		}
		return assistant.Model, assistant.Effort
	default:
		return assistant.Model, assistant.Effort
	}
}

// aiSettingsFor is the assistant's settings as a call for one purpose
// uses them: the same connection, with the model and effort
// aiModelFor gives.
func aiSettingsFor(purpose aiPurpose, assistant aiSettings) aiSettings {
	model, effort := aiModelFor(purpose, assistant)
	return aiSettings{ConnectionID: assistant.ConnectionID, Model: model, Effort: effort}
}
