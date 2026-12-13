package responsesproviders

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
)

func stubCopilotSessionRefresh(t *testing.T, apiBaseURL string) *int {
	t.Helper()

	origClient := copilotHTTPClient
	t.Cleanup(func() {
		copilotHTTPClient = origClient
	})

	requests := 0
	copilotHTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.URL.String() != copilotTokenURL {
				t.Fatalf("unexpected route: %s", r.URL)
			}
			if got := r.Header.Get("X-Gateway"); got != "" {
				t.Fatal("token exchange received configured inference headers")
			}
			if got := r.Header.Get("Authorization"); got != "token oauth-token" {
				t.Fatalf("Authorization header = %q, want GitHub OAuth token", got)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header: http.Header{
					"Content-Type": []string{"application/json"},
				},
				Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
					`{"token":"fresh-token","expires_at":%d,"refresh_in":1500,"endpoints":{"api":%q}}`,
					time.Now().Add(25*time.Minute).Unix(), apiBaseURL,
				))),
			}, nil
		}),
	}
	return &requests
}

func TestEnsureValidSessionKeepsUnexpiredToken(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://api.githubcopilot.com")

	provider := &CopilotProvider{
		creds:              &credentials.CopilotCredentials{AccessToken: "oauth-token"},
		sessionToken:       "existing-token",
		sessionTokenExpiry: time.Now().Add(10 * time.Minute),
	}

	if err := provider.ensureValidSession(context.Background()); err != nil {
		t.Fatalf("ensureValidSession returned error: %v", err)
	}
	if *requests != 0 {
		t.Fatalf("expected no token refresh request, got %d", *requests)
	}
	if provider.sessionToken != "existing-token" {
		t.Fatalf("expected existing session token to be kept, got %q", provider.sessionToken)
	}
}

func TestEnsureValidSessionRefreshesNearExpiry(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://api.business.githubcopilot.com")

	provider := &CopilotProvider{
		creds:              &credentials.CopilotCredentials{AccessToken: "oauth-token"},
		sessionToken:       "stale-token",
		sessionTokenExpiry: time.Now().Add(30 * time.Second),
	}

	if err := provider.ensureValidSession(context.Background()); err != nil {
		t.Fatalf("ensureValidSession returned error: %v", err)
	}
	if *requests != 1 {
		t.Fatalf("expected 1 token refresh request, got %d", *requests)
	}
	if provider.sessionToken != "fresh-token" {
		t.Fatalf("expected session token to be refreshed, got %q", provider.sessionToken)
	}
	if provider.apiBaseURL != "https://api.business.githubcopilot.com" {
		t.Fatalf("expected api base URL to be updated from token response, got %q", provider.apiBaseURL)
	}
}

func TestEnsureValidSessionRefreshesMissingExpiry(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://api.githubcopilot.com")

	provider := &CopilotProvider{
		creds:        &credentials.CopilotCredentials{AccessToken: "oauth-token"},
		sessionToken: "token-without-expiry",
	}

	if err := provider.ensureValidSession(context.Background()); err != nil {
		t.Fatalf("ensureValidSession returned error: %v", err)
	}
	if *requests != 1 {
		t.Fatalf("expected 1 token refresh request, got %d", *requests)
	}
	if provider.sessionToken != "fresh-token" {
		t.Fatalf("expected session token to be refreshed, got %q", provider.sessionToken)
	}
}

func TestCopilotHTTPClientUsesHTTP2WithLargerIdlePool(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	providerTransport, ok := copilotHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", copilotHTTPClient.Transport)
	}
	if !providerTransport.ForceAttemptHTTP2 {
		t.Fatal("HTTP/2 is not enabled")
	}
	if providerTransport.MaxIdleConnsPerHost <= http.DefaultMaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want more than default %d", providerTransport.MaxIdleConnsPerHost, http.DefaultMaxIdleConnsPerHost)
	}

	transport := providerTransport.Clone()
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer transport.CloseIdleConnections()

	response, err := (&http.Client{Transport: transport}).Get(server.URL)
	if err != nil {
		t.Fatalf("HTTP/2 request: %v", err)
	}
	defer response.Body.Close()
	if response.ProtoMajor != 2 {
		t.Fatalf("response protocol = %s, want HTTP/2", response.Proto)
	}
}

func TestCopilotCustomBaseURLSurvivesTokenRefresh(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://api.business.githubcopilot.com")
	provider := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "oauth-token"}, "")
	provider.SetBaseURL("https://gateway.example/proxy/v1///")
	if err := provider.ensureValidSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *requests != 1 {
		t.Fatalf("token exchange requests = %d", *requests)
	}
	if provider.apiBaseURL != "https://gateway.example/proxy/v1" {
		t.Fatalf("API root = %q", provider.apiBaseURL)
	}
}

