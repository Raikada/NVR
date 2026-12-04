package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/elevate"
	"github.com/bluenviron/mediamtx/internal/store"
)

// CloudOutboxEnqueuer mirrors a single method from the cloud_outbox
// repo so this package does not need to import all of internal/store
// just for one call. *store.CloudOutboxRepo satisfies it structurally.
type CloudOutboxEnqueuer interface {
	Insert(ctx context.Context, row *store.CloudOutboxRow) error
}

// maxSteps is the most reports' steps an event's trail holds. A report
// beyond that is counted into a step that is already there.
const maxSteps = 12

// Service is the canonical event entry point. Insert persists a report
// as a new event or joins it to the event it is another report of,
// computes ExpiresAt from event_retention, enqueues a cloud_outbox row,
// and publishes to the bus.
type Service struct {
	events    *store.EventsRepo
	retention *store.EventRetentionRepo
	cloud     CloudOutboxEnqueuer
	bus       *Bus
	now       func() time.Time

	// mu makes "which event does this report belong to" and the write
	// that follows one step. It also guards open.
	mu sync.Mutex
	// open is, per camera, the sighting events that reports may still
	// join. A camera's entry is filled from the store the first time the
	// camera reports in this process, so a restart does not split an
	// event in two.
	open map[string][]openEvent
}

// openEvent is an event that reports may still join.
type openEvent struct {
	elevate.Open
	// lastAny is when the latest report of any kind joined it.
	lastAny time.Time
}

// NewService wires a Service. cloud may be nil; in that case Insert
// skips the cloud_outbox step.
func NewService(
	events *store.EventsRepo,
	retention *store.EventRetentionRepo,
	cloud CloudOutboxEnqueuer,
	bus *Bus,
) *Service {
	return &Service{
		events: events, retention: retention, cloud: cloud, bus: bus,
		now:  func() time.Time { return time.Now().UTC() },
		open: map[string][]openEvent{},
	}
}

