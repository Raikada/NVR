package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// Migration 0042 on a recorder at 0041 that already has events: they
// survive Up, Down and Up again, and read back with no conversation.
func TestMigrations_EventConversationUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	columns := []string{"conversation_json", "conversation_active"}
	check := func(stage string, there bool) {
		t.Helper()
		cols := eventColumns(t, s)
		for _, c := range columns {
			if cols[c] != there {
				t.Fatalf("%s: events.%s present = %v", stage, c, cols[c])
			}
		}
		// What 0039 and 0041 made stays either way.
		for _, c := range append(append([]string{}, oneEventColumns...), "recognised_json", "known", "plate") {
			if !cols[c] {
				t.Fatalf("%s: events.%s of an earlier migration is gone", stage, c)
			}
		}
		want := 0
		if there {
			want = 1
		}
		var n int
		if err := s.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'events_conversation_active'`).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: the index is there %d times, want %d (err %v)", stage, n, want, err)
		}
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("%s: %d events, want 2 (err %v)", stage, n, err)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 41); err != nil {
		t.Fatalf("down to 0041: %v", err)
	}
	// The recorder as 0041 left it.
	cam := newCamera("mig42-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	const steps = `[{"by":"camera","said":"doorbell"}]`
	const recognised = `{"faces":[{"box":[0,0,1,1],"match":"sure","profile_id":"p1"}]}`
	for _, id := range []string{"ev-a", "ev-b"} {
		if _, err := s.DB.ExecContext(ctx, `
			INSERT INTO events (id, camera_id, type_id, source, occurred_at, received_at, severity, payload_json,
				expires_at, label, reports, steps_json, assistant_json, recognised_json, known, plate)
			VALUES (?, ?, 'doorbell', 'amcrest', ?, ?, 'info', '{"x":1}', ?, '', 2, ?,
				'{"task":"notification","summary":"s","model":"m"}', ?, ' p1 ', 'ABC1234')`,
			id, cam.ID, FormatTime(when), FormatTime(when), FormatTime(when.Add(24*time.Hour)), steps, recognised); err != nil {
			t.Fatalf("insert %s as 0041 has it: %v", id, err)
		}
	}
	check("at 0041", false)

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0042: %v", err)
	}
	check("after 0042", true)
	for _, id := range []string{"ev-a", "ev-b"} {
		e, err := s.Events.GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if e.ConversationJSON != "" {
			t.Fatalf("%s reads with a conversation: %+v", id, e)
		}
		if e.TypeID != "doorbell" || e.Reports != 2 || e.StepsJSON != steps || e.AssistantJSON == "" ||
			e.RecognisedJSON != recognised || e.Known != " p1 " || e.Plate != "ABC1234" || e.PayloadJSON != `{"x":1}` {
			t.Fatalf("%s lost what it had: %+v", id, e)
		}
	}
	if ids, err := s.Events.ActiveConversationIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("rows from before are marked as talking: %v err %v", ids, err)
	}
	// The new columns work on a row from before.
	if _, err := s.Events.SetConversation(ctx, "ev-a", `{"state":"active","lines":[]}`, true, steps); err != nil {
		t.Fatalf("set a conversation on a row from before: %v", err)
	}
	if ids, _ := s.Events.ActiveConversationIDs(ctx); !reflect.DeepEqual(ids, []string{"ev-a"}) {
		t.Fatalf("active: %v", ids)
	}

	if err := goose.DownTo(s.DB, "migrations", 41); err != nil {
		t.Fatalf("down to 0041 again: %v", err)
	}
	check("after going back", false)
	var known, plate string
	var reports int
	if err := s.DB.QueryRowContext(ctx, `SELECT known, plate, reports FROM events WHERE id = 'ev-a'`).Scan(&known, &plate, &reports); err != nil ||
		known != " p1 " || plate != "ABC1234" || reports != 2 {
		t.Fatalf("ev-a after going back: %q %q %d (err %v)", known, plate, reports, err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0042 a second time: %v", err)
	}
	check("after 0042 a second time", true)
	e, err := s.Events.GetByID(ctx, "ev-a")
	if err != nil || e.ConversationJSON != "" || e.RecognisedJSON != recognised {
		t.Fatalf("ev-a after the second up: %+v err %v", e, err)
	}
	if ids, err := s.Events.ActiveConversationIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("active after the second up: %v err %v", ids, err)
	}
}

func TestEvents_SetConversation(t *testing.T) {
	s := mustOpenStore(t)
	ctx := context.Background()
	cam := newCamera("talk-cam")
	mustInsertCamera(t, s, cam)
	when := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	e := newEvent(cam.ID, "doorbell", when)
	e.Severity, e.Label, e.PayloadJSON = "info", "", `{"x":1}`
	e.StepsJSON = `[{"by":"camera","said":"doorbell"}]`
	mustInsertEvent(t, s, e)
	other := newEvent(cam.ID, "person", when.Add(time.Minute))
	mustInsertEvent(t, s, other)
	if _, err := s.Events.SetAssistant(ctx, e.ID, `{"task":"notification","summary":"s","model":"m"}`, e.StepsJSON); err != nil {
		t.Fatalf("set assistant: %v", err)
	}
	if _, err := s.Events.SetRecognised(ctx, e.ID, `{"faces":[{"box":[0,0,1,1],"match":"unknown"}]}`, " p1 ", "ABC1234", e.StepsJSON); err != nil {
		t.Fatalf("set recognised: %v", err)
	}
	before, _ := s.Events.GetByID(ctx, e.ID)
	if before.ConversationJSON != "" {
		t.Fatalf("a new event has a conversation: %+v", before)
	}
	if ids, err := s.Events.ActiveConversationIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("active before any conversation: %v err %v", ids, err)
	}

	conv := `{"state":"active","started_by":"doorbell","lines":[{"by":"assistant","text":"Hello."}]}`
	steps := `[{"by":"camera","said":"doorbell"},{"by":"assistant","said":"conversation"}]`
	got, err := s.Events.SetConversation(ctx, e.ID, conv, true, steps)
	if err != nil {
		t.Fatalf("set conversation: %v", err)
	}
	if got.ConversationJSON != conv || got.StepsJSON != steps {
		t.Fatalf("stored: %+v", got)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("updated_at not set")
	}
	// Nothing else moved.
	got.ConversationJSON, got.StepsJSON, got.UpdatedAt = "", before.StepsJSON, before.UpdatedAt
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("SetConversation changed more than its own columns:\n got  %+v\n want %+v", got, before)
	}
	if read, _ := s.Events.GetByID(ctx, e.ID); read.ConversationJSON != conv {
		t.Fatalf("read back: %+v", read)
	}
	if list, _, err := s.Events.List(ctx, ListEventsFilter{}); err != nil || len(list) != 2 {
		t.Fatalf("list: %d err %v", len(list), err)
	} else {
		for _, l := range list {
			if want := map[string]string{e.ID: conv, other.ID: ""}[l.ID]; l.ConversationJSON != want {
				t.Fatalf("list reads %s with conversation %q", l.ID, l.ConversationJSON)
			}
		}
	}
	if ids, err := s.Events.ActiveConversationIDs(ctx); err != nil || !reflect.DeepEqual(ids, []string{e.ID}) {
		t.Fatalf("active while talking: %v err %v", ids, err)
	}

	// A second conversation going on at the same time is listed too.
	if _, err := s.Events.SetConversation(ctx, other.ID, conv, true, ""); err != nil {
		t.Fatalf("second conversation: %v", err)
	}
	if ids, _ := s.Events.ActiveConversationIDs(ctx); len(ids) != 2 {
		t.Fatalf("two are talking, listed: %v", ids)
	}

	// Ended: the text stays, the mark goes.
	ended := strings.Replace(conv, `"active"`, `"ended"`, 1)
	got, err = s.Events.SetConversation(ctx, e.ID, ended, false, steps)
	if err != nil || got.ConversationJSON != ended {
		t.Fatalf("ended: %+v err %v", got, err)
	}
	if ids, _ := s.Events.ActiveConversationIDs(ctx); !reflect.DeepEqual(ids, []string{other.ID}) {
		t.Fatalf("active after one ended: %v", ids)
	}

	// Empty clears.
	got, err = s.Events.SetConversation(ctx, other.ID, "", false, "")
	if err != nil || got.ConversationJSON != "" {
		t.Fatalf("cleared: %+v err %v", got, err)
	}
	if ids, _ := s.Events.ActiveConversationIDs(ctx); len(ids) != 0 {
		t.Fatalf("active after all ended: %v", ids)
	}
	if _, err := s.Events.SetConversation(ctx, "missing", conv, true, steps); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("missing event: %v", err)
	}
}

func TestAIConvVoiceKind(t *testing.T) {
	if AIConvVoice != "voice" {
		t.Fatalf("AIConvVoice = %q", AIConvVoice)
	}
	// ai_conversations.kind is free text: a voice conversation is stored
	// without a migration.
	s := mustOpenStore(t)
	ctx := context.Background()
	c := &AIConversation{ID: "conv-voice", Kind: AIConvVoice}
	if err := s.AIConversations.Insert(ctx, c); err != nil {
		t.Fatalf("insert a voice conversation: %v", err)
	}
	got, err := s.AIConversations.Get(ctx, "conv-voice")
	if err != nil || got.Kind != AIConvVoice {
		t.Fatalf("read back: %+v err %v", got, err)
	}
}
