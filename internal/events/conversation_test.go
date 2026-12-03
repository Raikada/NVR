package events

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

// talk is a conversation that began sec seconds after oneT0 with the
// given lines, written "by: text".
func talk(state string, sec int, lines ...string) defs.EventConversation {
	start := oneT0.Add(time.Duration(sec) * time.Second)
	c := defs.EventConversation{
		State: state, StartedBy: defs.ConversationByDoorbell, StartedAt: start, Model: "claude-haiku-5-5",
	}
	for i, l := range lines {
		by, text, _ := strings.Cut(l, ": ")
		c.Lines = append(c.Lines, defs.EventConversationLine{
			At: start.Add(time.Duration(i+1) * time.Second), By: by, Text: text,
		})
	}
	return c
}

// conversationSteps counts the trail's conversation steps and returns the last.
func conversationSteps(steps []defs.EventStep) (n int, last defs.EventStep) {
	for _, s := range steps {
		if s.By == defs.EventByAssistant && s.Said == defs.EventSaidConversation {
			n++
			last = s
		}
	}
	return n, last
}

func TestConverse(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "doorbell", "amcrest", "", 0)
	// The event already has a judgement and a recognition.
	if _, err := h.svc.Judge(ctx, ev.ID, Judgement{Task: defs.EventTaskNotification, Model: "m", Title: "Visitor", Summary: "Someone rang."}); err != nil {
		t.Fatalf("judge: %v", err)
	}
	if _, err := h.svc.Recognise(ctx, ev.ID, Recognition{
		Faces: []defs.EventFace{{Match: defs.FaceMatchSure, ProfileID: "p-mak", Name: "Makayla", Similarity: 0.7}},
		Step:  defs.EventStep{By: defs.EventByFaceRecognition, Said: defs.EventSaidFace, Label: "Makayla"},
	}); err != nil {
		t.Fatalf("recognise: %v", err)
	}
	before, err := h.svc.Get(ctx, ev.ID)
	if err != nil || before.Conversation != nil {
		t.Fatalf("before any conversation: %+v err %v", before, err)
	}
	h.published()

	// Going on: one line by the assistant so far. The caller's zone is
	// not UTC; what is stored is.
	zone := time.FixedZone("west", -6*3600)
	c := talk(defs.ConversationActive, 2, "assistant: Hello, who is it?")
	c.StartedAt = c.StartedAt.In(zone)
	c.Lines[0].At = c.Lines[0].At.In(zone)
	h.now = oneT0.Add(4 * time.Second)
	got, err := h.svc.Converse(ctx, ev.ID, c)
	if err != nil {
		t.Fatalf("converse: %v", err)
	}
	if got.Change != Talked || got.Conversation == nil {
		t.Fatalf("handed back: change %q conversation %+v", got.Change, got.Conversation)
	}
	gc := got.Conversation
	if gc.State != defs.ConversationActive || gc.StartedBy != defs.ConversationByDoorbell || gc.EndedAt != nil || gc.Ended != "" ||
		gc.Model != "claude-haiku-5-5" || len(gc.Lines) != 1 || gc.Lines[0].Text != "Hello, who is it?" {
		t.Fatalf("stored conversation: %+v", gc)
	}
	if gc.StartedAt.Location() != time.UTC || !gc.StartedAt.Equal(oneT0.Add(2*time.Second)) || gc.Lines[0].At.Location() != time.UTC {
		t.Fatalf("times are not stored in UTC: %v %v", gc.StartedAt, gc.Lines[0].At)
	}
	n, step := conversationSteps(got.Steps)
	if n != 1 || step.Title != "Conversation" || step.Text != "Talking with the visitor." ||
		step.Model != "claude-haiku-5-5" || !step.At.Equal(oneT0.Add(2*time.Second)) {
		t.Fatalf("%d conversation steps, last %+v", n, step)
	}
	if want := "camera/doorbell, assistant/notification, face_recognition/face/Makayla, assistant/conversation"; trail(got.Steps) != want {
		t.Fatalf("trail: %s", trail(got.Steps))
	}
	// The bus was told, with the conversation filled in.
	pub := h.published()
	if len(pub) != 1 || pub[0].Change != Talked || pub[0].ID != ev.ID || pub[0].Conversation == nil ||
		len(pub[0].Conversation.Lines) != 1 || pub[0].Conversation.State != defs.ConversationActive {
		t.Fatalf("published: %+v", pub)
	}
	// Nothing else on the event changed.
	if got.TypeID != before.TypeID || got.Severity != before.Severity || got.Label != before.Label ||
		got.Reports != before.Reports || !got.OccurredAt.Equal(before.OccurredAt) || !got.ReceivedAt.Equal(before.ReceivedAt) ||
		!got.LastAt.Equal(before.LastAt) || !got.ExpiresAt.Equal(before.ExpiresAt) || got.Source != before.Source ||
		string(got.PayloadJSON) != string(before.PayloadJSON) ||
		!reflect.DeepEqual(got.Recognised, before.Recognised) || !reflect.DeepEqual(got.Assistant, before.Assistant) {
		t.Fatalf("Converse changed more than the conversation:\n got  %+v\n want %+v", got, before)
	}
	row, _ := h.st.Events.GetByID(ctx, ev.ID)
	if row.Known != " p-mak " {
		t.Fatalf("the recognised profiles changed: %q", row.Known)
	}
	if ids, _ := h.st.Events.ActiveConversationIDs(ctx); !reflect.DeepEqual(ids, []string{ev.ID}) {
		t.Fatalf("marked as going on: %v", ids)
	}

	// Called again with more lines: what is given replaces what was
	// stored, and the trail still has one conversation step.
	c = talk(defs.ConversationActive, 2, "assistant: Hello, who is it?", "visitor: A parcel for you.", "told_owner: A courier has a parcel.")
	got, err = h.svc.Converse(ctx, ev.ID, c)
	if err != nil || len(got.Conversation.Lines) != 3 || got.Conversation.Lines[2].By != defs.ConversationLineToldOwner {
		t.Fatalf("second call: %+v err %v", got, err)
	}
	if n, step := conversationSteps(got.Steps); n != 1 || step.Text != "Talking with the visitor." || len(got.Steps) != 4 {
		t.Fatalf("after the second call: %d conversation steps of %d, %+v", n, len(got.Steps), step)
	}

	// Ended with an end time: the step says how long it took, rounded.
	c.State, c.Ended = defs.ConversationEnded, defs.ConversationEndedGoodbye
	end := c.StartedAt.Add(41600 * time.Millisecond)
	c.EndedAt = &end
	got, err = h.svc.Converse(ctx, ev.ID, c)
	if err != nil {
		t.Fatalf("ended: %v", err)
	}
	gc = got.Conversation
	if gc.State != defs.ConversationEnded || gc.Ended != defs.ConversationEndedGoodbye || gc.EndedAt == nil || !gc.EndedAt.Equal(end) {
		t.Fatalf("ended conversation: %+v", gc)
	}
	if n, step := conversationSteps(got.Steps); n != 1 || step.Text != "Talked with the visitor for 42 s." || len(got.Steps) != 4 {
		t.Fatalf("after the end: %d conversation steps, %+v", n, step)
	}
	if ids, _ := h.st.Events.ActiveConversationIDs(ctx); len(ids) != 0 {
		t.Fatalf("still marked as going on: %v", ids)
	}
	if changes(h.published()) != "talked talked" {
		t.Fatal("every call tells the bus once")
	}

	// Read anywhere, the conversation is filled in.
	read, err := h.svc.Get(ctx, ev.ID)
	if err != nil || read.Conversation == nil || len(read.Conversation.Lines) != 3 || read.Change != Created {
		t.Fatalf("get: %+v err %v", read, err)
	}
	list, _, err := h.svc.List(ctx, ListFilter{})
	if err != nil || len(list) != 1 || list[0].Conversation == nil || list[0].Conversation.State != defs.ConversationEnded {
		t.Fatalf("list: %+v err %v", list, err)
	}
	// It is the wire shape: lines are a list, never null.
	raw, _ := json.Marshal(read.Conversation)
	if !strings.Contains(string(raw), `"started_by":"doorbell"`) || !strings.Contains(string(raw), `"ended":"goodbye"`) {
		t.Fatalf("wire shape: %s", raw)
	}
}

