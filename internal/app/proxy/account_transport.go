package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/awsauth"
	"github.com/term-llm/term-llm/internal/oauth"
)

const maxAccountSigningBody = 16 << 20

type accountTransport struct {
	service         *Service
	base            http.RoundTripper
	route           activeRoute
	used            []string
	dispatched      bool
	identityVersion int64
}

func (t *accountTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s := t.service
	a, err := s.store.account(t.route.Account)
	if err != nil {
		return nil, errAccountUnavailable
	}
	origin, e := Origin(req.URL.Scheme + "://" + req.URL.Host)
	if e != nil || origin != t.route.origin || !accountOriginAllowed(a, origin) || !accountRequestAllowed(a, req, t.route) {
		return nil, errAccountUnavailable
	}
	if resp, handled, err := t.claudeVaultRoundTrip(req, a); handled {
		return resp, err
	}
	a, err = s.ensureAccount(req.Context(), t.route.Account, 0)
	if err != nil {
		return nil, errAccountUnavailable
	}
	// Trusted rotation may finish after its triggering worker has disconnected.
	// Do not dispatch that canceled inference, or replace its original context.
	if err = req.Context().Err(); err != nil {
		return nil, err
	}
	origin, e = Origin(req.URL.Scheme + "://" + req.URL.Host)
	if e != nil || origin != t.route.origin || !accountOriginAllowed(a, origin) || !accountRequestAllowed(a, req, t.route) {
		return nil, errAccountUnavailable
	}
	if a.endpoint != "" && a.endpoint != origin {
		return nil, errAccountUnavailable
	}
	t.used = accountValues(a.credentials)
	t.identityVersion = a.identityVersion
	trailers := req.Trailer
	req = req.Clone(req.Context())
	req.Trailer = trailers
	for key := range req.Header {
		if accountControlledHeader(key) {
			delete(req.Header, key)
		}
	}
	// Inbound trailers cannot reintroduce a worker's credential or identity.
	for key := range req.Trailer {
		if accountControlledHeader(key) {
			delete(req.Trailer, key)
		}
	}
	c := a.credentials
	if a.Kind == "aws-sigv4" {
		if err = t.signAWS(req, a); err != nil {
			return nil, err
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
		headers := []string{}
		if a.Kind == "chatgpt" {
			headers = []string{"ChatGPT-Account-ID"}
		}
		if a.Kind == "grok" {
			headers = []string{"X-Grok-User-ID", "X-Userid"}
		}
		for _, h := range headers {
			if c.AccountID != "" {
				req.Header.Set(h, c.AccountID)
			}
		}
		if a.Kind == "grok" {
			req.Header.Set("X-XAI-Token-Auth", "xai-grok-cli")
		}
		if a.Kind == "copilot" {
			oauth.SetCopilotAPIHeaders(req.Header)
			req.Header.Set("Copilot-Integration-Id", "vscode-chat")
			req.Header.Set("Openai-Intent", "conversation-panel")
		}

	}
	t.dispatched = true // from here onward an inference charge cannot be ruled out
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Header.Del("X-Term-LLM-Proxy-Upstream-Auth")
	if resp.StatusCode == http.StatusUnauthorized {
		_, e = s.ensureAccount(req.Context(), a.Name, a.Generation)
		if e == nil {
			resp.Header.Set("X-Term-LLM-Proxy-Upstream-Auth", "refreshed")
		} else if errors.Is(e, errAccountRefreshLimited) {
			resp.Header.Set("X-Term-LLM-Proxy-Upstream-Auth", "refresh-limited")
		} else {
			resp.Header.Set("X-Term-LLM-Proxy-Upstream-Auth", "login-required")
		}
	}
	return resp, nil
}
func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.TrimSpace(part) == token {
				return true
			}
		}
	}
	return false
}
func (t *accountTransport) signAWS(req *http.Request, a accountRecord) error {
	limit := t.service.opts.MaxBody
	if limit > maxAccountSigningBody {
		limit = maxAccountSigningBody
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	req.Body.Close()
	if err != nil || int64(len(data)) > limit {
		return errAccountUnavailable
	}
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.ContentLength = int64(len(data))
	req.GetBody = nil
	// Do not restore GetBody: inference is never replayed, even after signing.
	sum := sha256.Sum256(data)
	c := a.credentials
	return awsauth.SignV4(req, hex.EncodeToString(sum[:]), awsauth.Credentials{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken}, "bedrock", a.operator.Region, time.Now())
}

// Shared account custody has a vendor-fixed endpoint scope in addition to the
// route's caller allowlist. Native Claude delegates only the caller's own
// OAuth session, which claudeVaultRoundTrip validates before dispatch.
// Fixture origins retain the explicit route scope but cannot be installed by
// an admin/import. Encoded account paths are never decoded twice.
func accountRequestAllowed(a accountRecord, req *http.Request, r activeRoute) bool {
	p := req.URL.EscapedPath()
	if a.Kind != "aws-sigv4" && !canonicalPolicyPath(p) {
		return false
	}
	base := strings.TrimSuffix(r.target.EscapedPath(), "/") + "/"
	if !strings.HasPrefix(p, base) || !accountPolicyAllows(a, r.Route, req.Method, "/"+strings.TrimPrefix(p, base)) {
		return false
	}
	if provider := nativeProviderForKind(a.Kind); provider != nil {
		scope, bound := req.Context().Value(claudeForwardScopeKey{}).(claudeForwardScope)
		return bound && scope.nativeProvider() == provider && a.claudeShared() && provider.allowsNativeAPI(req)
	}
	if len(a.operator.Origins) > 0 {
		return len(r.Allow) > 0
	}
	var rules []string
	switch a.Kind {
	case "chatgpt":
		// ChatGPT's WebRTC call uses /v1/live/<call-id>, not the public
		// Realtime API's /v1/realtime WebSocket. Scope it to a single call
		// segment and keep the route's allowlist and upgrade checks in force.
		if callID, ok := strings.CutPrefix(p, "/v1/live/"); ok {
			return r.origin == "https://api.openai.com:443" && r.WebSocket && validWebsocketRequest(req) && callID != "" && !strings.Contains(callID, "/")
		}
		rules = []string{"POST /backend-api/codex/responses", "GET /backend-api/codex/responses", "GET /backend-api/codex/models", "POST /backend-api/codex/images/generations", "POST /backend-api/codex/images/edits", "POST /backend-api/codex/realtime/calls", "POST /backend-api/transcribe", "GET /backend-api/wham/usage", "POST /v1/embeddings", "POST /v1/realtime/calls", "GET /v1/realtime"}
	case "grok":
		rules = []string{"POST /v1/responses", "POST /v1/chat/completions", "GET /v1/models", "GET /v1/billing"}
	case "copilot":
		rules = []string{"POST /responses", "POST /chat/completions", "GET /models"}
	case "aws-sigv4":
		return req.Method == "POST" && validAWSModelPath(p)
	}
	for _, rule := range rules {
		method, prefix, _ := strings.Cut(rule, " ")
		if req.Method == method && (p == prefix || strings.HasPrefix(p, prefix+"/")) {
			return true
		}
	}
	return false
}

// AWS resource ARNs intentionally contain escaped ':' and '/' within the one
// model segment. Permit those only between a literal /model/ mount and a fixed
// operation suffix; never decode separators for route/policy prefix matching.
func validAWSModelPath(p string) bool {
	if !strings.HasPrefix(p, "/model/") || !safePath(p) {
		return false
	}
	tail := strings.TrimPrefix(p, "/model/")
	model, operation, ok := strings.Cut(tail, "/")
	if !ok || model == "" {
		return false
	}
	switch operation {
	case "invoke", "invoke-with-response-stream", "converse", "converse-stream":
	default:
		return false
	}
	decoded, err := url.PathUnescape(model)
	if err != nil {
		return false
	}
	for _, r := range decoded {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(":./_-", r)) {
			return false
		}
	}
	return true
}
func accountPolicyAllows(a accountRecord, r Route, method, p string) bool {
	if a.Kind != "aws-sigv4" {
		return policyAllows(r, method, p)
	}
	if method != "POST" || !validAWSModelPath(p) {
		return false
	}
	if len(r.Allow) == 0 {
		return true
	}
	for _, entry := range r.Allow {
		if allowEntryMatches(entry, method, p) {
			return true
		}
	}
	return false
}
func (s *Service) routePolicyAllows(r activeRoute, method, p string) bool {
	if r.Account != "" {
		// The account transport handles unavailable accounts. A known Bedrock
		// account must pass its model-path check even if a route entry matches.
		if a, err := s.store.account(r.Account); err == nil && a.Kind == "aws-sigv4" {
			return accountPolicyAllows(a, r.Route, method, p)
		}
	}
	return policyAllows(r.Route, method, p)
}
