package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

// conversationStepTitle is the title of a conversation's trail step.
const conversationStepTitle = "Conversation"

// Converse stores the conversation held on an event, whole: what is
// given replaces what was stored. It keeps one trail step for it and
// tells the bus with Change Talked. The event's type, severity, label,
// times, report count, recognition and judgement do not change.
// store.ErrEventNotFound when the event is gone.
//
// Times are stored in UTC. A line's text is cut to
// defs.EventConversationMaxLineText characters, and of more than
// defs.EventConversationMaxLines lines the newest are kept. An ended
// conversation without an end time ends now; one that is still going on
// has no end time and no reason.
func (s *Service) Converse(ctx context.Context, eventID string, c defs.EventConversation) (*Event, error) {
	if eventID == "" {
		return nil, errors.New("converse: an event id is required")
	}
	c, err := s.cleanConversation(c)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := s.events.GetByID(ctx, eventID)
	if err != nil {
		return nil, err
	}
	return s.storeConversation(ctx, stored, c)
}

// InsertConversing stores a new event that begins with a conversation,
// such as the `talk` event of a conversation the recorder starts with
// words of its own. The event and its conversation are written in one
// step, so a failure leaves nothing behind and nobody is told of an
// event without its conversation. The event is always a new one: it is
// never joined to an open sighting. It is published with Change Created
// and gets its cloud outbox row, as Insert does; the conversation is
// checked and cut as Converse does.
//
// *ev is overwritten with the event as stored.
func (s *Service) InsertConversing(ctx context.Context, ev *Event, c defs.EventConversation) error {
	c, err := s.cleanConversation(c)
	if err != nil {
		return err
	}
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
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	steps := []defs.EventStep{reportStep(ev), conversationStep(c)}
	stepsJSON, _ := json.Marshal(steps)
	expires := ev.ReceivedAt.Add(keep)

	row := &store.Event{
		ID:               ev.ID,
		CameraID:         ev.CameraID,
		TypeID:           ev.TypeID,
		Source:           ev.Source,
		OccurredAt:       ev.OccurredAt,
		ReceivedAt:       ev.ReceivedAt,
		Severity:         ev.Severity,
		PayloadJSON:      string(ev.PayloadJSON),
		RegionJSON:       string(ev.RegionJSON),
		ExpiresAt:        expires,
		Label:            ev.Label,
		StepsJSON:        string(stepsJSON),
		Reports:          1,
		ConversationJSON: string(raw),
	}
	if err := s.events.InsertConversing(ctx, row, c.State == defs.ConversationActive); err != nil {
		return err
	}
	ev.ExpiresAt = expires
	ev.Steps = steps
	ev.Reports = 1
	ev.LastAt = time.Time{}
	ev.UpdatedAt = time.Time{}
	ev.Assistant = nil
	ev.Recognised = nil
	ev.Conversation = &c
	ev.Change = Created
	s.enqueueCloud(ctx, ev)
	s.bus.Publish(*ev)
	return nil
}

// conversationStep is the trail step of a conversation as it stands.
func conversationStep(c defs.EventConversation) defs.EventStep {
	return defs.EventStep{
		At: c.StartedAt, By: defs.EventByAssistant, Said: defs.EventSaidConversation,
		Model: c.Model, Title: conversationStepTitle, Text: conversationStepText(c),
	}
}

