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
	// A connection added without models has none.
	if got.DefaultModel != "" || got.TriageModel != "" {
		t.Fatalf("want no models, got %q and %q", got.DefaultModel, got.TriageModel)
	}

	// The models picked when a connection is added are kept, and a
	// connection may have no key at all.
	local := &AIConnection{
		ID: "c2", Name: "Ollama", Provider: "ollama", BaseURL: "http://192.168.1.50:11434/v1",
		KeyCiphertext: []byte{}, KeyNonce: []byte{7}, DefaultModel: "llava:13b", TriageModel: "llava:7b",
	}
	if err := s.AIConnections.Insert(ctx, local); err != nil {
		t.Fatal(err)
	}
	got, err = s.AIConnections.Get(ctx, "c2")
	if err != nil || got.Provider != "ollama" || got.BaseURL != local.BaseURL || got.KeyLast4 != "" ||
		got.DefaultModel != "llava:13b" || got.TriageModel != "llava:7b" {
		t.Fatalf("got %+v err %v", got, err)
	}
	// Replacing the key or the name leaves the models alone.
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
	if list[1].ID != "c2" || list[1].DefaultModel != "llava:13b" || list[1].TriageModel != "llava:7b" {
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
