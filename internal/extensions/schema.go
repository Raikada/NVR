package extensions

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

// Schema is the part of JSON Schema that extension settings use: one
// flat object of named properties. The Extensions page draws its form
// from the same document, so what cannot be said here cannot be set.
//
// Supported: type (string, integer, number, boolean), title,
// description, default, enum, minimum, maximum, minLength, maxLength,
// format, required. Unknown settings are always refused.
//
// format tells the form which control to draw ("ai-connection",
// "ai-model"). It is not checked here.
type Schema struct {
	Type       string               `json:"type"`
	Properties map[string]*Property `json:"properties"`
	Required   []string             `json:"required,omitempty"`
	// Order lists the properties in the order the form shows them;
	// JSON objects have none of their own.
	Order []string `json:"x-order,omitempty"`
}

// Property is one setting.
type Property struct {
	Type        string   `json:"type"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Default     any      `json:"default,omitempty"`
	Enum        []any    `json:"enum,omitempty"`
	EnumLabels  []string `json:"x-enum-labels,omitempty"`
	Minimum     *float64 `json:"minimum,omitempty"`
	Maximum     *float64 `json:"maximum,omitempty"`
	MinLength   *int     `json:"minLength,omitempty"`
	MaxLength   *int     `json:"maxLength,omitempty"`
	Format      string   `json:"format,omitempty"`
	// Unit is shown after a number field ("USD", "seconds").
	Unit string `json:"x-unit,omitempty"`
}

// ParseSchema reads and checks a schema document.
func ParseSchema(raw json.RawMessage) (*Schema, error) {
	var s Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("settings schema: %w", err)
	}
	if s.Type != "object" {
		return nil, fmt.Errorf("settings schema: top level must be an object")
	}
	for name, p := range s.Properties {
		switch p.Type {
		case "string", "integer", "number", "boolean":
		default:
			return nil, fmt.Errorf("settings schema: %s: unsupported type %q", name, p.Type)
		}
	}
	// A default the schema itself would refuse is a mistake in the
	// schema, and would otherwise only show when someone saves.
	for name, p := range s.Properties {
		if p.Default != nil {
			if err := p.check(p.Default); err != nil {
				return nil, fmt.Errorf("settings schema: %s: the default %w", name, err)
			}
		}
	}
	for _, name := range append(append([]string(nil), s.Required...), s.Order...) {
		if _, ok := s.Properties[name]; !ok {
			return nil, fmt.Errorf("settings schema: %s is named but not defined", name)
		}
	}
	return &s, nil
}

// Defaults returns every setting that has a default.
func (s *Schema) Defaults() map[string]any {
	out := map[string]any{}
	for name, p := range s.Properties {
		if p.Default != nil {
			out[name] = p.Default
		}
	}
	return out
}

// Merge lays changes over current settings and defaults, checks the
// result, and returns it. A nil value in changes puts a setting back
// to its default.
func (s *Schema) Merge(current, changes map[string]any) (map[string]any, error) {
	out := s.Defaults()
	for k, v := range current {
		// A stored setting the schema no longer has is dropped.
		if _, ok := s.Properties[k]; ok && v != nil {
			out[k] = v
		}
	}
	for k, v := range changes {
		if _, ok := s.Properties[k]; !ok {
			return nil, fmt.Errorf("unknown setting: %s", k)
		}
		if v == nil {
			delete(out, k)
			if d := s.Properties[k].Default; d != nil {
				out[k] = d
			}
			continue
		}
		out[k] = v
	}
	if err := s.Validate(out); err != nil {
		return nil, err
	}
	return out, nil
}

// Validate checks settings against the schema.
func (s *Schema) Validate(settings map[string]any) error {
	names := make([]string, 0, len(settings))
	for k := range settings {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		p, ok := s.Properties[name]
		if !ok {
			return fmt.Errorf("unknown setting: %s", name)
		}
		if err := p.check(settings[name]); err != nil {
			return fmt.Errorf("%s: %w", p.label(name), err)
		}
	}
	for _, name := range s.Required {
		v, ok := settings[name]
		if !ok || v == nil || v == "" {
			return fmt.Errorf("%s is required", s.Properties[name].label(name))
		}
	}
	return nil
}

func (p *Property) label(name string) string {
	if p.Title != "" {
		return p.Title
	}
	return name
}

func (p *Property) check(v any) error {
	switch p.Type {
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("must be true or false")
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			return fmt.Errorf("must be text")
		}
		if p.MinLength != nil && len(str) < *p.MinLength {
			return fmt.Errorf("must be at least %d characters", *p.MinLength)
		}
		if p.MaxLength != nil && len(str) > *p.MaxLength {
			return fmt.Errorf("must be at most %d characters", *p.MaxLength)
		}
		return p.checkEnum(v)
	case "integer", "number":
		n, ok := toFloat(v)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("must be a number")
		}
		if p.Type == "integer" && n != math.Trunc(n) {
			return fmt.Errorf("must be a whole number")
		}
		if p.Minimum != nil && n < *p.Minimum {
			return fmt.Errorf("must be at least %v", *p.Minimum)
		}
		if p.Maximum != nil && n > *p.Maximum {
			return fmt.Errorf("must be at most %v", *p.Maximum)
		}
		return p.checkEnum(v)
	}
	return nil
}

func (p *Property) checkEnum(v any) error {
	if len(p.Enum) == 0 {
		return nil
	}
	for _, e := range p.Enum {
		if e == v {
			return nil
		}
		if a, ok := toFloat(e); ok {
			if b, ok := toFloat(v); ok && a == b {
				return nil
			}
		}
	}
	return fmt.Errorf("is not one of the choices")
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
