// Package providercheck tests a proxy route end to end with a read-only model-list request.
package providercheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

const (
	timeout  = 20 * time.Second
	maxReply = 4 << 20
	sampled  = 5
)

// Probe is the read-only request sent through a route. Path is relative to
// the route's upstream base, without a leading slash.
type Probe struct {
	Path, Query string
	Header      http.Header
}

// ForProfile returns the model-catalog probe for a route profile. Every
// supported inference API lists models without spending tokens; profiles
// without a probe (companions, search, media, custom routes) are not testable.
func ForProfile(profile string) (Probe, bool) {
	switch profile {
	case "copilot", "grok", "openai", "openrouter", "xai", "venice", "nearai", "sambanova",
		"obscurify", "zen", "opencode-go", "mistral", "gemini", "vllm", "openai-compatible":
		return Probe{Path: "models"}, true
	case "chatgpt":
		return Probe{Path: "models", Query: "client_version=" + responsesproviders.ChatGPTModelsClientVersion}, true
	case "anthropic":
		return Probe{Path: "v1/models", Header: http.Header{"Anthropic-Version": {"2023-06-01"}}}, true
	case "ollama":
		return Probe{Path: "api/tags"}, true
	}
	return Probe{}, false
}

// Result is the whole browser-visible outcome. It never carries upstream
// bodies, headers or credentials.
type Result struct {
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
	return Result{Message: "No automatic test is available for this provider's enabled routes"}
}

// PolicyDenied reports a route whose allow list forbids the probe; the
// check never bypasses route policy.
func PolicyDenied(route string) Result {
	return Result{Route: route, Message: "This route's access policy does not allow listing models, so it cannot be tested automatically"}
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

// Run sends the probe and summarizes the outcome.
func Run(ctx context.Context, t Target, p Probe, account AccountErrors) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result := Result{Route: t.Route}
	escaped := strings.TrimSuffix(t.URL.EscapedPath(), "/") + "/" + p.Path
	decoded, _ := url.PathUnescape(escaped)
	target := url.URL{Scheme: t.URL.Scheme, Host: t.URL.Host, Path: decoded, RawPath: escaped, RawQuery: p.Query}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		result.Message = "Could not build the test request"
		return result
	}
	for _, h := range []http.Header{t.Header, p.Header} {
		for key, values := range h {
			req.Header[key] = append([]string(nil), values...)
		}
	}
	req.Header.Set("Accept", "application/json")
	started := time.Now()
	resp, err := t.Transport.RoundTrip(req)
	result.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		result.Message = transportMessage(err, account, t.URL.Host)
		return result
	}
	defer resp.Body.Close()
	result.Status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		result.Message = statusMessage(resp)
		return result
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(data) > maxReply {
		result.Message = "Connected, but the model list could not be read"
		return result
	}
	result.OK = true
	result.Models, result.Sample = CatalogSummary(data)
	switch {
	case result.Models == 1:
		result.Message = "Connected — 1 model available"
	case result.Models > 1:
		result.Message = fmt.Sprintf("Connected — %d models available", result.Models)
	default:
		result.Message = "Connected — the upstream accepted the proxy's credentials"
	}
	return result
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

func statusMessage(resp *http.Response) string {
	code := fmt.Sprintf(" (HTTP %d)", resp.StatusCode)
	switch {
	case resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("X-Term-LLM-Proxy-Upstream-Auth") == "refreshed":
		return "The upstream rejected an expired session; it has been refreshed, so test again" + code
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "The upstream rejected the proxy's credentials" + code
	case resp.StatusCode == http.StatusNotFound:
		return "The upstream has no model list at this route's URL; check the upstream address" + code
	case resp.StatusCode == http.StatusTooManyRequests:
		return "The upstream is rate limiting requests; try again shortly" + code
	case resp.StatusCode >= 500:
		return "The upstream reported an error" + code
	}
	return "Unexpected upstream response" + code
}

// CatalogSummary counts models in the common catalog shapes
// {"data":[{"id"}]} and {"models":[{"slug"|"id"|"name"}]} and returns a few IDs.
func CatalogSummary(data []byte) (int, []string) {
	var catalog struct {
		Data   []map[string]any `json:"data"`
		Models []map[string]any `json:"models"`
	}
	if json.Unmarshal(data, &catalog) != nil {
		return 0, nil
	}
	entries := append(catalog.Data, catalog.Models...)
	var sample []string
	for _, entry := range entries {
		if len(sample) == sampled {
			break
		}
		for _, key := range []string{"id", "slug", "name"} {
			if id, ok := entry[key].(string); ok && id != "" && len(id) <= 128 {
				sample = append(sample, strings.TrimPrefix(id, "models/"))
				break
			}
		}
	}
	return len(entries), sample
}