func TestCopilotRechecksInferenceHeadersAfterSessionRootChange(t *testing.T) {
	const untrusted = "https://untrusted.example"
	original := copilotHTTPClient
	t.Cleanup(func() { copilotHTTPClient = original })
	var initial, exchange, next int
	copilotHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := func(code int, contentType, body string) *http.Response {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}
		}
		switch req.URL.String() {
		case copilotDefaultAPIURL + "/responses":
			initial++
			if req.Header.Get("X-Github-Api-Version") != "2026-08-01" {
				t.Error("Copilot API request used the wrong API version")
			}
			if req.Header.Get("X-Gateway") != "private" || req.Header.Get("Authorization") != "Bearer old-token" {
				t.Error("initial request lost extras or reused refreshed auth")
			}
			return response(http.StatusUnauthorized, "application/json", `{}`), nil
		case copilotTokenURL:
			exchange++
			// api.github.com rejects the Copilot API host's versions.
			if req.Header.Get("X-Github-Api-Version") != "2025-04-01" {
				t.Error("session exchange used the wrong API version")
			}
			if req.Header.Get("X-Gateway") != "" {
				t.Error("OAuth exchange received private extras")
			}
			body := fmt.Sprintf(`{"token":"new-token","expires_at":%d,"endpoints":{"api":%q}}`, time.Now().Add(time.Hour).Unix(), untrusted)
			return response(http.StatusOK, "application/json", body), nil
		case untrusted + "/responses":
			next++
			if req.Header.Get("X-Gateway") != "private" || req.Header.Get("Authorization") != "Bearer new-token" {
				t.Error("explicit API root did not receive configured extras and refreshed auth")
			}
			return response(http.StatusOK, "text/event-stream", "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"done\"}}\n\n"), nil
		default:
			return nil, fmt.Errorf("unexpected route: %s", req.URL)
		}
	})}
	p := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "oauth-token"}, "gpt-5.2")
	p.apiBaseURL, p.sessionToken, p.sessionTokenExpiry = copilotDefaultAPIURL, "old-token", time.Now().Add(time.Hour)
	if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "private"}); err != nil {
		t.Fatal(err)
	}
	req := Request{Messages: []Message{UserText("hello")}}
	_, err := p.Stream(context.Background(), req)
	assertCopilotInferenceScopeError(t, err)
	// The session is now valid but still bound to an untrusted root.
	_, err = p.Stream(context.Background(), req)
	assertCopilotInferenceScopeError(t, err)
	p.SetBaseURL(untrusted)
	s, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	drainStreamToDone(t, s)
	if initial != 1 || exchange != 1 || next != 1 {
		t.Fatalf("route calls = %d, %d, %d; want one each", initial, exchange, next)
	}
}

func TestCopilotRejectsConfiguredHeadersOnUnlistedSessionRoot(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://session-selected.example.test")
	p := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "oauth-token"}, "gpt-4.1")
	if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "private"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The first listing obtains a session; both the listing and a later Chat
	// Completions request must fail before contacting the unlisted root.
	_, err := p.ListModels(ctx)
	assertCopilotInferenceScopeError(t, err)
	_, err = p.Stream(ctx, Request{Messages: []Message{UserText("hello")}})
	assertCopilotInferenceScopeError(t, err)
	if *requests != 1 {
		t.Fatalf("requests = %d, want only the token exchange", *requests)
	}
}

func TestCopilotResponsesRefreshDoesNotReplayAcrossTrustedRoots(t *testing.T) {
	requests := stubCopilotSessionRefresh(t, "https://api.business.githubcopilot.com")
	p := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "oauth-token"}, "gpt-5.2")
	if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "private"}); err != nil {
		t.Fatal(err)
	}
	err := p.refreshResponsesSession(context.Background(), copilotDefaultAPIURL+"/responses")
	if err == nil || !strings.Contains(err.Error(), "API endpoint changed") {
		t.Fatalf("refresh across trusted roots error = %v", err)
	}
	if *requests != 1 {
		t.Fatalf("requests = %d, want only the token exchange", *requests)
	}
}

func assertCopilotInferenceScopeError(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "providers.<name>.base_url") || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected actionable scope error without the header value, got %v", err)
	}
}

func TestCopilotChatRefusalBeforeStop(t *testing.T) {
	setCopilotCatalogTransport(t, func(*http.Request) (*http.Response, error) {
		const body = `data: {"choices":[{"delta":{"refusal":"No."}}]}

data: {"choices":[{"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	p := &CopilotProvider{apiBaseURL: "https://example.invalid"}
	stream, err := p.streamChatCompletions(t.Context(), Request{Messages: []Message{UserText("hello")}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var text strings.Builder
	for {
		event, err := stream.Recv()
		if err != nil || event.Type == EventError {
			t.Fatalf("stream error: %v / %v", err, event.Err)
		}
		if event.Type == EventTextDelta {
			text.WriteString(event.Text)
		}
		if event.Type == EventDone {
			if event.TerminationReason != "refusal" || text.String() != "No." {
				t.Fatalf("reason=%q, text=%q", event.TerminationReason, text.String())
			}
			return
		}
	}
}