// Insert takes one report. A report of a sighting type (motion, person,
// vehicle, animal, object) at a camera that already has an event of the
// same occurrence joins that event (elevate.Join says which): the event
// keeps its id and times, counts the report in its trail, and takes the
// report's type when that is a higher one (motion becomes person). Every
// other report becomes a new event.
//
// *ev is overwritten with the event as stored: ev.ID is the event the
// report became part of, and ev.Change says what happened (Created,
// Repeated or Upgraded). The event is published on the bus for every
// outcome. The cloud outbox gets a row for a new event and for an
// upgrade.
func (s *Service) Insert(ctx context.Context, ev *Event) error {
	if ev.ID == "" {
		ev.ID = uuid.New().String()
	}
	if ev.ReceivedAt.IsZero() {
		ev.ReceivedAt = s.now()
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = ev.ReceivedAt
	}
	keep, err := s.retention.GetEffective(ctx, ev.TypeID)
	if err != nil {
		return err
	}
	step := reportStep(ev)

	if !elevate.Sighting(ev.TypeID) || ev.CameraID == "" {
		return s.create(ctx, ev, step, keep)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	at := ev.ReceivedAt
	var (
		open    []openEvent
		i       int
		verdict elevate.Verdict
		row     *store.Event
		change  Change
	)
	// The second round is for a table that turned out to be behind the
	// store: it is read again and the report is placed again.
	for round := 0; ; round++ {
		open = s.openAt(ctx, ev.CameraID, at)
		candidates := make([]elevate.Open, len(open))
		for k, o := range open {
			candidates[k] = o.Open
		}
		i, verdict = elevate.Join(candidates, ev.TypeID, ev.Label, at)
		if verdict == elevate.New {
			return s.createOpen(ctx, ev, step, keep)
		}

		stored, err := s.events.GetByID(ctx, open[i].ID)
		if errors.Is(err, store.ErrEventNotFound) {
			// The event was deleted: forget it, and the report is a new one.
			s.forget(ev.CameraID, open[i].ID)
			return s.createOpen(ctx, ev, step, keep)
		}
		if err != nil {
			return err
		}
		if stored.TypeID != open[i].TypeID && round == 0 {
			// An earlier join changed the row and failed before the table
			// was told. Deciding from the table could turn a person event
			// into a vehicle one.
			delete(s.open, ev.CameraID)
			continue
		}
		steps, _ := json.Marshal(mergeStep(rowSteps(stored), step))
		join := store.EventJoin{
			ID:        stored.ID,
			At:        at,
			StepsJSON: string(steps),
			Label:     ev.Label,
		}
		// Local detection's report is about a picture taken a moment
		// before it was stored; the footage records need that time. A
		// camera's own time is not on the recorder's clock.
		if ev.Source == "local_detection" && ev.OccurredAt.Before(at) {
			join.From = ev.OccurredAt
		}
		change = Repeated
		if verdict == elevate.Upgrade {
			change = Upgraded
			join.TypeID = ev.TypeID
			join.Source = ev.Source
			join.PayloadJSON = string(ev.PayloadJSON)
			// Counted from when the event began. The store never moves the
			// time earlier: motion is kept longer than a person.
			join.ExpiresAt = stored.ReceivedAt.Add(keep)
		}
		row, err = s.events.Join(ctx, join)
		if errors.Is(err, store.ErrEventNotFound) {
			s.forget(ev.CameraID, open[i].ID)
			return s.createOpen(ctx, ev, step, keep)
		}
		if errors.Is(err, store.ErrEventNamed) && round == 0 {
			delete(s.open, ev.CameraID)
			continue
		}
		if err != nil {
			// The row may have changed all the same: read the camera's
			// open events from the store again before the next report.
			delete(s.open, ev.CameraID)
			return err
		}
		break
	}

	// open is the camera's own slice (openAt stored it), so this changes
	// the table.
	o := &open[i]
	if at.After(o.lastAny) {
		o.lastAny = at
	}
	if verdict == elevate.Upgrade {
		o.TypeID, o.Label, o.Last = row.TypeID, row.Label, at
	} else {
		o.Label = row.Label
		if elevate.Rank(ev.TypeID) >= elevate.Rank(o.TypeID) && at.After(o.Last) {
			o.Last = at
		}
	}

	*ev = *rowToEvent(row)
	ev.Change = change
	if change == Upgraded {
		s.enqueueCloud(ctx, ev)
	}
	s.bus.Publish(*ev)
	return nil
}

// create stores a report as a new event, enqueues the cloud outbox row
// and publishes it.
func (s *Service) create(ctx context.Context, ev *Event, step defs.EventStep, keep time.Duration) error {
	ev.ExpiresAt = ev.ReceivedAt.Add(keep)
	ev.Steps = []defs.EventStep{step}
	ev.Reports = 1
	ev.LastAt = time.Time{}
	ev.UpdatedAt = time.Time{}
	ev.Assistant = nil
	ev.Recognised = nil
	ev.Conversation = nil
	ev.Change = Created
	steps, _ := json.Marshal(ev.Steps)

	row := &store.Event{
		ID:          ev.ID,
		CameraID:    ev.CameraID,
		TypeID:      ev.TypeID,
		Source:      ev.Source,
		OccurredAt:  ev.OccurredAt,
		ReceivedAt:  ev.ReceivedAt,
		Severity:    ev.Severity,
		PayloadJSON: string(ev.PayloadJSON),
		RegionJSON:  string(ev.RegionJSON),
		ExpiresAt:   ev.ExpiresAt,
		Label:       ev.Label,
		StepsJSON:   string(steps),
		Reports:     1,
	}
	if err := s.events.Insert(ctx, row); err != nil {
		return err
	}
	s.enqueueCloud(ctx, ev)
	s.bus.Publish(*ev)
	return nil
}

// createOpen is create for a sighting: the new event is added to the
// camera's open events. s.mu is held.
func (s *Service) createOpen(ctx context.Context, ev *Event, step defs.EventStep, keep time.Duration) error {
	if err := s.create(ctx, ev, step, keep); err != nil {
		return err
	}
	at := ev.ReceivedAt
	s.open[ev.CameraID] = append(s.open[ev.CameraID], openEvent{
		Open:    elevate.Open{ID: ev.ID, TypeID: ev.TypeID, Label: ev.Label, First: at, Last: at},
		lastAny: at,
	})
	return nil
}

// enqueueCloud writes the cloud outbox row of an event as it now is.
// A failure is not fatal: the events table is authoritative.
func (s *Service) enqueueCloud(ctx context.Context, ev *Event) {
	if s.cloud == nil {
		return
	}
	payload, _ := json.Marshal(ev)
	now := s.now()
	_ = s.cloud.Insert(ctx, &store.CloudOutboxRow{
		ID:            uuid.New().String(),
		Kind:          "event",
		PayloadJSON:   string(payload),
		State:         "pending",
		NextAttemptAt: now,
		CreatedAt:     now,
	})
}

// openAt returns the camera's events a report that arrived at `at` may
// still join, after dropping those that are over: an event that began
// elevate.Longest or more ago, or whose latest report of any kind is
// elevate.Quiet or more ago. The first time a camera is asked about, its
// entry is read from the store; a read error means none are open. The
// slice returned is the one kept in the table. s.mu is held.
func (s *Service) openAt(ctx context.Context, cameraID string, at time.Time) []openEvent {
	list, loaded := s.open[cameraID]
	if !loaded {
		rows, err := s.events.OpenSightings(ctx, cameraID, elevate.SightingTypes(), at.Add(-elevate.Longest))
		if err == nil {
			for _, r := range rows {
				last := r.ReceivedAt
				if !r.LastAt.IsZero() {
					last = r.LastAt
				}
				list = append(list, openEvent{
					Open:    elevate.Open{ID: r.ID, TypeID: r.TypeID, Label: r.Label, First: r.ReceivedAt, Last: last},
					lastAny: last,
				})
			}
		}
	}
	kept := list[:0]
	for _, o := range list {
		if at.Sub(o.First) >= elevate.Longest || at.Sub(o.lastAny) >= elevate.Quiet {
			continue
		}
		kept = append(kept, o)
	}
	if kept == nil {
		kept = []openEvent{}
	}
	s.open[cameraID] = kept
	return kept
}

// forget drops an event from a camera's open events. s.mu is held.
func (s *Service) forget(cameraID, eventID string) {
	list := s.open[cameraID]
	kept := list[:0]
	for _, o := range list {
		if o.ID != eventID {
			kept = append(kept, o)
		}
	}
	s.open[cameraID] = kept
}

// Judge attaches the assistant's judgement to an event and publishes it
// with Change Judged. store.ErrEventNotFound when the event is gone.
//
// The trail keeps one step per task: a later judgement of the same task
// replaces the earlier one. The event's Assistant is replaced by a
// notification judgement always, and by a triage judgement only while
// nothing is stored or what is stored is from triage: what the assistant
// said about this one event is never overwritten by an incident's score.
func (s *Service) Judge(ctx context.Context, eventID string, j Judgement) (*Event, error) {
	if eventID == "" {
		return nil, errors.New("judge: an event id is required")
	}
	if j.Task != defs.EventTaskNotification && j.Task != defs.EventTaskTriage && j.Task != defs.EventTaskAlert {
		return nil, fmt.Errorf("judge: unknown task %q", j.Task)
	}
	if strings.TrimSpace(j.Summary) == "" {
		return nil, errors.New("judge: a summary is required")
	}
	at := j.At
	if at.IsZero() {
		at = s.now()
	}
	at = at.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := s.events.GetByID(ctx, eventID)
	if err != nil {
		return nil, err
	}

	text := j.Summary
	if j.Task == defs.EventTaskAlert {
		text = "Raised to an alert. " + j.Summary
	}
	if j.Score != nil {
		text = fmt.Sprintf("Scored %d of 100. %s", *j.Score, j.Summary)
	}
	step := defs.EventStep{
		At: at, By: defs.EventByAssistant, Said: j.Task,
		Model: j.Model, Title: j.Title, Text: text, Urgency: j.Urgency,
	}
	steps := rowSteps(stored)
	replaced := false
	for i := range steps {
		if steps[i].By == defs.EventByAssistant && steps[i].Said == j.Task {
			steps[i] = step
			replaced = true
			break
		}
	}
	if !replaced {
		steps = append(steps, step)
	}
	stepsJSON, _ := json.Marshal(steps)

	assistantJSON := ""
	had := rowAssistant(stored)
	alert := j.Alert || j.Task == defs.EventTaskAlert || (had != nil && had.Alert)
	// A raise never replaces what was said about the event, and a
	// triage score replaces anything but a notification decision.
	if had == nil || (j.Task != defs.EventTaskAlert && (j.Task == defs.EventTaskNotification || had.Task != defs.EventTaskNotification)) {
		raw, _ := json.Marshal(defs.EventAssistant{
			Task: j.Task, Title: j.Title, Summary: j.Summary, Urgency: j.Urgency,
			Score: j.Score, Category: j.Category, Alert: alert, Model: j.Model, At: at,
		})
		assistantJSON = string(raw)
	} else if alert && !had.Alert {
		// What was said about the one event is kept; that an incident it
		// belongs to is worth attention is added to it.
		kept := *had
		kept.Alert = true
		raw, _ := json.Marshal(kept)
		assistantJSON = string(raw)
	}

	row, err := s.events.SetAssistant(ctx, eventID, assistantJSON, string(stepsJSON))
	if err != nil {
		return nil, err
	}
	ev := rowToEvent(row)
	ev.Change = Judged
	s.bus.Publish(*ev)
	return ev, nil
}

// Recognise attaches who or what was recognised to an event and
// publishes it with Change Recognised. store.ErrEventNotFound when the
// event is gone.
//
// Faces, when given, replace the faces already there; a vehicle, when
// given, replaces the vehicle, and a person the person. The trail keeps
// one step per kind of recognition (the same By and Said): a later look
// replaces the earlier one. Such a step is added even to a full trail,
// since an event has at most three of them (face, vehicle, person_look;
// the last only by the assistant). The event's type, severity, label, times, report
// count and the assistant's judgement do not change.
func (s *Service) Recognise(ctx context.Context, eventID string, r Recognition) (*Event, error) {
	if eventID == "" {
		return nil, errors.New("recognise: an event id is required")
	}
	if r.Step.By != defs.EventByFaceRecognition && r.Step.By != defs.EventByAssistant {
		return nil, fmt.Errorf("recognise: a recognition step cannot be by %q", r.Step.By)
	}
	switch r.Step.Said {
	case defs.EventSaidFace, defs.EventSaidVehicle:
	case defs.EventSaidPersonLook:
		if r.Step.By != defs.EventByAssistant {
			return nil, fmt.Errorf("recognise: a %q step cannot be by %q", r.Step.Said, r.Step.By)
		}
	default:
		return nil, fmt.Errorf("recognise: a recognition step cannot say %q", r.Step.Said)
	}
	step := r.Step
	if step.At.IsZero() {
		step.At = s.now()
	}
	step.At = step.At.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := s.events.GetByID(ctx, eventID)
	if err != nil {
		return nil, err
	}

	rec := defs.EventRecognition{}
	if had := rowRecognised(stored); had != nil {
		rec = *had
	}
	if r.Faces != nil {
		rec.Faces = append([]defs.EventFace(nil), r.Faces...)
	}
	if r.Vehicle != nil {
		v := *r.Vehicle
		rec.Vehicle = &v
	}
	if r.Person != nil {
		p := *r.Person
		rec.Person = &p
	}

	recJSON := ""
	if len(rec.Faces) > 0 || rec.Vehicle != nil || rec.Person != nil {
		raw, _ := json.Marshal(rec)
		recJSON = string(raw)
	}

	steps := rowSteps(stored)
	replaced := false
	for i := range steps {
		if steps[i].By == step.By && steps[i].Said == step.Said {
			steps[i] = step
			replaced = true
			break
		}
	}
	if !replaced {
		steps = append(steps, step)
	}
	stepsJSON, _ := json.Marshal(steps)

	row, err := s.events.SetRecognised(ctx, eventID, recJSON, knownOf(rec), plateOf(rec), string(stepsJSON))
	if err != nil {
		return nil, err
	}
	ev := rowToEvent(row)
	ev.Change = Recognised
	s.bus.Publish(*ev)
	return ev, nil
}

// knownOf is the stored list of the profiles an event's recognition
// names for certain enough to search by: every face matched "sure", and
// the vehicle and the person when their match is "sure" or "likely". Each id stands
// between spaces (" id id "); "" when there are none.
func knownOf(rec defs.EventRecognition) string {
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		for _, have := range ids {
			if have == id {
				return
			}
		}
		ids = append(ids, id)
	}
	for _, f := range rec.Faces {
		if f.Match == defs.FaceMatchSure {
			add(f.ProfileID)
		}
	}
	if v := rec.Vehicle; v != nil && (v.Match == defs.VehicleMatchSure || v.Match == defs.VehicleMatchLikely) {
		add(v.ProfileID)
	}
	if p := rec.Person; p != nil && (p.Match == defs.PersonMatchSure || p.Match == defs.PersonMatchLikely) {
		add(p.ProfileID)
	}
	if len(ids) == 0 {
		return ""
	}
	return " " + strings.Join(ids, " ") + " "
}

