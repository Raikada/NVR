package extensions

import (
	"encoding/json"
	"testing"
)

func TestSchemaRefusesADefaultItWouldNotAccept(t *testing.T) {
	for name, doc := range map[string]string{
		"out of range":   `{"type":"object","properties":{"x":{"type":"integer","minimum":1,"default":0}}}`,
		"text too long":  `{"type":"object","properties":{"x":{"type":"string","maxLength":2,"default":"abc"}}}`,
		"not a choice":   `{"type":"object","properties":{"x":{"type":"string","enum":["a","b"],"default":"c"}}}`,
		"list setting":   `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"}}}}`,
		"wrong for type": `{"type":"object","properties":{"x":{"type":"boolean","default":"yes"}}}`,
	} {
		if _, err := ParseSchema(json.RawMessage(doc)); err == nil {
			t.Errorf("%s: the schema was accepted", name)
		}
	}
}
