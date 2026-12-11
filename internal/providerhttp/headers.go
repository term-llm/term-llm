package providerhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/proxyclient"
	"golang.org/x/net/http/httpguts"
)

// Endpoint is a resolved HTTP API root with destination-scoped extra headers.
// The adapter owns the API credential and request protocol.
type Endpoint struct {
	BaseURL string
	Headers map[string]string
}

func (e Endpoint) Client(client *http.Client) *http.Client {
	return WithHeaders(client, e.BaseURL, false, e.Headers)
}

// NormalizeHeaders copies and validates configured extras. Managed fields and
// blank values are ignored; invalid and duplicate fields are reported without
// exposing their values. The caller can protect additional protocol fields.
func NormalizeHeaders(raw map[string]string, reserved ...string) (map[string]string, error) {
	return normalizeHeaders(raw, false, reserved)
}

// NormalizeHeaderOverrides preserves explicit blanks as removal markers for a
// feature's inherited headers. Remove such markers before making a request.
func NormalizeHeaderOverrides(raw map[string]string, reserved ...string) (map[string]string, error) {
	return normalizeHeaders(raw, true, reserved)
}

func normalizeHeaders(raw map[string]string, keepBlank bool, reserved []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make(map[string]string, len(raw))
	seen := make(map[string]bool, len(raw))
	var firstErr error
	for _, original := range keys {
		key := strings.TrimSpace(original)
		if key == "" || managedHeader(key, reserved) {
			continue
		}
		value := strings.Trim(raw[original], " \t")
		canonical := http.CanonicalHeaderKey(key)
		switch {
		case !httpguts.ValidHeaderFieldName(key):
			if firstErr == nil {
				firstErr = fmt.Errorf("invalid configured HTTP header name")
			}
		case seen[canonical]:
			delete(out, canonical)
			if firstErr == nil {
				firstErr = fmt.Errorf("duplicate configured HTTP header %q", canonical)
			}
		case !httpguts.ValidHeaderFieldValue(value):
			if firstErr == nil {
				firstErr = fmt.Errorf("invalid value for configured HTTP header %q", canonical)
			}
		case keepBlank || value != "":
			out[canonical] = value
		}
		seen[canonical] = true
	}
	if len(out) == 0 {
		out = nil
	}
	return out, firstErr
}

func managedHeader(key string, reserved []string) bool {
	key = strings.ToLower(key)
	switch key {
	case "authorization", "proxy-authorization", "proxy-authenticate", "host", "content-type", "content-length", "accept",
		"user-agent", "content-encoding", "accept-encoding", "connection", "keep-alive", "proxy-connection", "transfer-encoding", "trailer", "te", "upgrade", "cookie", "set-cookie",
		"x-amz-security-token", "x-amz-date", "x-amz-content-sha256":
		return true
	}
	if strings.HasPrefix(key, "sec-websocket-") || strings.HasPrefix(key, "x-term-llm-") {
		return true
	}
	return slices.ContainsFunc(reserved, func(s string) bool { return strings.EqualFold(s, key) })
}

// ApplyHeaders adds extras without replacing headers already owned by the
// adapter. Callers using it directly (e.g. WS or a signer) must verify scope.
func ApplyHeaders(dst http.Header, values map[string]string) {
	for key, value := range values {
		if value != "" && !hasHeader(dst, key) {
			dst.Set(key, value)
		}
	}
}

func hasHeader(header http.Header, key string) bool {
	for existing := range header {
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}

// WithHeaders wraps a client without mutating its settings. Extras are added
// only at the wire boundary for requests started within the explicit scope.
// Go's redirect policy does not strip arbitrary custom header credentials;
// credentialed requests in this scope cannot follow redirects outside it.
func WithHeaders(client *http.Client, root string, exact bool, headers map[string]string) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	if len(headers) == 0 {
		return client
	}
	target, err := url.Parse(root)
	copyClient := *client
	if err != nil || !validEndpointURL(target) || !exact && !validScopePath(target) {
		copyClient.Transport = invalidHeaderScope{}
		return &copyClient
	}
	values := make(map[string]string, len(headers))
	for key, value := range headers {
		values[key] = value
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copyClient.Transport = scopedTransport{next: transport, target: target, exact: exact, headers: values}
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			from, to := via[0].URL, req.URL
			if sameScope(target, from, exact) != sameScope(target, to, exact) || !sameDelegation(from, to) {
				return http.ErrUseLastResponse
			}
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return &copyClient
}

type invalidHeaderScope struct{}

func (invalidHeaderScope) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("invalid configured HTTP header scope")
}