// plateOf is the plate key read on the event: the vehicle's, when it
// could be read.
func plateOf(rec defs.EventRecognition) string {
	if rec.Vehicle == nil || !rec.Vehicle.PlateReadable {
		return ""
	}
	return rec.Vehicle.Plate
}

// rowRecognised reads a stored event's recognition; nil when there is
// none or it cannot be read.
func rowRecognised(r *store.Event) *defs.EventRecognition {
	if r.RecognisedJSON == "" {
		return nil
	}
	var rec defs.EventRecognition
	if err := json.Unmarshal([]byte(r.RecognisedJSON), &rec); err != nil {
		return nil
	}
	if len(rec.Faces) == 0 && rec.Vehicle == nil && rec.Person == nil {
		return nil
	}
	return &rec
}

// reportStep is the trail entry of the report Insert was given: the
// caller's own when it gave exactly one, otherwise who reported (worked
// out from the source) and the type it said. The time is always the
// recorder's.
func reportStep(ev *Event) defs.EventStep {
	var step defs.EventStep
	if len(ev.Steps) == 1 {
		step = ev.Steps[0]
	}
	if step.By == "" {
		step.By = reporterOf(ev.Source)
		if step.By == defs.EventByCamera {
			step.Source = ev.Source
		}
	}
	if step.Said == "" {
		step.Said = ev.TypeID
	}
	step.At = ev.ReceivedAt
	step.Count = 0
	step.LastAt = nil
	return step
}

