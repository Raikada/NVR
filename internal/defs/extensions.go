package defs

import "encoding/json"

// ExtensionSection groups extensions on the Extensions page.
type ExtensionSection string

// The sections, in the order the page shows them.
const (
	ExtensionSectionDetection     ExtensionSection = "detection"
	ExtensionSectionRecognition   ExtensionSection = "recognition"
	ExtensionSectionSearch        ExtensionSection = "search"
	ExtensionSectionArchive       ExtensionSection = "archive"
	ExtensionSectionCameraBridges ExtensionSection = "camera_bridges"
	ExtensionSectionSmartHome     ExtensionSection = "smart_home"
	ExtensionSectionAIAssistant   ExtensionSection = "ai_assistant"
)

// ExtensionRequirement is one thing an extension needs before it can
// be switched on: hardware, a connection, another extension.
type ExtensionRequirement struct {
	Label string `json:"label"`
	Met   bool   `json:"met"`
	// Detail says what was found, or what to do when it is not met.
	Detail string `json:"detail,omitempty"`
}

// ExtensionState is what an extension is doing right now.
type ExtensionState string

const (
	// ExtensionStateOff: switched off.
	ExtensionStateOff ExtensionState = "off"
	// ExtensionStateRunning: switched on and working.
	ExtensionStateRunning ExtensionState = "running"
	// ExtensionStateNeedsSetup: switched on but missing something it
	// needs; Detail says what.
	ExtensionStateNeedsSetup ExtensionState = "needs_setup"
	// ExtensionStateError: switched on and failing; Detail says why.
	ExtensionStateError ExtensionState = "error"
)

// ExtensionMetric is one usage figure on an extension's card: load,
// speed, spend.
type ExtensionMetric struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// ExtensionStatus is the status and usage part of an extension's card.
type ExtensionStatus struct {
	State   ExtensionState    `json:"state"`
	Detail  string            `json:"detail,omitempty"`
	Metrics []ExtensionMetric `json:"metrics,omitempty"`
}

// Extension is one optional feature built into the recorder. Every
// extension starts off and is switched on from the Extensions page.
type Extension struct {
	ID      string           `json:"id"`
	Section ExtensionSection `json:"section"`
	Name    string           `json:"name"`
	// Summary says what the extension does, in a sentence or two.
	Summary string `json:"summary"`
	Enabled bool   `json:"enabled"`
	// Settings are the current settings, defaults filled in.
	Settings map[string]any `json:"settings"`
	// SettingsSchema is the JSON Schema the settings form is drawn
	// from and settings are checked against.
	SettingsSchema json.RawMessage        `json:"settings_schema"`
	Requirements   []ExtensionRequirement `json:"requirements"`
	Status         ExtensionStatus        `json:"status"`
}

// ExtensionList is the reply of GET /v1/extensions.
type ExtensionList struct {
	Items []Extension `json:"items"`
}

// ExtensionUpdate is the body of PATCH /v1/extensions/{id}. Fields
// left out stay as they are; settings are merged key by key.
type ExtensionUpdate struct {
	Enabled  *bool          `json:"enabled,omitempty"`
	Settings map[string]any `json:"settings,omitempty"`
}
