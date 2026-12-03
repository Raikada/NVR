// Package events owns the canonical CameraEvent shape, the in-process
// bus that fans new events out to subscribers (notification dispatcher,
// snapshot fetcher, clip linker, SSE stream, cloud_outbox enqueuer), and
// the service that persists, materializes expires_at, and exposes
// list/ack/delete-expired operations to the API and retention sweepers.
//
// An event is one occurrence at one camera. The first report of it
// creates the row; later reports of the same occurrence (the camera's
// own motion or person report, local detection's finding, the
// assistant's judgement, a recognised face, vehicle or person) update that row
// and are published on the same bus, marked with what changed
// (Event.Change).
package events

import (
	"encoding/json"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
)

// Event is the canonical in-memory shape used across the event pipeline.
// It mirrors the store.Event row but uses json.RawMessage for the JSON
// blobs to avoid reparse on the bus path.
type Event struct {
	ID             string
	CameraID       string
	TypeID         string
	Source         string
	OccurredAt     time.Time
	ReceivedAt     time.Time
	Severity       string
	PayloadJSON    json.RawMessage
	RegionJSON     json.RawMessage
	AcknowledgedAt time.Time
	AcknowledgedBy string
	ExpiresAt      time.Time

	// Label is the specific thing the event is about, in the detector's
	// word ("dog", "backpack"); empty when the type says it all.
	Label string
	// LastAt is when the latest report joined the event (the recorder's
	// clock); zero while it stands for one report.
	LastAt time.Time
	// Reports is how many reports the event stands for.
	Reports int
	// Steps is the event's trail, oldest first: who said what about it.
	// A caller of Insert may give exactly one step to describe its own
	// report (local detection does); otherwise Insert writes it.
	// Subscribers of the bus must not change it.
	Steps []defs.EventStep
	// Assistant is what the assistant made of the event; nil until it
	// judged it.
	Assistant *defs.EventAssistant
	// Recognised is who and what was recognised on the event; nil when
	// nothing was.
	Recognised *defs.EventRecognition
	// Conversation is the spoken conversation held on the event, as
	// text; nil when nobody was spoken with.
	Conversation *defs.EventConversation
	// UpdatedAt is zero when the event never changed after it was stored.
	UpdatedAt time.Time
	// Change says what this message on the bus, or the event Insert
	// handed back, is about. It is not stored.
	Change Change
}

// Change says what a message on the bus, or the event Insert hands back, is about.
type Change string

// The changes.
const (
	Created  Change = ""         // a new event (the zero value: old publishers and tests keep working)
	Upgraded Change = "upgraded" // a report gave it a higher type (motion -> person)
	Repeated Change = "repeated" // another report joined; the type did not change
	Judged   Change = "judged"   // the assistant's judgement was attached
	// Recognised: a face, a vehicle or a person was recognised and attached. It is
	// not a report: nobody notifies, triages, investigates or takes a
	// picture because of it. The event stream sends it so that a client
	// can show the name.
	Recognised Change = "recognised"
	// Talked: the spoken conversation on the event changed. It is not a
	// report either: nobody notifies, triages, investigates, takes a
	// picture or starts another conversation because of it. The event
	// stream sends it so that a client can show what was said.
	Talked Change = "talked"
)

// FirstBy reports whether exactly one report in the trail is by `by`
// (a defs.EventBy* value): the report just inserted was that reporter's first.
func (e *Event) FirstBy(by string) bool {
	n := 0
	for _, s := range e.Steps {
		if s.By != by {
			continue
		}
		if s.Count > 1 {
			n += s.Count
		} else {
			n++
		}
	}
	return n == 1
}

// Judgement is what the assistant made of an event.
type Judgement struct {
	Task     string // defs.EventTaskNotification | defs.EventTaskTriage
	Model    string
	Title    string
	Summary  string // required
	Urgency  string
	Score    *int
	Category string
	// Alert: the event is worth the owner's attention. Once true on an
	// event it stays true, whatever a later judgement says.
	Alert bool
	At    time.Time // zero: now
}

// Recognition is what was recognised on an event.
type Recognition struct {
	Faces   []defs.EventFace   // nil: leave the faces as they are; non-nil: replace them
	Vehicle *defs.EventVehicle // nil: leave the vehicle as it is
	Person  *defs.EventPerson  // nil: leave it as it is
	// Step is the trail entry: By, Said, Label, Score, Model and Text are
	// the caller's. By is face_recognition or assistant, Said face,
	// vehicle or person_look (that one by the assistant only). At zero = now.
	Step defs.EventStep
}

// ListFilter is the typed filter accepted by Service.List, mapped 1:1
// onto store.ListEventsFilter inside the service.
type ListFilter struct {
	CameraIDs []string
	TypeIDs   []string
	Sources   []string
	Labels    []string // exact labels, such as "dog"; empty = any
	Known     string   // one profile id: events that person or vehicle was recognised on
	Plate     string   // a plate key (A-Z, 0-9) or part of one
	From, To  time.Time
	MinSev    string
	OnlyUnack bool
	// Alerts: only what belongs in alerts once the assistant reviews
	// events (store.ListEventsFilter.Alerts).
	Alerts bool
	Cursor string
	Limit  int
}
