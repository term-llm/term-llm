package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewOutputValidatorRejectsSchemasItCannotEnforce(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec map[string]any
		want string
	}{
		{"unsupported draft", map[string]any{"$schema": "http://json-schema.org/draft-04/schema#", "type": "object"}, "unsupported $schema"},
		{"draft-07 without fragment", map[string]any{"$schema": "http://json-schema.org/draft-07/schema", "type": "object"}, "unsupported $schema"},
		{"lookahead pattern", map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string", "pattern": "^(?!x).*$"}}}, "pattern"},
		{"remote reference", map[string]any{"type": "object", "$ref": "https://example.invalid/schema"}, "remote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewOutputValidator(tc.spec); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewOutputValidator() error = %v, want mention of %q", err, tc.want)
			}
		})
	}
	for _, draft := range []string{"http://json-schema.org/draft-07/schema#", "https://json-schema.org/draft/2020-12/schema"} {
		v, err := NewOutputValidator(map[string]any{"$schema": draft, "type": "object", "required": []string{"a"}})
		if err != nil {
			t.Fatalf("%s: %v", draft, err)
		}
		if _, err := v.CheckObject(json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatalf("%s rejected valid output: %v", draft, err)
		}
	}
}

func TestOutputValidatorNamesViolationWithoutSubmittedValues(t *testing.T) {
	v, err := NewOutputValidator(map[string]any{
		"type": "object", "required": []string{"result"},
		"properties": map[string]any{"result": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"labels"},
			"properties": map[string]any{
				"labels": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}},
				"code":   map[string]any{"type": "string", "pattern": "^[a-z]+$"},
				"mode":   map[string]any{"enum": []string{"fast", "slow"}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ args, want string }{
		{`{}`, `at the root (required: missing properties: ["result"])`},
		{`{"result":{}}`, `at /properties/result (required: missing properties: ["labels"])`},
		{`{"result":{"labels":[]}}`, `at /properties/result/properties/labels (minItems)`},
		{`{"result":{"labels":["private-value"],"private-key":1}}`, `at /properties/result (additionalProperties)`},
		{`{"result":{"labels":[17]}}`, `at /properties/result/properties/labels/items (type)`},
		{`{"result":{"labels":["ok"],"code":"private-value"}}`, `at /properties/result/properties/code (pattern)`},
		{`{"result":{"labels":["ok"],"mode":"private-value"}}`, `at /properties/result/properties/mode (enum)`},
	} {
		_, err := v.CheckObject(json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), "does not match the declared schema "+tc.want+";") {
			t.Errorf("%s: error = %v, want location %q", tc.args, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "private-") {
			t.Errorf("%s: error echoes submitted content: %v", tc.args, err)
		}
	}
}