func sameDelegation(from, to *url.URL) bool {
	previous, fromBound := proxyclient.Lookup(from.String())
	next, toBound := proxyclient.Lookup(to.String())
	if fromBound != toBound {
		return false
	}
	return !fromBound || previous.Root == next.Root && previous.SamePrincipal(next)
}

type scopedTransport struct {
	next    http.RoundTripper
	target  *url.URL
	exact   bool
	headers map[string]string
}

func (t scopedTransport) CloseIdleConnections() {
	if transport, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

func (t scopedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, delegated := proxyclient.Lookup(req.URL.String())
	if !delegated && sameScope(t.target, req.URL, t.exact) && (req.Host == "" || strings.EqualFold(req.Host, req.URL.Host)) {
		original := req
		req = req.Clone(req.Context())
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		ApplyHeaders(req.Header, t.headers)
		resp, err := t.next.RoundTrip(req)
		if resp != nil && resp.Request != original {
			safe := *resp
			safe.Request = requestWithErrorDiagnostics(original, errorDiagnosticsFor(resp))
			resp = &safe
		}
		if resp == nil || resp.StatusCode < http.StatusMultipleChoices {
			return resp, err
		}
		applied := make(map[string]string, len(t.headers))
		for key, value := range t.headers {
			if value != "" && !hasHeader(original.Header, key) {
				applied[key] = value
			}
		}
		return WithErrorDiagnostics(resp, applied), err
	}
	return t.next.RoundTrip(req)
}

// SameRoot reports whether two API roots share scheme, authority and path.
// Root comparison intentionally does not infer trust from DNS aliases.
func SameRoot(a, b string) bool {
	left, err := url.Parse(a)
	if err != nil {
		return false
	}
	right, err := url.Parse(b)
	return err == nil && sameScope(left, right, false) && sameScope(right, left, false) && left.RawQuery == right.RawQuery && left.ForceQuery == right.ForceQuery
}

func sameScope(root, target *url.URL, exact bool) bool {
	if !validEndpointURL(root) || !validEndpointURL(target) || root.Scheme != target.Scheme || !strings.EqualFold(root.Host, target.Host) {
		return false
	}
	if exact {
		return target.EscapedPath() == root.EscapedPath() && root.RawQuery == target.RawQuery && root.ForceQuery == target.ForceQuery
	}
	if !validScopePath(root) || !validScopePath(target) {
		return false
	}
	base := strings.TrimRight(root.Path, "/")
	return target.Path == base || strings.HasPrefix(target.Path, base+"/")
}

func validEndpointURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "ws" || u.Scheme == "wss") && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func validScopePath(u *url.URL) bool {
	// Refuse ambiguous paths that a gateway might decode differently.
	wire := strings.ToLower(u.EscapedPath())
	if strings.ContainsAny(u.Path, "\\%") || strings.Contains(wire, "%2f") || strings.Contains(wire, "%2e") || strings.Contains(u.Path, "//") {
		return false
	}
	return u.Path == "" || u.Path == "/" || path.Clean(u.Path) == strings.TrimRight(u.Path, "/")
}

// ScopeFingerprint derives an opaque identity from the endpoint, credential
// identity and effective headers; only the digest is suitable for cache keys.
func ScopeFingerprint(parts []string, headers map[string]string) string {
	canonical, _ := NormalizeHeaders(headers)
	encoded, _ := json.Marshal(struct {
		Parts   []string
		Headers map[string]string
	}{parts, canonical})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