// What the trail step says when the conversation is over.
func TestConverse_StepText(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "doorbell", "amcrest", "", 0)

	// Ended without an end time: it ends now.
	h.now = oneT0.Add(20 * time.Second)
	c := talk(defs.ConversationEnded, 5, "assistant: Hello?", "assistant: Is anybody there?")
	c.Ended = defs.ConversationEndedSilence
	got, err := h.svc.Converse(ctx, ev.ID, c)
	if err != nil {
		t.Fatalf("converse: %v", err)
	}
	if got.Conversation.EndedAt == nil || !got.Conversation.EndedAt.Equal(h.now) {
		t.Fatalf("an ended conversation without an end time ends now: %+v", got.Conversation)
	}
	if _, step := conversationSteps(got.Steps); step.Text != "Spoke to the visitor; nobody answered." {
		t.Fatalf("nobody answered: %q", step.Text)
	}

	// No lines at all is nobody answering too, and lines are never null.
	c = talk(defs.ConversationEnded, 5)
	got, err = h.svc.Converse(ctx, ev.ID, c)
	if err != nil || got.Conversation.Lines == nil || len(got.Conversation.Lines) != 0 {
		t.Fatalf("no lines: %+v err %v", got, err)
	}
	if raw, _ := json.Marshal(got.Conversation); !strings.Contains(string(raw), `"lines":[]`) {
		t.Fatalf("lines must be a list: %s", raw)
	}
	if _, step := conversationSteps(got.Steps); step.Text != "Spoke to the visitor; nobody answered." {
		t.Fatalf("no lines: %q", step.Text)
	}

	// The visitor spoke: the length, from start to end.
	c = talk(defs.ConversationEnded, 5, "assistant: Hello?", "visitor: Hi.")
	got, err = h.svc.Converse(ctx, ev.ID, c)
	if err != nil {
		t.Fatalf("converse: %v", err)
	}
	if _, step := conversationSteps(got.Steps); step.Text != "Talked with the visitor for 15 s." {
		t.Fatalf("answered: %q", step.Text)
	}

	// An end before the start counts as no time, not as a negative one.
	early := c.StartedAt.Add(-time.Minute)
	c.EndedAt = &early
	got, _ = h.svc.Converse(ctx, ev.ID, c)
	if _, step := conversationSteps(got.Steps); step.Text != "Talked with the visitor for 0 s." {
		t.Fatalf("end before start: %q", step.Text)
	}

	// Going on again (a new conversation on the same event): the end is gone.
	c = talk(defs.ConversationActive, 60, "assistant: Hello again.")
	c.EndedAt, c.Ended = &early, defs.ConversationEndedGoodbye
	got, err = h.svc.Converse(ctx, ev.ID, c)
	if err != nil || got.Conversation.EndedAt != nil || got.Conversation.Ended != "" {
		t.Fatalf("a conversation going on has no end: %+v err %v", got.Conversation, err)
	}
	if n, step := conversationSteps(got.Steps); n != 1 || step.Text != "Talking with the visitor." || !step.At.Equal(oneT0.Add(60*time.Second)) {
		t.Fatalf("going on again: %d steps, %+v", n, step)
	}
}

