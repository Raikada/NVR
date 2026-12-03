// Package extensions is the registry of optional features built into
// the recorder. Each one is compiled in, starts off, and is switched
// on and set up from the client's Extensions page. There is no add-on
// runtime: an extension is Go code in this binary that registers
// itself here.
package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/bluenviron/mediamtx/internal/defs"
)

// Extension is one optional feature.
type Extension interface {
	// Info describes the extension. It does not change while the
	// recorder runs.
	Info() Info
	// Requirements reports what the extension needs and whether this
	// server has it. An extension cannot be switched on until all are
	// met.
	Requirements(ctx context.Context) []defs.ExtensionRequirement
	// Apply starts, stops or reconfigures the extension. It is called
	// at startup with the stored state and after every change. It
	// must not block on the work the extension does.
	Apply(ctx context.Context, enabled bool, settings map[string]any) error
	// Status reports what the extension is doing and its usage.
	Status(ctx context.Context) defs.ExtensionStatus
}

// Info is the fixed description of an extension.
type Info struct {
	ID      string
	Section defs.ExtensionSection
	Name    string
	Summary string
	// Schema is the JSON Schema of the settings (see Schema).
	Schema json.RawMessage
}

// Store keeps which extensions are on and their settings.
type Store interface {
	GetExtension(ctx context.Context, id string) (enabled bool, settingsJSON string, found bool, err error)
	PutExtension(ctx context.Context, id string, enabled bool, settingsJSON string) error
}

// Errors a caller can tell apart.
var (
	ErrNotFound       = errors.New("extension not found")
	ErrInvalid        = errors.New("invalid extension settings")
	ErrRequirements   = errors.New("extension requirements not met")
	errDuplicateID    = errors.New("extension id registered twice")
	errInvalidSection = errors.New("extension has no section")
)

var sectionOrder = map[defs.ExtensionSection]int{
	defs.ExtensionSectionDetection:     0,
	defs.ExtensionSectionRecognition:   1,
	defs.ExtensionSectionSearch:        2,
	defs.ExtensionSectionArchive:       3,
	defs.ExtensionSectionCameraBridges: 4,
	defs.ExtensionSectionSmartHome:     5,
	defs.ExtensionSectionAIAssistant:   6,
}

type entry struct {
	ext    Extension
	info   Info
	schema *Schema
}

// Registry holds the extensions built into this binary.
type Registry struct {
	store Store

	mu      sync.Mutex
	entries map[string]*entry
}

// NewRegistry returns an empty registry over a store.
func NewRegistry(store Store) *Registry {
	return &Registry{store: store, entries: map[string]*entry{}}
}

// Register adds an extension. It fails on a bad schema or a repeated
// id, which are programming errors caught at startup.
func (r *Registry) Register(ext Extension) error {
	info := ext.Info()
	if info.ID == "" || strings.ContainsAny(info.ID, "/ ") {
		return fmt.Errorf("extension id %q is not usable", info.ID)
	}
	if _, ok := sectionOrder[info.Section]; !ok {
		return fmt.Errorf("%s: %w", info.ID, errInvalidSection)
	}
	schema, err := ParseSchema(info.Schema)
	if err != nil {
		return fmt.Errorf("%s: %w", info.ID, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.entries[info.ID]; dup {
		return fmt.Errorf("%s: %w", info.ID, errDuplicateID)
	}
	r.entries[info.ID] = &entry{ext: ext, info: info, schema: schema}
	return nil
}

func (r *Registry) sorted() []*entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*entry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := sectionOrder[out[i].info.Section], sectionOrder[out[j].info.Section]
		if si != sj {
			return si < sj
		}
		return out[i].info.Name < out[j].info.Name
	})
	return out
}

func (r *Registry) get(id string) (*entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[id]
	if !ok {
		return nil, ErrNotFound
	}
	return e, nil
}

// stored reads an extension's switch and settings, defaults filled.
func (r *Registry) stored(ctx context.Context, e *entry) (bool, map[string]any, error) {
	enabled, raw, found, err := r.store.GetExtension(ctx, e.info.ID)
	if err != nil {
		return false, nil, err
	}
	current := map[string]any{}
	if found && raw != "" {
		if err := json.Unmarshal([]byte(raw), &current); err != nil {
			// Unreadable settings fall back to defaults rather than
			// taking the page down; the next save rewrites them.
			current = map[string]any{}
		}
	}
	settings, err := e.schema.Merge(current, nil)
	if err != nil {
		// Stored settings no longer pass (the schema tightened in an
		// upgrade): defaults, and off until someone looks at it.
		return false, e.schema.Defaults(), nil //nolint:nilerr
	}
	return enabled, settings, nil
}