// reporterOf says who a report is by, from the event's source. Anything
// that is not one of the recorder's own sources is a camera's channel.
func reporterOf(source string) string {
	switch source {
	case "local_detection":
		return defs.EventByLocalDetection
	case "user":
		return defs.EventByUser
	case store.EventSourceAI:
		return defs.EventByAssistant
	case "health", "recorder":
		return defs.EventByRecorder
	}
	return defs.EventByCamera
}

// mergeStep adds one report's step to a trail. A report whose reporter,
// source, type and label equal a step's is counted into that step;
// otherwise it is appended. A trail that already has maxSteps takes the
// report into the last step by the same reporter (the last report's
// step when that reporter has none).
func mergeStep(steps []defs.EventStep, step defs.EventStep) []defs.EventStep {
	count := func(i int) []defs.EventStep {
		if steps[i].Count < 1 {
			steps[i].Count = 1
		}
		steps[i].Count++
		at := step.At
		steps[i].LastAt = &at
		return steps
	}
	for i := range steps {
		st := steps[i]
		if st.By != defs.EventByAssistant && st.By == step.By && st.Source == step.Source &&
			st.Said == step.Said && st.Label == step.Label {
			return count(i)
		}
	}
	if len(steps) < maxSteps {
		return append(steps, step)
	}
	for i := len(steps) - 1; i >= 0; i-- {
		// A conversation's step is not a report: nothing is counted into it.
		if steps[i].By == step.By && steps[i].Said != defs.EventSaidConversation {
			return count(i)
		}
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].By != defs.EventByAssistant && steps[i].By != defs.EventByFaceRecognition {
			return count(i)
		}
	}
	return append(steps, step)
}

