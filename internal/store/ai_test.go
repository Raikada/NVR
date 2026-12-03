package store

import (
	"context"
	"errors"
	"testing"
)

func TestAIConnections(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	c := &AIConnection{ID: "c1", Name: "Claude", Provider: "anthropic", KeyCiphertext: []byte{1, 2}, KeyNonce: []byte{3}, KeyLast4: "wxyz"}
	if err := s.AIConnections.Insert(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConnections.Rename(ctx, "c1", "Main"); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConnections.ReplaceKey(ctx, "c1", []byte{9}, []byte{8}, "abcd"); err != nil {
		t.Fatal(err)
	}
	got, err := s.AIConnections.Get(ctx, "c1")
	if err != nil || got.Name != "Main" || got.KeyLast4 != "abcd" || got.KeyCiphertext[0] != 9 {
		t.Fatalf("got %+v err %v", got, err)
	}
	// A connection added without a model has none.
	if got.DefaultModel != "" {
		t.Fatalf("want no model, got %q", got.DefaultModel)
	}

	// The model picked when a connection is added is kept, and a
	// connection may have no key at all.
	local := &AIConnection{
		ID: "c2", Name: "Ollama", Provider: "ollama", BaseURL: "http://192.168.1.50:11434/v1",
		KeyCiphertext: []byte{}, KeyNonce: []byte{7}, DefaultModel: "llava:13b",
	}
	if err := s.AIConnections.Insert(ctx, local); err != nil {
		t.Fatal(err)
	}
	got, err = s.AIConnections.Get(ctx, "c2")
	if err != nil || got.Provider != "ollama" || got.BaseURL != local.BaseURL || got.KeyLast4 != "" ||
		got.DefaultModel != "llava:13b" {
		t.Fatalf("got %+v err %v", got, err)
	}
	// Replacing the key or the name leaves the model alone.
	if err := s.AIConnections.ReplaceKey(ctx, "c2", []byte{1}, []byte{2}, "wxyz"); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConnections.Rename(ctx, "c2", "Garage box"); err != nil {
		t.Fatal(err)
	}
	list, err := s.AIConnections.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list %d err %v", len(list), err)
	}
	if list[1].ID != "c2" || list[1].DefaultModel != "llava:13b" {
		t.Fatalf("listed %+v", list[1])
	}
	if err := s.AIConnections.Delete(ctx, "c2"); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConnections.Delete(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AIConnections.Delete(ctx, "c1"); !errors.Is(err, ErrAIConnectionNotFound) {
		t.Fatalf("second delete: %v", err)
	}

	if st, _ := s.Extensions.Get(ctx, "ai"); st != nil {
		t.Fatal("unset extension should be nil")
	}
	if err := s.Extensions.Put(ctx, "ai", true, `{"a":1}`); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Extensions.Get(ctx, "ai"); st == nil || !st.Enabled || st.SettingsJSON != `{"a":1}` {
		t.Fatalf("extension %+v", st)
	}
}

// The table still has the column a released version (v1.17.3) kept a
// second model in. Nothing uses it now: a connection that version
// wrote, with something in the column, still loads, and a new
// connection is stored without naming the column.
func TestAIConnectionsLeaveTheOldSecondModelColumnAlone(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	const column = "triage_model"

	// As v1.17.3 wrote it.
	if _, err := s.DB.ExecContext(ctx, `
		INSERT INTO ai_connections (id, name, provider, base_url, key_ciphertext, key_nonce, key_last4,
			default_model, `+column+`, created_at, updated_at)
		VALUES ('old', 'OpenAI', 'openai', 'https://api.openai.com/v1', x'0102', x'03', 'wxyz', 'big', 'little', ?, ?)`,
		Now(), Now()); err != nil {
		t.Fatal(err)
	}
	got, err := s.AIConnections.Get(ctx, "old")
	if err != nil || got.Name != "OpenAI" || got.Provider != "openai" || got.DefaultModel != "big" || got.KeyLast4 != "wxyz" {
		t.Fatalf("a connection from v1.17.3 did not load: %+v err %v", got, err)
	}

	if err := s.AIConnections.Insert(ctx, &AIConnection{
		ID: "new", Name: "Claude", Provider: "anthropic", KeyCiphertext: []byte{1}, KeyNonce: []byte{2}, DefaultModel: "claude-opus-5-5",
	}); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := s.DB.QueryRowContext(ctx, `SELECT `+column+` FROM ai_connections WHERE id = 'new'`).Scan(&left); err != nil || left != "" {
		t.Fatalf("the unused column of a new connection: %q err %v", left, err)
	}
	// Changing the old connection does not touch what is in the column.
	if err := s.AIConnections.Rename(ctx, "old", "Work"); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT `+column+` FROM ai_connections WHERE id = 'old'`).Scan(&left); err != nil || left != "little" {
		t.Fatalf("the unused column of the old connection: %q err %v", left, err)
	}
	list, err := s.AIConnections.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list %d err %v", len(list), err)
	}
}
