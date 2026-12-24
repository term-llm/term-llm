// Package providercheck runs bounded, profile-specific connection tests against compiled proxy destinations.
package providercheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

const (
	timeout  = 20 * time.Second
	maxReply = 4 << 20
	sampled  = 5
)

// Probe kinds reported on Probe.Kind.
const (
	KindModels         = "models"
	KindKey            = "key"
	KindSearch         = "search"
	KindClassification = "classification"
	KindEmbeddings     = "embeddings"
	KindVoices         = "voices"
)

// Probe is the test request sent through a route. Path is relative to the
// route's upstream base, without a leading slash, so callers can check
// routePolicyAllows against Method and "/" + Path.
type Probe struct {
	Method      string
	Path, Query string
	Header      http.Header
	Kind        string
	Input       string

	profile string
	model   string
}

// ForProfile returns the test probe for a route profile. Companion profiles
// and profiles without a safe native operation are not testable.
func ForProfile(profile string) (Probe, bool) {
	switch profile {
	case "copilot", "grok", "openai", "xai", "venice", "nearai", "sambanova",
		"obscurify", "hopscotch", "zen", "opencode-go", "mistral", "gemini", "vllm", "openai-compatible":
		return Probe{Method: http.MethodGet, Path: "models", Kind: KindModels, profile: profile}, true
	case "openrouter":
		return Probe{Method: http.MethodGet, Path: "key", Kind: KindKey, profile: profile}, true
	case "chatgpt":
		return Probe{
			Method:  http.MethodGet,
			Path:    "models",
			Query:   "client_version=" + responsesproviders.ChatGPTModelsClientVersion,
			Kind:    KindModels,
			profile: profile,
		}, true
	case "anthropic":
		return Probe{
			Method:  http.MethodGet,
			Path:    "v1/models",
			Header:  http.Header{"Anthropic-Version": {"2023-06-01"}},
			Kind:    KindModels,
			profile: profile,
		}, true
	case "ollama":
		return Probe{Method: http.MethodGet, Path: "api/tags", Kind: KindModels, profile: profile}, true
	case "brave":
		return Probe{Method: http.MethodGet, Path: "web/search", Kind: KindSearch, Input: defaultSearchQuery, profile: profile}, true
	case "exa", "tavily", "perplexity", "parallel", "youcom", "keenable", "sofya":
		return Probe{Method: http.MethodPost, Path: "search", Kind: KindSearch, Input: defaultSearchQuery, profile: profile}, true
	case "typesafe":
		return Probe{Method: http.MethodPost, Path: "v1/systemone", Kind: KindClassification, Input: defaultClassifyInput, profile: profile}, true
	case "openai-decisions":
		return Probe{Method: http.MethodPost, Path: "decisions", Kind: KindClassification, Input: defaultClassifyInput, profile: profile}, true
	case "cloudflare-clef":
		return Probe{Method: http.MethodPost, Path: "@cf/cloudflare/clef", Kind: KindClassification, Input: defaultClassifyInput, profile: profile}, true
	case "voyage", "jina", "openai-embeddings":
		return Probe{Method: http.MethodPost, Path: "embeddings", Kind: KindEmbeddings, Input: defaultEmbedInput, profile: profile}, true
	case "elevenlabs":
		return Probe{Method: http.MethodGet, Path: "v2/voices", Kind: KindVoices, profile: profile}, true
	}
	return Probe{}, false
}

// WithClient applies the client setting an embeddings probe depends on: these
// servers have no default model of their own.
func (p Probe) WithClient(client *proxyprofile.ClientProviderConfig) Probe {
	if p.Kind == KindEmbeddings && client != nil {
		p.model = client.Model
	}
	return p
}

// WithRouteModel tests a classifier with the model its route sets, if any.
func (p Probe) WithRouteModel(model string) Probe {
	if p.Kind == KindClassification && model != "" {
		p.model = model
	}
	return p
}

// Result is the whole browser-visible outcome. It never carries upstream
// bodies, headers, user input, raw errors or credentials.
type Result struct {
	OutcomeOnly bool `json:"-"` // A path-specific failure says nothing about other requests.
	// Internal signals for health tracking. Never infer these from user-facing text.
	Local     bool     `json:"-"`
	Refreshed bool     `json:"-"`
	OK        bool     `json:"ok"`
	Route     string   `json:"route,omitempty"`
	Status    int      `json:"status,omitempty"`
	Models    int      `json:"models,omitempty"`
	Sample    []string `json:"sample,omitempty"`
	LatencyMS int64    `json:"latency_ms,omitempty"`
	Message   string   `json:"message"`
}

// Untestable reports a provider with no enabled route that has a probe.
func Untestable() Result {
	return Result{Local: true, Message: "No automatic test is available for this provider's enabled routes"}
}

// PolicyDenied reports a route whose allow list forbids the probe; the
// check never bypasses route policy.
func PolicyDenied(route string) Result {
	return Result{Local: true, Route: route, Message: "This route's access policy does not allow this test"}
}

