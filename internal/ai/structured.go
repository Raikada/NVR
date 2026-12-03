package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// StructuredRequest asks a model one question whose answer is a JSON
// object: no tools, no follow-up.
type StructuredRequest struct {
	Model  string
	System string
	// Text is the user message; Images are JPEG pictures sent with it.
	Text   string
	Images [][]byte
	Schema OutputSchema
	// Effort is the provider's reasoning effort; empty leaves the
	// provider default.
	Effort string
}

// StructuredResult is the answer to a StructuredRequest.
type StructuredResult struct {
	// JSON is the reply: one object with the schema's required keys,
	// each of the schema's type. It is empty when the call failed.
	JSON  json.RawMessage
	Usage Usage
	// Model is the model that answered.
	Model string
}

// Why a structured call gave no usable answer although the provider
// replied.
var (
	ErrRefused   = errors.New("the provider declined to answer")
	ErrTruncated = errors.New("the reply was cut off at the length limit")
)

// structuredMaxPauses bounds how often a paused reply is resumed.
const structuredMaxPauses = 4

// Structured makes one structured call. The result is never nil and
// carries what the call used even when it failed, so the caller can
// count it.
func Structured(ctx context.Context, p Provider, req StructuredRequest) (*StructuredResult, error) {
	schema := req.Schema
	conv := p.NewConversation(ConversationConfig{
		Model: req.Model, System: req.System, Effort: req.Effort, Output: &schema,
	})
	res := &StructuredResult{}
	var text strings.Builder
	var turn *Turn
	var err error
	if len(req.Images) > 0 {
		turn, err = conv.SendUserImages(ctx, req.Text, req.Images, nil)
	} else {
		turn, err = conv.SendUser(ctx, req.Text, nil)
	}
	for pauses := 0; ; pauses++ {
		if err != nil {
			var spent *spentError
			if errors.As(err, &spent) {
				res.Usage.Add(spent.usage)
				res.Model = spent.model
				err = spent.err
			}
			return res, err
		}
		res.Usage.Add(turn.Usage)
		res.Model = turn.Model
		text.WriteString(turn.Text)
		if turn.Stop != StopPause {
			break
		}
		if pauses >= structuredMaxPauses {
			return res, errors.New("the provider kept pausing and never finished the reply")
		}
		turn, err = conv.Continue(ctx, nil)
	}
	switch turn.Stop {
	case StopRefusal:
		return res, ErrRefused
	case StopMaxTokens:
		return res, ErrTruncated
	case StopToolUse:
		return res, errors.New("the model asked for a tool instead of answering")
	}
	raw, err := CheckObject(schema, text.String())
	if err != nil {
		return res, err
	}
	res.JSON = raw
	return res, nil
}

// CheckObject checks that text is one JSON object with every required
// key of the schema, each top-level value of the type (and, where the
// schema lists them, one of the enum values) its property names. It
// does not check ranges or lengths: those are the caller's rules.
func CheckObject(schema OutputSchema, text string) (json.RawMessage, error) {
	raw := bytes.TrimSpace([]byte(text))
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, errors.New("the reply is not a JSON object")
	}
	if dec.More() {
		return nil, errors.New("the reply has text after its JSON object")
	}
	for _, key := range schema.Required {
		if _, ok := obj[key]; !ok {
			return nil, fmt.Errorf("the reply has no %q", key)
		}
	}
	for key, val := range obj {
		prop, ok := schema.Properties[key].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("the reply has an unexpected %q", key)
		}
		if typ, _ := prop["type"].(string); typ != "" && !jsonIsType(val, typ) {
			return nil, fmt.Errorf("%q in the reply is not of type %s", key, typ)
		}
		if enum := enumStrings(prop["enum"]); enum != nil {
			s, _ := val.(string)
			found := false
			for _, e := range enum {
				found = found || e == s
			}
			if !found {
				return nil, fmt.Errorf("%q in the reply is not one of the allowed values", key)
			}
		}
	}
	return json.RawMessage(raw), nil
}

func enumStrings(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, e := range list {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func jsonIsType(v any, typ string) bool {
	switch typ {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number", "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return false
		}
		return typ == "number" || f == math.Trunc(f)
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return true
}

// spentError is a failure of a call that had already used tokens: a
// provider that asks again after an unusable reply returns it when the
// second request fails, so the first one is still counted. It reads
// and unwraps as the failure itself.
type spentError struct {
	err   error
	usage Usage
	model string
}

func (e *spentError) Error() string { return e.err.Error() }
func (e *spentError) Unwrap() error { return e.err }