// CloseConversations ends every conversation still marked as going on
// (state ended, Ended = why, EndedAt = now) and tells the bus about each.
// The recorder calls it once when it starts. One event failing does not
// stop the others: closed counts those that were ended, and err says
// what went wrong with the rest.
func (s *Service) CloseConversations(ctx context.Context, why string) (closed int, err error) {
	ids, err := s.events.ActiveConversationIDs(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, id := range ids {
		ok, cerr := s.closeConversation(ctx, id, why)
		if cerr != nil {
			errs = append(errs, fmt.Errorf("close the conversation on event %s: %w", id, cerr))
			continue
		}
		if ok {
			closed++
		}
	}
	return closed, errors.Join(errs...)
}

// closeConversation ends one event's conversation if it is still going
// on. false, nil when there was nothing to end: the event is gone, or
// another call ended it in the meantime.
func (s *Service) closeConversation(ctx context.Context, eventID, why string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := s.events.GetByID(ctx, eventID)
	if errors.Is(err, store.ErrEventNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c := rowConversation(stored)
	if c == nil || c.State != defs.ConversationActive {
		// The mark says a conversation is going on and the row does not:
		// only the mark is put right, and nobody is told.
		_, err := s.events.SetConversation(ctx, eventID, stored.ConversationJSON, false, stored.StepsJSON)
		if errors.Is(err, store.ErrEventNotFound) {
			err = nil
		}
		return false, err
	}
	now := s.now().UTC()
	c.State = defs.ConversationEnded
	c.Ended = why
	c.EndedAt = &now
	if _, err := s.storeConversation(ctx, stored, *c); err != nil {
		if errors.Is(err, store.ErrEventNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// cleanConversation checks a conversation and returns it as it is
// stored. It never changes what the caller's slice holds.
func (s *Service) cleanConversation(c defs.EventConversation) (defs.EventConversation, error) {
	if c.State != defs.ConversationActive && c.State != defs.ConversationEnded {
		return c, fmt.Errorf("converse: unknown state %q", c.State)
	}
	switch c.StartedBy {
	case defs.ConversationByDoorbell, defs.ConversationByAssistant, defs.ConversationByOperator:
	default:
		return c, fmt.Errorf("converse: a conversation cannot be started by %q", c.StartedBy)
	}
	if c.StartedAt.IsZero() {
		return c, errors.New("converse: the time the conversation started is required")
	}
	c.StartedAt = c.StartedAt.UTC()

	lines := make([]defs.EventConversationLine, 0, len(c.Lines))
	for i, l := range c.Lines {
		switch l.By {
		case defs.ConversationLineVisitor, defs.ConversationLineAssistant, defs.ConversationLineToldOwner:
		default:
			return c, fmt.Errorf("converse: line %d cannot be by %q", i+1, l.By)
		}
		l.Text = strings.TrimSpace(l.Text)
		if l.Text == "" {
			return c, fmt.Errorf("converse: line %d has no text", i+1)
		}
		if r := []rune(l.Text); len(r) > defs.EventConversationMaxLineText {
			l.Text = string(r[:defs.EventConversationMaxLineText])
		}
		l.At = l.At.UTC()
		lines = append(lines, l)
	}
	if len(lines) > defs.EventConversationMaxLines {
		lines = lines[len(lines)-defs.EventConversationMaxLines:]
	}
	c.Lines = lines

	if c.State == defs.ConversationActive {
		c.EndedAt = nil
		c.Ended = ""
		return c, nil
	}
	at := s.now()
	if c.EndedAt != nil && !c.EndedAt.IsZero() {
		at = *c.EndedAt
	}
	at = at.UTC()
	c.EndedAt = &at
	return c, nil
}

// storeConversation writes a checked conversation on a stored event with
// its trail step and publishes the event. s.mu is held.
func (s *Service) storeConversation(ctx context.Context, stored *store.Event, c defs.EventConversation) (*Event, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	step := conversationStep(c)
	// One step for the conversation, replaced on every call. It is added
	// even to a full trail: an event has at most one.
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

	row, err := s.events.SetConversation(ctx, stored.ID, string(raw), c.State == defs.ConversationActive, string(stepsJSON))
	if err != nil {
		return nil, err
	}
	ev := rowToEvent(row)
	ev.Change = Talked
	s.bus.Publish(*ev)
	return ev, nil
}

// conversationStepText is what a conversation's trail step says.
func conversationStepText(c defs.EventConversation) string {
	if c.State == defs.ConversationActive {
		return "Talking with the visitor."
	}
	answered := false
	for _, l := range c.Lines {
		if l.By == defs.ConversationLineVisitor {
			answered = true
			break
		}
	}
	if !answered {
		return "Spoke to the visitor; nobody answered."
	}
	var d time.Duration
	if c.EndedAt != nil {
		d = c.EndedAt.Sub(c.StartedAt)
	}
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("Talked with the visitor for %d s.", int(math.Round(d.Seconds())))
}

// rowConversation reads a stored event's conversation; nil when there is
// none or it cannot be read. Its lines are never nil.
func rowConversation(r *store.Event) *defs.EventConversation {
	if r.ConversationJSON == "" {
		return nil
	}
	var c defs.EventConversation
	if err := json.Unmarshal([]byte(r.ConversationJSON), &c); err != nil {
		return nil
	}
	if c.State == "" {
		return nil
	}
	if c.Lines == nil {
		c.Lines = []defs.EventConversationLine{}
	}
	return &c
}