// rowSteps reads a stored event's trail. A row from before the trail
// existed has none, and neither has a row whose column cannot be read:
// then the trail starts with the one report the row itself records.
func rowSteps(r *store.Event) []defs.EventStep {
	var steps []defs.EventStep
	if r.StepsJSON != "" {
		if err := json.Unmarshal([]byte(r.StepsJSON), &steps); err != nil {
			steps = nil
		}
	}
	if len(steps) == 0 {
		first := defs.EventStep{At: r.ReceivedAt, By: reporterOf(r.Source), Said: r.TypeID, Label: r.Label}
		if first.By == defs.EventByCamera {
			first.Source = r.Source
		}
		steps = []defs.EventStep{first}
	}
	return steps
}

// rowAssistant reads a stored event's judgement; nil when there is none
// or it cannot be read.
func rowAssistant(r *store.Event) *defs.EventAssistant {
	if r.AssistantJSON == "" {
		return nil
	}
	var a defs.EventAssistant
	if err := json.Unmarshal([]byte(r.AssistantJSON), &a); err != nil {
		return nil
	}
	return &a
}

// Get fetches an event by id and converts it to the in-memory Event.
func (s *Service) Get(ctx context.Context, id string) (*Event, error) {
	row, err := s.events.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return rowToEvent(row), nil
}

