// Package api: auto investigations, the second card in the AI
// assistant section of the Extensions page.
//
// With it on, the recorder watches its own camera events, has a small
// model score each incident (triage), and lets the assistant's model
// open and build a case only for the ones that score high enough. A
// person then confirms or dismisses the case. Only events that report
// more than motion start an incident, and a camera that keeps
// reporting the same thing is scored once, not once for every event. This file is the card:
// its settings, what it needs, and its status. The work is in
// auto_pipeline.go (events to incidents), auto_triage.go (the score)
// and auto_investigate.go (the case).
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	autoExtensionID = "auto_investigations"

	// The two jobs' names: the AI actor of each is "<task>:<model>".
	aiTaskTriage        = "triage"
	aiTaskInvestigation = "investigation"

	// autoOnBehalfOf is who the jobs act for in the audit log: nobody.
	autoOnBehalfOf = "auto"
	// autoActorName is the name a case shows for what the jobs add.
	autoActorName = "Auto investigations"
)

// What auto investigations looks at and when it acts. These are fixed:
// the card has one setting, whether to send a notification.
const (
	// autoThreshold: an incident that triage scores at or above this
	// (out of 100) is investigated.
	autoThreshold = 70
	// autoIncidentWindow: events on any camera within this long of the
	// first one are one incident, so a person crossing three cameras
	// is triaged once.
	autoIncidentWindow = 120 * time.Second
	// autoHoldDays: a case nobody confirmed or dismissed is closed
	// after this many days, which releases the footage it holds.
	autoHoldDays = 14
	// autoTriageAnthropicModel is the model that scores incidents on
	// an Anthropic connection.
	autoTriageAnthropicModel = "claude-haiku-5-5"
)

// autoEventKinds are the kinds of camera event that start or join an
// incident. The list is fixed and is narrower than the shared rule,
// elevate.Event, which an event must pass as well (see autoKeeps):
// that rule also lets through an animal, a package and the like, and
// adding them here would send more to the assistant, not less. Events
// the recorder makes itself when a person acts in the client (a
// bookmark, a talk) are not among them: an investigation that
// bookmarks must not be able to start another.
var autoEventKinds = map[string]bool{
	"person": true, "vehicle": true, "doorbell": true, "line_cross": true, "tamper": true,
}

// autoTriageModel is the model that scores incidents: the small, fast
// one picked when the connection was added, where its provider had
// one, otherwise the assistant's own model. A Claude connection added
// before connections remembered models uses the small Claude model.
func autoTriageModel(conn *store.AIConnection, assistantModel string) string {
	if conn.TriageModel != "" {
		return conn.TriageModel
	}
	if conn.Provider == string(ai.ProviderAnthropic) {
		return autoTriageAnthropicModel
	}
	return assistantModel
}

// autoNoModel ends the sentence that says why an incident was not
// triaged or investigated when the assistant has no model.
const autoNoModel = "no model is chosen for the AI assistant. Choose one on the Extensions page."

// aiNoModelDetail is what a card that works through the assistant
// shows while the assistant has no model.
const aiNoModelDetail = "No model is chosen for the AI assistant. Choose one on its card."

// assistantLacksModel reports whether the assistant is switched on but
// has no model, so nothing that works through it can run.
func (a *API) assistantLacksModel(ctx context.Context) bool {
	enabled, settings, err := a.aiAssistantSettings(ctx)
	return err == nil && enabled && settings.Model == ""
}

// autoInvestigationsSchema is the settings form of the card.
const autoInvestigationsSchema = `{
  "type": "object",
  "x-order": ["notify"],
  "properties": {
    "notify": {
      "type": "boolean",
      "title": "Send a notification when a case is opened",
      "description": "The notification goes to every enabled notification target.",
      "default": true
    }
  }
}`

// autoSettings are the card's settings as the pipeline uses them.
type autoSettings struct {
	Notify bool `json:"notify"`
}

// autoSettingsFrom reads the settings the registry hands to Apply. The
// registry has checked them against the schema and filled the
// defaults, so nothing is re-checked here.
func autoSettingsFrom(settings map[string]any) (autoSettings, error) {
	var s autoSettings
	raw, err := json.Marshal(settings)
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(raw, &s)
	return s, err
}

// AutoInvestigationsExtension is the auto investigations card. Unlike
// the assistant it holds a worker: the pipeline runs for as long as
// the card is on.
type AutoInvestigationsExtension struct {
	api      *API
	pipeline *autoPipeline
}

// NewAutoInvestigationsExtension returns the extension for registering
// with the extension registry. It takes camera events from the API's
// EventsService and sends notifications through its NotifDispatcher,
// so both must be set on the API before the registry starts.
func NewAutoInvestigationsExtension(a *API) *AutoInvestigationsExtension {
	return &AutoInvestigationsExtension{api: a, pipeline: newAutoPipeline(a)}
}

