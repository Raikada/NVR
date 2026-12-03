package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// tableColumns returns the names of the columns of a table.
func tableColumns(t *testing.T, s *Store, table string) map[string]bool {
	t.Helper()
	rows, err := s.DB.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("table info of %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[name] = true
	}
	return out
}

// Migration 0043 on a recorder at 0042 that already has a chat and a
// profile: both survive Up, Down and Up again; the chat becomes a kept,
// live conversation without a title, and the profile is confirmed.
func TestMigrations_AssistantHomeUpAndDown(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	newTables := []string{"ai_chat_pictures", "ai_questions", "ai_approvals"}
	newIndexes := []string{
		"idx_ai_conversations_kept", "idx_ai_chat_pictures_conv", "idx_ai_questions_state", "idx_ai_questions_topic",
		"idx_ai_approvals_state", "idx_ai_approvals_conv", "ai_profiles_trust",
	}
	conversationColumns := []string{"title", "title_by", "live", "last_message_at"}
	profileColumns := []string{
		"trust", "seen_count", "seen_days", "first_seen_at", "last_seen_at", "last_seen_day", "last_seen_camera",
		"confirmed_at", "confirmed_by",
	}
	check := func(stage string, there bool) {
		t.Helper()
		want := 0
		if there {
			want = 1
		}
		for _, name := range append(append([]string{}, newTables...), newIndexes...) {
			var n int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n); err != nil || n != want {
				t.Fatalf("%s: %s is there %d times, want %d (err %v)", stage, name, n, want, err)
			}
		}
		cols := tableColumns(t, s, "ai_conversations")
		for _, c := range conversationColumns {
			if cols[c] != there {
				t.Fatalf("%s: ai_conversations.%s present = %v", stage, c, cols[c])
			}
		}
		if !cols["kept_json"] || !cols["updated_at"] {
			t.Fatalf("%s: a column of 0040 is gone from ai_conversations", stage)
		}
		cols = tableColumns(t, s, "ai_profiles")
		for _, c := range profileColumns {
			if cols[c] != there {
				t.Fatalf("%s: ai_profiles.%s present = %v", stage, c, cols[c])
			}
		}
		if !cols["plate_key"] || !cols["written_by_json"] {
			t.Fatalf("%s: a column of 0041 is gone from ai_profiles", stage)
		}
		// What was there before stays either way.
		for table, n := range map[string]int{"ai_conversations": 1, "ai_messages": 2, "ai_tool_calls": 1, "ai_profiles": 1, "ai_profile_pictures": 1} {
			var got int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&got); err != nil || got != n {
				t.Fatalf("%s: %s has %d rows, want %d (err %v)", stage, table, got, n, err)
			}
		}
		var triggers int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'`).Scan(&triggers); err != nil || triggers != 0 {
			t.Fatalf("%s: %d triggers (err %v)", stage, triggers, err)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 42); err != nil {
		t.Fatalf("down to 0042: %v", err)
	}
	// The recorder as v1.21.0 left it: one chat with a question, an
	// answer and a tool call, and one person with a picture.
	when := FormatTime(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
	for _, q := range []string{
		`INSERT INTO ai_conversations (id, kind, state, task, user_id, role, connection_id, model, turn, next_seq,
			turn_ended, input_tokens, output_tokens, created_at, updated_at)
		 VALUES ('old-chat', 'chat', 'idle', 'copilot', 'u1', 'admin', 'conn-1', 'm', 1, 3, 'answered', 700, 90, ?1, ?1)`,
		`INSERT INTO ai_messages (conversation_id, seq, turn, role, text, created_at)
		 VALUES ('old-chat', 1, 1, 'user', 'who was at the gate?', ?1)`,
		`INSERT INTO ai_messages (conversation_id, seq, turn, role, text, replay, created_at)
		 VALUES ('old-chat', 2, 1, 'assistant', 'Nobody since noon.', 'r', ?1)`,
		`INSERT INTO ai_tool_calls (conversation_id, seq, position, call_id, name, input_json, state, outcome)
		 VALUES ('old-chat', 2, 0, 'c1', 'search_events', '{}', 'finished', 'ok')`,
		`INSERT INTO ai_profiles (id, kind, name, description, written_by_json, created_at, updated_at)
		 VALUES ('old-person', 'person', 'Makayla', 'lives here', '{"kind":"user","id":"u1"}', ?1, ?1)`,
		`INSERT INTO ai_profile_pictures (id, profile_id, path, width, height, size_bytes, source, created_at)
		 VALUES ('old-pic', 'old-person', 'old-person/old-pic.jpg', 10, 10, 100, 'upload', ?1)`,
	} {
		if _, err := s.DB.ExecContext(ctx, q, when); err != nil {
			t.Fatalf("insert as 0042 has it: %v\n%s", err, q)
		}
	}
	check("at 0042", false)

	defaults := func(stage string) {
		t.Helper()
		c := mustGetAIConversation(t, s, "old-chat")
		if c.Title != "" || c.TitleBy != "" || !c.Live || !c.LastMessageAt.IsZero() {
			t.Fatalf("%s: the old chat reads title %q by %q live %v last message %v", stage, c.Title, c.TitleBy, c.Live, c.LastMessageAt)
		}
		if c.Turn != 1 || c.NextSeq != 3 || c.InputTokens != 700 || c.OutputTokens != 90 || c.TurnEnded != AITurnAnswered {
			t.Fatalf("%s: the old chat lost what it had: %+v", stage, c)
		}
		kept, err := s.AIConversations.ListKept(ctx, "u1", "admin")
		if err != nil || len(kept) != 1 || kept[0].ID != "old-chat" {
			t.Fatalf("%s: the old chat is not listed as kept: %+v err %v", stage, kept, err)
		}
		p, err := s.AIProfiles.Get(ctx, "old-person")
		if err != nil {
			t.Fatalf("%s: get the old profile: %v", stage, err)
		}
		if p.Trust != "confirmed" || p.SeenCount != 0 || p.SeenDays != 0 || !p.FirstSeenAt.IsZero() || !p.LastSeenAt.IsZero() ||
			p.LastSeenDay != "" || p.LastSeenCamera != "" || !p.ConfirmedAt.IsZero() || p.ConfirmedBy != "" {
			t.Fatalf("%s: the old profile's new columns: %+v", stage, p)
		}
		if p.Name != "Makayla" || p.Description != "lives here" {
			t.Fatalf("%s: the old profile lost what it had: %+v", stage, p)
		}
		if ok, err := s.AIProfiles.Confirm(ctx, "old-person", "u1", time.Now()); err != nil || ok {
			t.Fatalf("%s: a profile from before is not confirmed already: ok %v err %v", stage, ok, err)
		}
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0043: %v", err)
	}
	check("after 0043", true)
	defaults("after 0043")

	// The new tables and columns work on what was there before.
	if _, err := s.AIConversations.AddPictures(ctx, "old-chat", 1, -1, [][]byte{[]byte("jpeg")}); err != nil {
		t.Fatalf("add a picture to the old chat: %v", err)
	}
	if _, err := s.AIConversations.SetTitle(ctx, "old-chat", "Gate", AITitlePerson); err != nil {
		t.Fatalf("title the old chat: %v", err)
	}
	if err := s.AIQuestions.Insert(ctx, &AIQuestion{Text: "Who is this?", Topic: "who:old-person", AskedBy: "watch:m"}); err != nil {
		t.Fatalf("insert a question: %v", err)
	}
	if err := s.AIApprovals.Insert(ctx, &AIApproval{
		Action: AIApprovalInstall, ModelID: "sface", Reason: "r", ConversationID: "old-chat", AskedBy: "copilot:m",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("insert a request: %v", err)
	}
	if _, err := s.AIProfiles.Seen(ctx, "old-person", time.Now(), "2026-12-03", "cam"); err != nil {
		t.Fatalf("count a sighting of the old profile: %v", err)
	}
	// The checks of the schema hold.
	for _, q := range []string{
		`UPDATE ai_profiles SET trust = 'certain'`,
		`INSERT INTO ai_questions (id, state, text, topic, asked_by, asked_at) VALUES ('x', 'maybe', 't', 't', 'a', 'now')`,
		`INSERT INTO ai_questions (id, state, text, about_kind, topic, asked_by, asked_at) VALUES ('x', 'open', 't', 'weather', 't', 'a', 'now')`,
		`INSERT INTO ai_approvals (id, action, model_id, reason, state, conversation_id, asked_by, asked_at, expires_at)
		 VALUES ('x', 'reboot', 'm', 'r', 'pending', 'c', 'a', 'now', 'later')`,
		`INSERT INTO ai_approvals (id, action, model_id, reason, state, conversation_id, asked_by, asked_at, expires_at)
		 VALUES ('x', 'install_model', 'm', 'r', 'approved', 'c', 'a', 'now', 'later')`,
		`INSERT INTO ai_chat_pictures (id, conversation_id, seq, position, idx, jpeg, created_at) VALUES ('x', 'no-such', 1, -1, 0, x'00', 'now')`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err == nil {
			t.Fatalf("the schema accepted: %s", q)
		}
	}

	if err := goose.DownTo(s.DB, "migrations", 42); err != nil {
		t.Fatalf("down to 0042 again: %v", err)
	}
	check("after going back", false)
	var text string
	if err := s.DB.QueryRowContext(ctx, `SELECT text FROM ai_messages WHERE conversation_id = 'old-chat' AND seq = 2`).Scan(&text); err != nil || text != "Nobody since noon." {
		t.Fatalf("the old answer after going back: %q (err %v)", text, err)
	}

	if err := goose.Up(s.DB, "migrations"); err != nil {
		t.Fatalf("apply 0043 a second time: %v", err)
	}
	check("after 0043 a second time", true)
	defaults("after 0043 a second time")
	for _, table := range newTables {
		var n int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s after the second up: %d rows (err %v)", table, n, err)
		}
	}
}
