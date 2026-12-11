package grantscope

import (
	"bytes"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"golang.org/x/net/http/httpguts"
)

// ValidateSlots checks the names before they are normalized for grants.
func ValidateSlots(names []string, callerHeader string, managed iter.Seq[string]) error {
	if len(names) > 8 {
		return fmt.Errorf("at most 8 client_values header names")
	}
	if callerHeader == "" {
		callerHeader = "Authorization"
	}
	seen := map[string]bool{strings.ToLower(callerHeader): true, "authorization": true, "api-key": true, "x-api-key": true, "x-goog-api-key": true}
	for name := range managed {
		seen[strings.ToLower(name)] = true
	}
	for _, name := range names {
		lower := strings.ToLower(name)
		if seen[lower] || !httpguts.ValidHeaderFieldName(name) || proxyprofile.ForbiddenUpstreamHeader(name) {
			return fmt.Errorf("invalid, duplicate, or managed client_values header %q", name)
		}
		seen[lower] = true
	}
	return nil
}

// HeaderNames returns canonically cased, sorted slot names without modifying the input.
func HeaderNames(names []string) []string {
	out := slices.Clone(names)
	for i, name := range out {
		out[i] = http.CanonicalHeaderKey(name)
	}
	slices.Sort(out)
	return out
}

// ClientValues requires one explicit value per declared slot, with names
// matched case-insensitively. A blank value is explicit, not a default.
func ClientValues(slots []string, input Values) (Values, error) {
	if len(input) != len(slots) {
		return nil, fmt.Errorf("client_values must provide exactly one value for each declared header")
	}
	if len(slots) == 0 {
		return nil, nil
	}
	out := make(Values, len(input))
	for name, value := range input {
		name = http.CanonicalHeaderKey(name)
		if _, exists := out[name]; exists || !slices.Contains(slots, name) {
			return nil, fmt.Errorf("client_values contains an unknown or duplicate header")
		}
		if len(value) > 1024 || !httpguts.ValidHeaderFieldValue(value) || strings.Contains(value, "$(") || strings.Contains(value, "${") {
			return nil, fmt.Errorf("invalid client_values value for %s (maximum 1 KiB, no shell expansions)", name)
		}
		out[name] = value
	}
	return out, nil
}

// Values are literal per-client header values keyed by canonical header name.
type Values map[string]string

func (v *Values) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*v = nil
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("client_values must be a header-to-string object")
	}
	out := make(Values)
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return fmt.Errorf("read client_values header: %w", err)
		}
		name := http.CanonicalHeaderKey(token.(string))
		var value *string
		if _, duplicate := out[name]; duplicate || d.Decode(&value) != nil || value == nil {
			return fmt.Errorf("client_values requires unique headers with string values")
		}
		out[name] = *value
	}
	*v = out
	return nil
}

// DecodeValues validates a stored grant before treating it as approved.
func DecodeValues(slots []string, raw string) (Values, bool) {
	var values Values
	if err := json.Unmarshal([]byte(raw), &values); err != nil || values == nil {
		return nil, false
	}
	values, err := ClientValues(slots, values)
	return values, err == nil
}