// Info implements extensions.Extension.
func (e *AutoInvestigationsExtension) Info() extensions.Info {
	return extensions.Info{
		ID:      autoExtensionID,
		Section: defs.ExtensionSectionAIAssistant,
		Name:    "Auto investigations",
		Summary: "The recorder watches its own events, has a small model score each incident, and lets the assistant's model " +
			"open and build an investigation only when the score says it matters. You then confirm or dismiss it. Most incidents " +
			"stop at the score and are only logged. Only events that report more than motion start an incident: a person, a vehicle, " +
			"a doorbell press, a line crossing or tampering. Plain motion never does, and a camera that keeps reporting the same " +
			"thing is scored once, not once for every event. While investigating it can look at a camera live, move it, switch its light, " +
			"sound its siren and speak through a camera; each such act is logged, and a camera it moves goes back by itself. It never deletes, exports, " +
			"or messages anyone but your notification targets. Snapshots and frames it looks at are sent to the provider you connect.",
		Schema: json.RawMessage(autoInvestigationsSchema),
	}
}

// assistantRequirements says whether the assistant is switched on and
// whether a provider connection exists, each with a detail fit for the
// card.
func (e *AutoInvestigationsExtension) assistantRequirements(ctx context.Context) (on, conn defs.ExtensionRequirement) {
	on = defs.ExtensionRequirement{Label: "The AI assistant is on"}
	conn = defs.ExtensionRequirement{Label: "A connection to an AI provider"}
	if e.api.Store == nil || e.api.Vault == nil {
		on.Detail = "The recorder database or key vault is not open."
		conn.Detail = on.Detail
		return on, conn
	}
	enabled, _, err := e.api.aiAssistantSettings(ctx)
	switch {
	case err != nil:
		on.Detail = "The assistant's settings could not be read."
	case !enabled:
		on.Detail = "Switch on the AI assistant above first."
	default:
		on.Met = true
	}
	list, err := e.api.Store.AIConnections.List(ctx)
	switch {
	case err != nil:
		conn.Detail = "The connections could not be read."
	case len(list) == 0:
		conn.Detail = "Connect a provider on the AI assistant card."
	default:
		conn.Met = true
		names := make([]string, 0, len(list))
		for _, c := range list {
			where := "cloud"
			if aiEndpointIsLocal(c.BaseURL) {
				where = "local"
			}
			names = append(names, c.Name+" ("+where+")")
		}
		conn.Detail = strings.Join(names, ", ")
	}
	return on, conn
}

// Requirements implements extensions.Extension.
func (e *AutoInvestigationsExtension) Requirements(ctx context.Context) []defs.ExtensionRequirement {
	on, conn := e.assistantRequirements(ctx)
	return []defs.ExtensionRequirement{on, conn}
}

// Apply implements extensions.Extension. It starts the pipeline, hands
// a running one its new settings, or stops it. It does not wait for
// the pipeline: stopping cancels what is in flight and returns.
func (e *AutoInvestigationsExtension) Apply(_ context.Context, enabled bool, settings map[string]any) error {
	if !enabled {
		e.pipeline.stop()
		return nil
	}
	s, err := autoSettingsFrom(settings)
	if err != nil {
		e.pipeline.stop()
		return fmt.Errorf("the auto investigations settings could not be read: %w", err)
	}
	e.pipeline.start(s)
	return nil
}

// Status implements extensions.Extension.
func (e *AutoInvestigationsExtension) Status(ctx context.Context) defs.ExtensionStatus {
	if e.api.Store == nil {
		return defs.ExtensionStatus{State: defs.ExtensionStateError, Detail: "The recorder database is not open."}
	}
	p := e.pipeline
	running, problem := p.snapshot()
	midnight := startOfDay(p.now(), p.location(ctx))

	incidents, _ := e.api.Store.AIIncidents.CountSince(ctx, midnight)
	cases, _ := e.api.Store.Cases.CountAutoSince(ctx, midnight)
	status := defs.ExtensionStatus{
		State: defs.ExtensionStateRunning,
		Metrics: []defs.ExtensionMetric{
			{Label: "Incidents today", Value: fmt.Sprint(incidents)},
			{Label: "Cases opened today", Value: fmt.Sprint(cases)},
		},
	}
	on, conn := e.assistantRequirements(ctx)
	switch {
	case !on.Met:
		status.State, status.Detail = defs.ExtensionStateNeedsSetup, "Waiting: the AI assistant is switched off, so nothing is triaged."
	case !conn.Met:
		status.State, status.Detail = defs.ExtensionStateNeedsSetup, "No connection to an AI provider."
	case e.api.assistantLacksModel(ctx):
		status.State, status.Detail = defs.ExtensionStateNeedsSetup, aiNoModelDetail
	case !running:
		status.State, status.Detail = defs.ExtensionStateError, "The worker is not running."
	case problem != "":
		status.State, status.Detail = defs.ExtensionStateError, problem
	}
	return status
}

// startOfDay is midnight of t's day in loc.
func startOfDay(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
}

// autoStoppedOutcome and autoRestartOutcome are what the triage log
// says of an incident whose work ended with the worker.
const (
	autoStoppedOutcome = "Auto investigations stopped before this incident was finished."
	autoRestartOutcome = "The recorder restarted before this incident was finished."
)