// List paginates events by id DESC. Returns the page and the next cursor.
func (s *Service) List(ctx context.Context, f ListFilter) ([]*Event, string, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	storeFilter := store.ListEventsFilter{
		CameraIDs: f.CameraIDs,
		TypeIDs:   f.TypeIDs,
		Sources:   f.Sources,
		Labels:    f.Labels,
		Known:     f.Known,
		Plate:     f.Plate,
		From:      f.From,
		To:        f.To,
		MinSev:    f.MinSev,
		OnlyUnack: f.OnlyUnack,
		Alerts:    f.Alerts,
		Cursor:    f.Cursor,
		Limit:     f.Limit,
	}
	rows, next, err := s.events.List(ctx, storeFilter)
	if err != nil {
		return nil, "", err
	}
	out := make([]*Event, len(rows))
	for i, r := range rows {
		out[i] = rowToEvent(r)
	}
	return out, next, nil
}

// Acknowledge marks an event acknowledged by userID. Idempotent.
func (s *Service) Acknowledge(ctx context.Context, id, userID string) error {
	if id == "" || userID == "" {
		return errors.New("acknowledge: id and userID required")
	}
	return s.events.Acknowledge(ctx, id, userID)
}

// Subscribe returns a bus subscription. Used by the API SSE handler and
// the notifications dispatcher.
func (s *Service) Subscribe() (<-chan Event, func()) {
	return s.bus.Subscribe()
}

func rowToEvent(r *store.Event) *Event {
	ev := &Event{
		ID:             r.ID,
		CameraID:       r.CameraID,
		TypeID:         r.TypeID,
		Source:         r.Source,
		OccurredAt:     r.OccurredAt,
		ReceivedAt:     r.ReceivedAt,
		Severity:       r.Severity,
		PayloadJSON:    rawJSON(r.PayloadJSON),
		RegionJSON:     rawJSON(r.RegionJSON),
		AcknowledgedAt: r.AcknowledgedAt,
		AcknowledgedBy: r.AcknowledgedBy,
		ExpiresAt:      r.ExpiresAt,
		Label:          r.Label,
		LastAt:         r.LastAt,
		Reports:        r.Reports,
		Assistant:      rowAssistant(r),
		Recognised:     rowRecognised(r),
		Conversation:   rowConversation(r),
		UpdatedAt:      r.UpdatedAt,
	}
	if ev.Reports < 1 {
		ev.Reports = 1
	}
	// Bad JSON in the column reads as no trail, never as an error.
	if r.StepsJSON != "" {
		if err := json.Unmarshal([]byte(r.StepsJSON), &ev.Steps); err != nil {
			ev.Steps = nil
		}
	}
	return ev
}

// AcknowledgeAll acknowledges every matching unacknowledged event
// (Phase A B3). Empty cameraID / zero before = no scoping.
func (s *Service) AcknowledgeAll(ctx context.Context, cameraID string, before time.Time, userID string) (int, error) {
	return s.events.AcknowledgeAll(ctx, cameraID, before, userID)
}

// rawJSON is a stored JSON column as a json.RawMessage: nil when the
// column is empty. An empty, non-nil RawMessage cannot be marshalled, and
// an event read back from the store is published on the bus and
// marshalled by the stream and the cloud outbox.
func rawJSON(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	return json.RawMessage(s)
}
