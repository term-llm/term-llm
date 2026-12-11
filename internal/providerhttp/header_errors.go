package providerhttp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
)

// WithErrorDiagnostics records the values sent in scoped headers for use by
// diagnostic renderers. It does not change response bytes or protocol metadata.
func WithErrorDiagnostics(resp *http.Response, sent map[string]string) *http.Response {
	if resp == nil || resp.StatusCode < http.StatusMultipleChoices || len(sent) == 0 {
		return resp
	}
	metadata := newErrorDiagnostics(errorDiagnosticsFor(resp), sent)
	if metadata == nil {
		return resp
	}
	copy := *resp
	if req := copy.Request; req != nil {
		// net/http wraps the body for client deadlines. Keep the metadata
		// on a safe copy of the request, not on that replaceable body.
		copy.Request = requestWithErrorDiagnostics(req, metadata)
	} else {
		// Synthetic responses can have no associated HTTP request. They are
		// already outside the transport boundary and will not be rewrapped.
		body := copy.Body
		if body == nil {
			body = http.NoBody
		}
		copy.Body = &diagnosticBody{ReadCloser: body, metadata: metadata}
	}
	return &copy
}

// DiagnosticText removes reflected configured header values from display text.
// Do not use it before parsing a response or classifying an API error.
func DiagnosticText(resp *http.Response, text string) string {
	if metadata := errorDiagnosticsFor(resp); metadata != nil {
		return metadata.redact.Replace(text)
	}
	return text
}

// DiagnosticHeaders returns a redacted copy for logging, without mutating
// response headers (including those used for retry and rate-limit decisions).
func DiagnosticHeaders(resp *http.Response) http.Header {
	if resp == nil {
		return nil
	}
	headers := resp.Header.Clone()
	if metadata := errorDiagnosticsFor(resp); metadata != nil {
		for _, values := range headers {
			for i, value := range values {
				values[i] = metadata.redact.Replace(value)
			}
		}
	}
	return headers
}

// NewDiagnosticRedactor creates a display-only redactor for a protocol that
// has no HTTP error response, such as an error event in a stream. It returns
// nil when no configured header value needs protection.
func NewDiagnosticRedactor(values map[string]string) func(string) string {
	if metadata := newErrorDiagnostics(nil, values); metadata != nil {
		return metadata.redact.Replace
	}
	return nil
}

// ScrubDiagnosticError redacts display text without changing the error chain
// used for transport and protocol classification.
func ScrubDiagnosticError(err error, redact func(string) string) error {
	if err == nil || redact == nil {
		return err
	}
	if text := redact(err.Error()); text != err.Error() {
		return &diagnosticError{cause: err, message: text}
	}
	return err
}

type diagnosticError struct {
	cause   error
	message string
}

func (e *diagnosticError) Error() string { return e.message }
func (e *diagnosticError) Unwrap() error { return e.cause }

type errorDiagnosticsKey struct{}

func requestWithErrorDiagnostics(req *http.Request, metadata *errorDiagnostics) *http.Request {
	if metadata == nil {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), errorDiagnosticsKey{}, metadata))
}

type errorDiagnostics struct {
	tokens []string
	redact *strings.Replacer
}

func errorDiagnosticsFor(resp *http.Response) *errorDiagnostics {
	if resp == nil {
		return nil
	}
	if resp.Request != nil {
		if metadata, ok := resp.Request.Context().Value(errorDiagnosticsKey{}).(*errorDiagnostics); ok {
			return metadata
		}
	}
	if body, ok := resp.Body.(*diagnosticBody); ok {
		return body.metadata
	}
	return nil
}

func newErrorDiagnostics(previous *errorDiagnostics, values map[string]string) *errorDiagnostics {
	seen := make(map[string]bool, len(values)*2)
	if previous != nil {
		for _, token := range previous.tokens {
			seen[token] = true
		}
	}
	for _, value := range values {
		if value != "" {
			seen[value] = true
			quoted, _ := json.Marshal(value)
			seen[string(quoted[1:len(quoted)-1])] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(keys))
	for _, key := range keys {
		pairs = append(pairs, key, "[redacted]")
	}
	return &errorDiagnostics{tokens: keys, redact: strings.NewReplacer(pairs...)}
}

type diagnosticBody struct {
	io.ReadCloser
	metadata *errorDiagnostics
}