// Target is a compiled route destination: upstream base URL, static
// credential headers and the transport that applies account custody.
type Target struct {
	Route     string
	URL       *url.URL
	Header    http.Header
	Transport http.RoundTripper
}

// AccountErrors are the transport's sentinels for account custody problems.
type AccountErrors struct{ Unavailable, Limited error }

// Run sends the probe once (no redirects, no retries) and summarizes the outcome.
func Run(ctx context.Context, t Target, p Probe, account AccountErrors) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result := Result{Local: true, Route: t.Route}
	if t.URL == nil || t.Transport == nil {
		result.Message = "Could not build the test request"
		return result
	}

	op, msg := prepareOperation(p)
	if msg != "" {
		result.Message = msg
		return result
	}

	req, err := buildHTTPRequest(ctx, t, op)
	if err != nil {
		result.Message = "Could not build the test request"
		return result
	}

	result.Local = false
	started := time.Now()
	resp, err := t.Transport.RoundTrip(req)
	result.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		result.Local = errors.Is(err, context.Canceled) || errors.Is(err, account.Unavailable) || errors.Is(err, account.Limited)
		result.Message = transportMessage(err, account, t.URL.Host)
		return result
	}
	defer resp.Body.Close()

	result.Status = resp.StatusCode
	result.Refreshed = resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("X-Term-LLM-Proxy-Upstream-Auth") == "refreshed"
	if resp.StatusCode != http.StatusOK {
		result.Message = statusMessageForKind(resp, op.kind)
		return result
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(data) > maxReply {
		result.Message = readErrorMessage(op.kind)
		return result
	}

	op.parse(&result, data)
	return result
}

func buildHTTPRequest(ctx context.Context, t Target, op preparedOp) (*http.Request, error) {
	escaped := strings.TrimSuffix(t.URL.EscapedPath(), "/") + "/" + strings.TrimPrefix(op.path, "/")
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, err
	}
	target := url.URL{
		Scheme:   t.URL.Scheme,
		Host:     t.URL.Host,
		Path:     decoded,
		RawPath:  escaped,
		RawQuery: joinQuery(t.URL.RawQuery, op.query),
	}
	var body io.Reader
	if len(op.body) > 0 {
		body = bytes.NewReader(op.body)
	}
	req, err := http.NewRequestWithContext(ctx, op.method, target.String(), body)
	if err != nil {
		return nil, err
	}
	// Apply protocol/probe headers first and target route headers last so
	// credentials and static route headers are never overwritten.
	applyHeaders(req.Header, op.header)
	applyHeaders(req.Header, t.Header)
	if !hasHeader(req.Header, "Accept") {
		req.Header.Set("Accept", "application/json")
	}
	if len(op.body) > 0 && !hasHeader(req.Header, "Content-Type") {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func applyHeaders(dst, src http.Header) {
	for key, values := range src {
		canonical := textproto.CanonicalMIMEHeaderKey(key)
		for existing := range dst {
			if strings.EqualFold(existing, canonical) {
				delete(dst, existing)
			}
		}
		dst[canonical] = append([]string(nil), values...)
	}
}

func hasHeader(h http.Header, name string) bool {
	for key, values := range h {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return true
		}
	}
	return false
}

func transportMessage(err error, account AccountErrors, host string) string {
	switch {
	case account.Unavailable != nil && errors.Is(err, account.Unavailable):
		return "The account is not signed in or could not refresh; reconnect it and test again"
	case account.Limited != nil && errors.Is(err, account.Limited):
		return "The account recently failed to refresh; wait a minute and test again"
	case errors.Is(err, context.DeadlineExceeded):
		return "Timed out waiting for " + host
	}
	return "Could not reach " + host
}

func statusMessageForKind(resp *http.Response, kind string) string {
	code := fmt.Sprintf(" (HTTP %d)", resp.StatusCode)
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return "The upstream redirected the test request; redirects are not followed" + code
	case resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("X-Term-LLM-Proxy-Upstream-Auth") == "refreshed":
		return "The upstream rejected an expired session; it has been refreshed, so test again" + code
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "The upstream rejected the proxy's credentials" + code
	case resp.StatusCode == http.StatusNotFound:
		if kind == "" || kind == KindModels {
			return "The upstream has no model list at this route's URL; check the upstream address" + code
		}
		return "The upstream test endpoint was not found at this route's URL; check the upstream address" + code
	case resp.StatusCode == http.StatusTooManyRequests:
		return "The upstream is rate limiting requests; try again shortly" + code
	case resp.StatusCode >= 500:
		return "The upstream reported an error" + code
	}
	return "Unexpected upstream response" + code
}

func readErrorMessage(kind string) string {
	if kind == "" || kind == KindModels {
		return "Connected, but the model list could not be read"
	}
	return "Connected, but the upstream response could not be read"
}

// CatalogSummary counts models in the common catalog shapes
// {"data":[{"id"}]} and {"models":[{"slug"|"id"|"name"}]} and returns a few IDs.
func CatalogSummary(data []byte) (int, []string) {
	count, sample, ok := parseModelsCatalog(data)
	if !ok {
		return 0, nil
	}
	return count, sample
}