func TestConverse_Caps(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "doorbell", "amcrest", "", 0)

	c := talk(defs.ConversationActive, 1)
	for i := 0; i < defs.EventConversationMaxLines+5; i++ {
		c.Lines = append(c.Lines, defs.EventConversationLine{
			At: oneT0.Add(time.Duration(i) * time.Second), By: defs.ConversationLineVisitor, Text: "line " + itoa(i),
		})
	}
	// Characters, not bytes: "é" is two bytes.
	c.Lines[len(c.Lines)-1].Text = "  " + strings.Repeat("é", defs.EventConversationMaxLineText+40) + "  "
	given := len(c.Lines)
	got, err := h.svc.Converse(ctx, ev.ID, c)
	if err != nil {
		t.Fatalf("converse: %v", err)
	}
	lines := got.Conversation.Lines
	if len(lines) != defs.EventConversationMaxLines {
		t.Fatalf("%d lines kept, want %d", len(lines), defs.EventConversationMaxLines)
	}
	if lines[0].Text != "line 5" {
		t.Fatalf("the newest lines are kept; the first kept is %q", lines[0].Text)
	}
	last := lines[len(lines)-1].Text
	if []rune(last)[0] != 'é' || len([]rune(last)) != defs.EventConversationMaxLineText {
		t.Fatalf("the long line has %d characters", len([]rune(last)))
	}
	// The caller's own lines are untouched.
	if len(c.Lines) != given || c.Lines[0].Text != "line 0" || !strings.HasPrefix(c.Lines[given-1].Text, "  ") {
		t.Fatal("Converse changed the caller's lines")
	}
}

