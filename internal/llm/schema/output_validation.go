package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// supportedOutputSchemaDrafts are the $schema values jsonschema-go validates.
// It resolves a schema declaring any other draft but then rejects every
// instance, which would turn a configuration mistake into a submission no
// model can satisfy, so other declarations fail when the schema is compiled.
var supportedOutputSchemaDrafts = map[string]bool{
	"": true,
	"http://json-schema.org/draft-07/schema#":      true,
	"https://json-schema.org/draft-07/schema#":     true,
	"https://json-schema.org/draft/2020-12/schema": true,
}

// OutputValidator enforces the original tool contract locally, independently of
// how a particular provider advertises, lowers, or enforces its schema.
type OutputValidator struct {
	resolved *jsonschema.Resolved
	err      error // why the schema cannot be enforced
}

// NewOutputValidator compiles once. A nil loader disallows external references;
// neither configuring nor invoking an output tool should cause external I/O.
// Errors describe only the schema, so configuration can report them before any
// model call. The returned validator is never nil: for an unusable schema it
// rejects every submission with that same error.
func NewOutputValidator(spec map[string]any) (*OutputValidator, error) {
	resolved, err := resolveOutputSchema(spec)
	return &OutputValidator{resolved: resolved, err: err}, err
}

func resolveOutputSchema(spec map[string]any) (*jsonschema.Resolved, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("encode schema: %w", err)
	}
	var declared jsonschema.Schema
	if err := json.Unmarshal(raw, &declared); err != nil {
		return nil, fmt.Errorf("decode schema: %w", err)
	}
	if !supportedOutputSchemaDrafts[declared.Schema] {
		return nil, fmt.Errorf("unsupported $schema %q: use draft-07 or 2020-12, or omit $schema", declared.Schema)
	}
	resolved, err := declared.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("resolve schema: %w", err)
	}
	return resolved, nil
}

// CheckObject preserves the submitted JSON on success (without whitespace).
// Validator errors can include submitted fields or values: never echo them.
// A rejection names only the failing schema location and keyword.
func (v *OutputValidator) CheckObject(args json.RawMessage) (string, error) {
	if v == nil || v.resolved == nil {
		cause := errors.New("no schema")
		if v != nil && v.err != nil {
			cause = v.err
		}
		return "", fmt.Errorf("output tool schema is unusable: %w", cause)
	}
	var object map[string]any
	if json.Unmarshal(args, &object) != nil || object == nil {
		return "", errors.New("structured output must be a JSON object")
	}
	if err := v.resolved.Validate(object); err != nil {
		return "", fmt.Errorf("output does not match the declared schema%s; correct the arguments and resubmit without repeating the task", describeViolation(err))
	}
	var b bytes.Buffer
	if err := json.Compact(&b, args); err != nil {
		return "", errors.New("cannot compact structured output")
	}
	return b.String(), nil
}

// outputSchemaKeywords are the leaf keywords whose name alone is reported.
var outputSchemaKeywords = map[string]bool{
	"type": true, "enum": true, "const": true, "multipleOf": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
	"minLength": true, "maxLength": true, "pattern": true,
	"anyOf": true, "oneOf": true, "not": true,
	"contains": true, "minContains": true, "maxContains": true,
	"minItems": true, "maxItems": true, "uniqueItems": true,
	"minProperties": true, "maxProperties": true, "dependentRequired": true,
}

// describeViolation keeps only the schema-derived parts of a jsonschema-go
// error. Each nested check wraps its cause as "validating <schema path>: ...",
// where the path is built from schema keys, and each leaf message starts with
// the failing keyword before any quoted submitted value. Missing required
// names come from the schema's own required list.
func describeViolation(err error) string {
	location := ""
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			break
		}
		if prefix, ok := strings.CutSuffix(err.Error(), ": "+inner.Error()); ok {
			if path, ok := strings.CutPrefix(prefix, "validating "); ok {
				location = path
			}
		}
		err = inner
	}

	leaf := err.Error()
	keyword := ""
	switch {
	case strings.HasPrefix(leaf, "required: missing properties: "):
		keyword = leaf
	case strings.HasPrefix(leaf, "unexpected additional properties"):
		keyword = "additionalProperties"
	default:
		name, _, _ := strings.Cut(leaf, ":")
		name, _, _ = strings.Cut(name, "[")
		if outputSchemaKeywords[name] {
			keyword = name
		}
	}

	var b strings.Builder
	switch location {
	case "":
	case "root":
		b.WriteString(" at the root")
	default:
		b.WriteString(" at " + location)
	}
	if keyword != "" {
		b.WriteString(" (" + keyword + ")")
	}
	return b.String()
}
