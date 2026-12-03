package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/bluenviron/mediamtx/internal/defs"
)

type memStore struct {
	rows map[string]struct {
		enabled bool
		json    string
	}
}

func (m *memStore) GetExtension(_ context.Context, id string) (bool, string, bool, error) {
	r, ok := m.rows[id]
	return r.enabled, r.json, ok, nil
}

func (m *memStore) PutExtension(_ context.Context, id string, enabled bool, settingsJSON string) error {
	if m.rows == nil {
		m.rows = map[string]struct {
			enabled bool
			json    string
		}{}
	}
	m.rows[id] = struct {
		enabled bool
		json    string
	}{enabled, settingsJSON}
	return nil
}

type fakeExt struct {
	id      string
	section defs.ExtensionSection
	schema  string
	ready   bool

	applied  int
	enabled  bool
	settings map[string]any
}

func (f *fakeExt) Info() Info {
	return Info{ID: f.id, Section: f.section, Name: "Fake " + f.id, Summary: "A test feature.", Schema: json.RawMessage(f.schema)}
}

func (f *fakeExt) Requirements(context.Context) []defs.ExtensionRequirement {
	return []defs.ExtensionRequirement{{Label: "A connection", Met: f.ready}}
}

func (f *fakeExt) Apply(_ context.Context, enabled bool, settings map[string]any) error {
	f.applied++
	f.enabled, f.settings = enabled, settings
	return nil
}

func (f *fakeExt) Status(context.Context) defs.ExtensionStatus {
	return defs.ExtensionStatus{State: defs.ExtensionStateRunning}
}

const fakeSchema = `{
  "type": "object",
  "x-order": ["mode", "cap", "name", "notify"],
  "required": ["mode"],
  "properties": {
    "mode": {"type": "string", "title": "Mode", "enum": ["fast", "careful"], "default": "fast"},
    "cap": {"type": "number", "title": "Daily cap", "minimum": 0, "maximum": 100, "default": 5},
    "name": {"type": "string", "maxLength": 8},
    "notify": {"type": "boolean", "default": false}
  }
}`

func ptr[T any](v T) *T { return &v }

func TestRegistryLifecycle(t *testing.T) {
	ctx := context.Background()
	st := &memStore{}
	reg := NewRegistry(st)
	ai := &fakeExt{id: "ai", section: defs.ExtensionSectionAIAssistant, schema: fakeSchema}
	det := &fakeExt{id: "detect", section: defs.ExtensionSectionDetection, schema: fakeSchema, ready: true}
	if err := reg.Register(ai); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(det); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(det); err == nil {
		t.Fatal("registering an id twice should fail")
	}
	if err := reg.Register(&fakeExt{id: "bad", section: defs.ExtensionSectionSearch, schema: `{"type":"object","properties":{"x":{"type":"object"}}}`}); err == nil {
		t.Fatal("a schema with a nested object should be refused")
	}

	list, err := reg.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "detect" || list[1].ID != "ai" {
		t.Fatalf("page order wrong: %+v", list)
	}
	// Never touched: off, defaults filled.
	if list[1].Enabled || list[1].Status.State != defs.ExtensionStateOff || list[1].Settings["mode"] != "fast" {
		t.Fatalf("fresh extension: %+v", list[1])
	}

	// Cannot switch on while a requirement is unmet; settings in the
	// same request are not saved either.
	_, _, err = reg.Update(ctx, "ai", defs.ExtensionUpdate{Enabled: ptr(true), Settings: map[string]any{"cap": 9.0}})
	if !errors.Is(err, ErrRequirements) {
		t.Fatalf("err %v, want requirements", err)
	}
	if len(st.rows) != 0 || ai.applied != 0 {
		t.Fatal("a refused update must change nothing")
	}

	ai.ready = true
	got, change, err := reg.Update(ctx, "ai", defs.ExtensionUpdate{Enabled: ptr(true), Settings: map[string]any{"cap": 9.0}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Status.State != defs.ExtensionStateRunning || got.Settings["cap"] != 9.0 {
		t.Fatalf("after enable: %+v", got)
	}
	if change.Enabled == nil || !*change.Enabled || len(change.Settings) != 1 || change.Settings[0] != "cap" {
		t.Fatalf("change: %+v", change)
	}
	if !ai.enabled || ai.settings["cap"] != 9.0 || ai.settings["mode"] != "fast" {
		t.Fatalf("applied: %v %v", ai.enabled, ai.settings)
	}

	// Same values again: nothing changes, nothing is applied.
	before := ai.applied
	_, change, err = reg.Update(ctx, "ai", defs.ExtensionUpdate{Enabled: ptr(true), Settings: map[string]any{"cap": 9}})
	if err != nil || change.Enabled != nil || len(change.Settings) != 0 || ai.applied != before {
		t.Fatalf("no-op update: err %v change %+v", err, change)
	}

	// Invalid settings.
	for name, s := range map[string]map[string]any{
		"unknown":      {"nope": 1},
		"wrong type":   {"notify": "yes"},
		"out of range": {"cap": 500.0},
		"not a choice": {"mode": "slow"},
		"too long":     {"name": "much too long"},
	} {
		if _, _, err := reg.Update(ctx, "ai", defs.ExtensionUpdate{Settings: s}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v", name, err)
		}
	}

	// null puts a setting back to its default.
	got, change, err = reg.Update(ctx, "ai", defs.ExtensionUpdate{Settings: map[string]any{"cap": nil, "name": "porch"}})
	if err != nil || got.Settings["cap"] != 5.0 || len(change.Settings) != 2 {
		t.Fatalf("reset: err %v settings %v change %+v", err, got.Settings, change)
	}

	// A restart applies what is stored.
	reg2 := NewRegistry(st)
	ai2 := &fakeExt{id: "ai", section: defs.ExtensionSectionAIAssistant, schema: fakeSchema, ready: true}
	if err := reg2.Register(ai2); err != nil {
		t.Fatal(err)
	}
	reg2.Start(ctx)
	if !ai2.enabled || ai2.settings["cap"] != 5.0 {
		t.Fatalf("after restart: %v %v", ai2.enabled, ai2.settings)
	}
	reg2.Stop(ctx)
	if ai2.enabled {
		t.Fatal("stop should switch the extension off")
	}
	if g, _ := reg2.Get(ctx, "ai"); !g.Enabled {
		t.Fatal("stop must not change what is stored")
	}

	if _, _, err := reg.Update(ctx, "ghost", defs.ExtensionUpdate{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err %v", err)
	}
}