func TestConverse_Errors(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "doorbell", "amcrest", "", 0)
	h.published()
	good := func() defs.EventConversation {
		return talk(defs.ConversationActive, 1, "assistant: Hello.", "visitor: Hi.")
	}

	if _, err := h.svc.Converse(ctx, "", good()); err == nil {
		t.Error("no event id was accepted")
	}
	if _, err := h.svc.Converse(ctx, "missing", good()); !errors.Is(err, store.ErrEventNotFound) {
		t.Errorf("missing event: %v", err)
	}
	for name, change := range map[string]func(c *defs.EventConversation){
		"no state":          func(c *defs.EventConversation) { c.State = "" },
		"unknown state":     func(c *defs.EventConversation) { c.State = "paused" },
		"no starter":        func(c *defs.EventConversation) { c.StartedBy = "" },
		"unknown starter":   func(c *defs.EventConversation) { c.StartedBy = "visitor" },
		"no start time":     func(c *defs.EventConversation) { c.StartedAt = time.Time{} },
		"line by nobody":    func(c *defs.EventConversation) { c.Lines[1].By = "" },
		"line by a tool":    func(c *defs.EventConversation) { c.Lines[1].By = "tool" },
		"line without text": func(c *defs.EventConversation) { c.Lines[0].Text = "" },
		"line of spaces":    func(c *defs.EventConversation) { c.Lines[0].Text = " \n\t" },
	} {
		c := good()
		change(&c)
		if _, err := h.svc.Converse(ctx, ev.ID, c); err == nil {
			t.Errorf("%s: accepted", name)
		} else if errors.Is(err, store.ErrEventNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A refused conversation stores nothing and tells nobody.
	if got, _ := h.svc.Get(ctx, ev.ID); got.Conversation != nil || len(got.Steps) != 1 {
		t.Errorf("a refused conversation was stored: %+v", got)
	}
	if pub := h.published(); len(pub) != 0 {
		t.Errorf("a refused conversation was published: %s", changes(pub))
	}
	// Every allowed value is accepted.
	for _, by := range []string{defs.ConversationByDoorbell, defs.ConversationByAssistant, defs.ConversationByOperator} {
		c := good()
		c.StartedBy = by
		if got, err := h.svc.Converse(ctx, ev.ID, c); err != nil || got.Conversation.StartedBy != by {
			t.Errorf("started by %s: %v", by, err)
		}
	}
}

// The conversation step is added to a trail that is already full, and
// later reports are never counted into it.
func TestConverse_FullTrail(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	ev := h.report("cam-1", "object", store.EventSourceAI, "label0", 0)
	var steps []defs.EventStep
	for i := 0; i < maxSteps; i++ {
		steps = append(steps, defs.EventStep{At: oneT0, By: defs.EventByCamera, Source: "amcrest", Said: "object", Label: "label" + itoa(i)})
	}
	raw, _ := json.Marshal(steps)
	if _, err := h.st.Events.SetAssistant(ctx, ev.ID, "", string(raw)); err != nil {
		t.Fatalf("fill the trail: %v", err)
	}

	got, err := h.svc.Converse(ctx, ev.ID, talk(defs.ConversationActive, 1, "assistant: Hello."))
	if err != nil || len(got.Steps) != maxSteps+1 || got.Steps[maxSteps].Said != defs.EventSaidConversation {
		t.Fatalf("conversation step on a full trail: %d steps, err %v", len(got.Steps), err)
	}
	got, err = h.svc.Converse(ctx, ev.ID, talk(defs.ConversationEnded, 1, "assistant: Hello.", "visitor: Hi."))
	if err != nil || len(got.Steps) != maxSteps+1 {
		t.Fatalf("replaced on a full trail: %d steps, err %v", len(got.Steps), err)
	}

	// A report by the assistant itself is the same reporter as the
	// conversation step, and still is not counted into it.
	rep := &Event{CameraID: "cam-1", TypeID: "object", Source: store.EventSourceAI, Label: "label0", OccurredAt: oneT0.Add(30 * time.Second), ReceivedAt: oneT0.Add(30 * time.Second)}
	h.now = rep.ReceivedAt
	if err := h.svc.Insert(ctx, rep); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if rep.ID != ev.ID || len(rep.Steps) != maxSteps+1 {
		t.Fatalf("the report did not join: %s, %d steps", rep.ID, len(rep.Steps))
	}
	if rep.Steps[maxSteps].Count != 0 || rep.Steps[maxSteps-1].Count != 2 {
		t.Fatalf("where the report was counted: %s", trail(rep.Steps))
	}
	// The join left the conversation alone.
	if rep.Conversation == nil || rep.Conversation.State != defs.ConversationEnded || rep.Change != Repeated {
		t.Fatalf("after a join: %+v change %q", rep.Conversation, rep.Change)
	}
}

func TestCloseConversations(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	going := h.report("cam-1", "doorbell", "amcrest", "", 0)
	going2 := h.report("cam-2", "doorbell", "amcrest", "", 1)
	over := h.report("cam-1", "doorbell", "amcrest", "", 400)
	none := h.report("cam-2", "person", "local_detection", "person", 401)
	if going.ID == over.ID || going2.ID == none.ID {
		t.Fatal("the test needs four events")
	}
	mustConverse := func(id string, c defs.EventConversation) {
		t.Helper()
		if _, err := h.svc.Converse(ctx, id, c); err != nil {
			t.Fatalf("converse on %s: %v", id, err)
		}
	}
	mustConverse(going.ID, talk(defs.ConversationActive, 2, "assistant: Hello.", "visitor: Hi."))
	mustConverse(going2.ID, talk(defs.ConversationActive, 3, "assistant: Hello."))
	ended := talk(defs.ConversationEnded, 402, "assistant: Hello.", "visitor: Bye.")
	ended.Ended = defs.ConversationEndedGoodbye
	endedAt := ended.StartedAt.Add(9 * time.Second)
	ended.EndedAt = &endedAt
	mustConverse(over.ID, ended)
	overBefore, _ := h.st.Events.GetByID(ctx, over.ID)
	noneBefore, _ := h.st.Events.GetByID(ctx, none.ID)
	h.published()

	// The recorder starts again.
	h.restart()
	h.now = oneT0.Add(600 * time.Second)
	closed, err := h.svc.CloseConversations(ctx, defs.ConversationEndedRestart)
	if err != nil || closed != 2 {
		t.Fatalf("closed %d, err %v; want 2", closed, err)
	}
	for id, wantText := range map[string]string{
		going.ID:  "Talked with the visitor for 598 s.",
		going2.ID: "Spoke to the visitor; nobody answered.",
	} {
		got, _ := h.svc.Get(ctx, id)
		c := got.Conversation
		if c == nil || c.State != defs.ConversationEnded || c.Ended != defs.ConversationEndedRestart ||
			c.EndedAt == nil || !c.EndedAt.Equal(h.now) || c.StartedBy != defs.ConversationByDoorbell {
			t.Fatalf("%s after closing: %+v", id, c)
		}
		if n, step := conversationSteps(got.Steps); n != 1 || step.Text != wantText {
			t.Fatalf("%s: %d conversation steps, %q", id, n, step.Text)
		}
	}
	if got, _ := h.svc.Get(ctx, going.ID); len(got.Conversation.Lines) != 2 {
		t.Fatalf("closing lost lines: %+v", got.Conversation)
	}
	// The bus was told about each, and about nothing else.
	pub := h.published()
	told := map[string]bool{}
	for _, p := range pub {
		if p.Change != Talked || p.Conversation == nil || p.Conversation.State != defs.ConversationEnded {
			t.Fatalf("published: %+v", p)
		}
		told[p.ID] = true
	}
	if len(pub) != 2 || !told[going.ID] || !told[going2.ID] {
		t.Fatalf("the bus got %d messages: %v", len(pub), told)
	}
	// Only the ones going on changed.
	if now, _ := h.st.Events.GetByID(ctx, over.ID); !reflect.DeepEqual(now, overBefore) {
		t.Fatalf("an ended conversation was changed:\n got  %+v\n want %+v", now, overBefore)
	}
	if now, _ := h.st.Events.GetByID(ctx, none.ID); !reflect.DeepEqual(now, noneBefore) {
		t.Fatalf("an event without a conversation was changed: %+v", now)
	}

	// A second call closes nothing.
	closed, err = h.svc.CloseConversations(ctx, defs.ConversationEndedRestart)
	if err != nil || closed != 0 || len(h.published()) != 0 {
		t.Fatalf("second call: closed %d, err %v", closed, err)
	}
	if got, _ := h.svc.Get(ctx, going.ID); !got.Conversation.EndedAt.Equal(oneT0.Add(600 * time.Second)) {
		t.Fatal("the second call changed the end time")
	}
}

// A row marked as talking whose conversation cannot be read, or says it
// is over: the mark is put right, nothing is counted and nobody is told.
func TestCloseConversations_MarkWithoutAConversation(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	bad := h.report("cam-1", "doorbell", "amcrest", "", 0)
	stale := h.report("cam-2", "doorbell", "amcrest", "", 1)
	if _, err := h.st.Events.SetConversation(ctx, bad.ID, `{not json`, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.Events.SetConversation(ctx, stale.ID, `{"state":"ended","started_by":"doorbell","lines":[]}`, true, ""); err != nil {
		t.Fatal(err)
	}
	h.published()
	if got, err := h.svc.Get(ctx, bad.ID); err != nil || got.Conversation != nil {
		t.Fatalf("a conversation that cannot be read reads as none: %+v err %v", got, err)
	}

	closed, err := h.svc.CloseConversations(ctx, defs.ConversationEndedRestart)
	if err != nil || closed != 0 {
		t.Fatalf("closed %d, err %v", closed, err)
	}
	if ids, _ := h.st.Events.ActiveConversationIDs(ctx); len(ids) != 0 {
		t.Fatalf("still marked: %v", ids)
	}
	if pub := h.published(); len(pub) != 0 {
		t.Fatalf("published: %s", changes(pub))
	}
	if row, _ := h.st.Events.GetByID(ctx, stale.ID); !strings.Contains(row.ConversationJSON, `"ended"`) {
		t.Fatalf("the stored conversation was changed: %s", row.ConversationJSON)
	}
}

// A new event never carries a conversation, whatever the caller put in.
func TestInsert_NewEventHasNoConversation(t *testing.T) {
	h := newOneHarness(t)
	c := talk(defs.ConversationActive, 0, "assistant: Hello.")
	ev := &Event{CameraID: "cam-1", TypeID: "doorbell", Source: "amcrest", ReceivedAt: oneT0, OccurredAt: oneT0, Conversation: &c}
	if err := h.svc.Insert(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if ev.Conversation != nil {
		t.Fatal("Insert kept the caller's conversation")
	}
	if pub := h.published(); len(pub) != 1 || pub[0].Conversation != nil {
		t.Fatalf("published: %+v", pub)
	}
}

// An event that begins with a conversation is stored whole in one step:
// one Created on the bus, with the conversation and its trail step.
func TestInsertConversing(t *testing.T) {
	h := newOneHarness(t)
	ctx := context.Background()
	c := talk(defs.ConversationActive, 0)
	c.StartedBy = defs.ConversationByOperator
	ev := &Event{CameraID: "cam-1", TypeID: "talk", Source: "ai", ReceivedAt: oneT0, OccurredAt: oneT0}
	if err := h.svc.InsertConversing(ctx, ev, c); err != nil {
		t.Fatal(err)
	}
	pub := h.published()
	if len(pub) != 1 || pub[0].Change != Created || pub[0].Conversation == nil {
		t.Fatalf("published: %+v", pub)
	}
	got, err := h.svc.Get(ctx, ev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Conversation == nil || got.Conversation.State != defs.ConversationActive || got.Conversation.StartedBy != defs.ConversationByOperator {
		t.Fatalf("stored conversation: %+v", got.Conversation)
	}
	if n, _ := conversationSteps(got.Steps); n != 1 || len(got.Steps) != 2 {
		t.Fatalf("trail: %+v", got.Steps)
	}
	// It is marked as going on, so a restart ends it.
	closed, err := h.svc.CloseConversations(ctx, defs.ConversationEndedRestart)
	if err != nil || closed != 1 {
		t.Fatalf("closed %d, err %v", closed, err)
	}

	// A conversation that cannot be stored leaves no event behind.
	bad := talk(defs.ConversationActive, 0)
	bad.StartedBy = "nobody"
	ev2 := &Event{ID: "ev-bad", CameraID: "cam-1", TypeID: "talk", Source: "ai", ReceivedAt: oneT0, OccurredAt: oneT0}
	if err := h.svc.InsertConversing(ctx, ev2, bad); err == nil {
		t.Fatal("a conversation started by nobody was stored")
	}
	if _, err := h.svc.Get(ctx, "ev-bad"); !errors.Is(err, store.ErrEventNotFound) {
		t.Fatalf("the event of a refused conversation: %v", err)
	}
	// A start whose time ran out stores nothing and tells nobody.
	h.published()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	ev3 := &Event{ID: "ev-late", CameraID: "cam-1", TypeID: "talk", Source: "ai", ReceivedAt: oneT0, OccurredAt: oneT0}
	if err := h.svc.InsertConversing(gone, ev3, c); err == nil {
		t.Fatal("stored after the start's time ran out")
	}
	if _, err := h.svc.Get(ctx, "ev-late"); !errors.Is(err, store.ErrEventNotFound) {
		t.Fatalf("the event of a start that ran out of time: %v", err)
	}
	if pub := h.published(); len(pub) != 0 {
		t.Fatalf("published for a start that failed: %+v", pub)
	}
}
