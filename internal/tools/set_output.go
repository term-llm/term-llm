package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
	toolschema "github.com/term-llm/term-llm/internal/llm/schema"
)

// SetOutputTool captures structured output from an agent.
// This tool is dynamically created based on agent configuration and provides
// a way to force structured output via a tool call, eliminating verbose prose
// that LLMs often include even with explicit instructions.
type SetOutputTool struct {
	name        string // Configured tool name (e.g., "set_commit_message")
	paramName   string // Legacy string parameter name; empty for a typed object
	description string // Tool description
	schema      map[string]interface{}
	validator   *toolschema.OutputValidator // nil for legacy string output
	value       string                      // Captured value
	captured    bool                        // Whether output was captured
}

// NewSetOutputTool creates an output tool. A nil schema uses the legacy
// single-string parameter; a non-nil schema captures the complete argument
// object as JSON once it validates. Agent validation rejects an unusable
// schema before any model call; such a tool would reject every call.
func NewSetOutputTool(name, paramName, description string, schema map[string]interface{}) *SetOutputTool {
	var validator *toolschema.OutputValidator
	if schema == nil {
		if paramName == "" {
			paramName = "content"
		}
		schema = map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				paramName: map[string]interface{}{
					"type":        "string",
					"description": "The output content",
				},
			},
			"required":             []string{paramName},
			"additionalProperties": false,
		}
	} else {
		paramName = ""
		validator, _ = toolschema.NewOutputValidator(schema)
	}

	return &SetOutputTool{
		name:        name,
		paramName:   paramName,
		description: description,
		schema:      schema,
		validator:   validator,
	}
}

func (t *SetOutputTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        t.name,
		Description: t.description,
		Schema:      t.schema,
	}
}

func (t *SetOutputTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	if t.paramName == "" {
		value, err := t.validator.CheckObject(args)
		if err != nil {
			return core.ToolOutput{}, err
		}
		t.value = value
		t.captured = true
		return core.TextOutput("Output captured."), nil
	}

	var params map[string]interface{}
	if err := json.Unmarshal(args, &params); err != nil {
		return core.ToolOutput{}, err
	}
	v, ok := params[t.paramName].(string)
	if !ok { // success would end the run with nothing captured
		return core.ToolOutput{}, fmt.Errorf("%q is required and must be a string", t.paramName)
	}
	t.value, t.captured = v, true
	return core.TextOutput("Output captured."), nil
}

func (t *SetOutputTool) Preview(args json.RawMessage) string {
	return "" // No preview needed
}

// Reset clears the previous turn's captured output before another turn runs.
func (t *SetOutputTool) Reset() {
	t.value = ""
	t.captured = false
}

// Value returns the captured output value.
func (t *SetOutputTool) Value() string {
	return t.value
}

// Captured returns true once output was captured.
func (t *SetOutputTool) Captured() bool {
	return t.captured
}

// Name returns the configured tool name.
func (t *SetOutputTool) Name() string {
	return t.name
}

// IsFinishingTool returns true because output tools signal agent completion.
func (t *SetOutputTool) IsFinishingTool() bool {
	return true
}