// Start applies the stored state of every extension. One that fails
// to start does not stop the others; its status says what is wrong.
func (r *Registry) Start(ctx context.Context) {
	for _, e := range r.sorted() {
		enabled, settings, err := r.stored(ctx, e)
		if err != nil {
			continue
		}
		_ = e.ext.Apply(ctx, enabled, settings)
	}
}

// Stop switches every extension off without changing what is stored.
func (r *Registry) Stop(ctx context.Context) {
	for _, e := range r.sorted() {
		_ = e.ext.Apply(ctx, false, nil)
	}
}

func (r *Registry) describe(ctx context.Context, e *entry) (defs.Extension, error) {
	enabled, settings, err := r.stored(ctx, e)
	if err != nil {
		return defs.Extension{}, err
	}
	reqs := e.ext.Requirements(ctx)
	if reqs == nil {
		reqs = []defs.ExtensionRequirement{}
	}
	status := defs.ExtensionStatus{State: defs.ExtensionStateOff}
	if enabled {
		status = e.ext.Status(ctx)
	}
	return defs.Extension{
		ID:             e.info.ID,
		Section:        e.info.Section,
		Name:           e.info.Name,
		Summary:        e.info.Summary,
		Enabled:        enabled,
		Settings:       settings,
		SettingsSchema: e.info.Schema,
		Requirements:   reqs,
		Status:         status,
	}, nil
}

// List describes every extension, in page order.
func (r *Registry) List(ctx context.Context) ([]defs.Extension, error) {
	entries := r.sorted()
	out := make([]defs.Extension, 0, len(entries))
	for _, e := range entries {
		d, err := r.describe(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Get describes one extension.
func (r *Registry) Get(ctx context.Context, id string) (defs.Extension, error) {
	e, err := r.get(id)
	if err != nil {
		return defs.Extension{}, err
	}
	return r.describe(ctx, e)
}

// Change is what an update did, for the audit log.
type Change struct {
	// Enabled is nil when the switch did not move.
	Enabled *bool
	// Settings names the settings whose values changed, sorted.
	Settings []string
}

// Update switches an extension on or off and merges settings. It
// returns the extension as it now is and what changed.
func (r *Registry) Update(ctx context.Context, id string, up defs.ExtensionUpdate) (defs.Extension, Change, error) {
	var change Change
	e, err := r.get(id)
	if err != nil {
		return defs.Extension{}, change, err
	}
	wasEnabled, current, err := r.stored(ctx, e)
	if err != nil {
		return defs.Extension{}, change, err
	}
	settings, err := e.schema.Merge(current, up.Settings)
	if err != nil {
		return defs.Extension{}, change, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	for k, v := range settings {
		if !sameValue(current[k], v) {
			change.Settings = append(change.Settings, k)
		}
	}
	for k := range current {
		if _, still := settings[k]; !still {
			change.Settings = append(change.Settings, k)
		}
	}
	sort.Strings(change.Settings)

	enabled := wasEnabled
	if up.Enabled != nil {
		enabled = *up.Enabled
	}
	if enabled && !wasEnabled {
		var unmet []string
		for _, req := range e.ext.Requirements(ctx) {
			if !req.Met {
				unmet = append(unmet, req.Label)
			}
		}
		if len(unmet) > 0 {
			return defs.Extension{}, change, fmt.Errorf("%w: %s", ErrRequirements, strings.Join(unmet, "; "))
		}
	}
	if enabled != wasEnabled {
		change.Enabled = &enabled
	}
	if change.Enabled == nil && len(change.Settings) == 0 {
		d, derr := r.describe(ctx, e)
		return d, change, derr
	}

	raw, err := json.Marshal(settings)
	if err != nil {
		return defs.Extension{}, change, err
	}
	if err := r.store.PutExtension(ctx, id, enabled, string(raw)); err != nil {
		return defs.Extension{}, change, err
	}
	// The change is stored; a failure to apply it shows in the status
	// rather than undoing what the user chose.
	_ = e.ext.Apply(ctx, enabled, settings)
	d, err := r.describe(ctx, e)
	return d, change, err
}

func sameValue(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
