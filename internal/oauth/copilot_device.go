package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// CopilotDeviceVerificationURL is the only page a Copilot device sign-in
	// may send the user to.
	CopilotDeviceVerificationURL = "https://github.com/login/device"
	// CopilotSessionURL exchanges a GitHub OAuth token for a Copilot session.
	CopilotSessionURL = "https://api.github.com/copilot_internal/v2/token"

	// CopilotUserURL reports whether a GitHub account may use Copilot chat.
	CopilotUserURL = "https://api.github.com/copilot_internal/user"

	githubUserURL         = "https://api.github.com/user"
	maxCopilotReplyBytes  = 128 << 10
	maxCopilotDeviceTime  = 30 * time.Minute
	maxCopilotPollBackoff = 60 * time.Second
)

var (
	// ErrCopilotAccessDenied means the user declined the GitHub authorization.
	ErrCopilotAccessDenied = errors.New("GitHub authorization was denied")
	// ErrCopilotDeviceCodeExpired means the user did not finish in time.
	ErrCopilotDeviceCodeExpired = errors.New("GitHub device authorization expired")
	// ErrCopilotNotEntitled means GitHub accepted the sign-in but refused a
	// Copilot session, usually because the account has no Copilot seat.
	ErrCopilotNotEntitled = errors.New("this GitHub account does not have Copilot access")
	// ErrCopilotNotSignedUp means the account has no Copilot plan but could
	// sign up for Copilot Free.
	ErrCopilotNotSignedUp = errors.New("this GitHub account is not signed up for Copilot")
)

// CopilotSession is a short-lived Copilot API token and its API origin.
type CopilotSession struct {
	Token     string
	ExpiresAt int64
	APIURL    string
}

// CopilotDeviceClient runs GitHub's device flow with a caller-supplied HTTP
// client. Endpoints are fields so tests can point them at fixtures.
type CopilotDeviceClient struct {
	HTTP                                                         *http.Client
	DeviceCodeURL, TokenURL, UserURL, SessionURL, CopilotUserURL string
	now                                                          func() time.Time
	sleep                                                        func(context.Context, time.Duration) error
}

// NewCopilotDeviceClient returns a client for GitHub's production endpoints.
func NewCopilotDeviceClient(client *http.Client) *CopilotDeviceClient {
	return &CopilotDeviceClient{
		HTTP: client, DeviceCodeURL: githubDeviceCodeURL, TokenURL: githubTokenURL,
		UserURL: githubUserURL, SessionURL: CopilotSessionURL, CopilotUserURL: CopilotUserURL,
	}
}

// RequestDeviceCode starts a device authorization and validates what will be
// shown to the user.
func (c *CopilotDeviceClient) RequestDeviceCode(ctx context.Context) (*CopilotDeviceCodeResponse, error) {
	form := url.Values{"client_id": {CopilotClientID}, "scope": {CopilotScope}}
	var device CopilotDeviceCodeResponse
	status, err := c.do(ctx, http.MethodPost, c.DeviceCodeURL, form, "", &device)
	if err != nil {
		return nil, fmt.Errorf("request GitHub device code: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("request GitHub device code: HTTP %d", status)
	}
	if device.DeviceCode == "" || device.ExpiresIn <= 0 || device.Interval < 0 {
		return nil, errors.New("invalid GitHub device response")
	}
	if !validCopilotUserCode(device.UserCode) || device.VerificationURI != CopilotDeviceVerificationURL {
		return nil, errors.New("unexpected GitHub device response")
	}
	return &device, nil
}

// PollToken waits for the user to approve the device code and returns the
// GitHub OAuth token.
func (c *CopilotDeviceClient) PollToken(ctx context.Context, device *CopilotDeviceCodeResponse) (string, error) {
	if device == nil || device.DeviceCode == "" || device.ExpiresIn <= 0 {
		return "", errors.New("invalid GitHub device code")
	}
	lifetime := min(time.Duration(device.ExpiresIn)*time.Second, maxCopilotDeviceTime)
	deadline := c.clock().Add(lifetime)
	interval := time.Duration(max(device.Interval, 5)) * time.Second
	form := url.Values{
		"client_id":   {CopilotClientID},
		"device_code": {device.DeviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	for {
		if err := c.wait(ctx, interval); err != nil {
			return "", err
		}
		if !c.clock().Before(deadline) {
			return "", ErrCopilotDeviceCodeExpired
		}
		var reply CopilotTokenResponse
		status, err := c.do(ctx, http.MethodPost, c.TokenURL, form, "", &reply)
		if err != nil {
			return "", fmt.Errorf("poll GitHub device authorization: %w", err)
		}
		switch reply.Error {
		case "":
			if status != http.StatusOK || reply.AccessToken == "" {
				return "", fmt.Errorf("poll GitHub device authorization: HTTP %d", status)
			}
			return reply.AccessToken, nil
		case "authorization_pending":
		case "slow_down":
			interval = min(interval+5*time.Second, maxCopilotPollBackoff)
		case "expired_token":
			return "", ErrCopilotDeviceCodeExpired
		case "access_denied":
			return "", ErrCopilotAccessDenied
		default:
			return "", errors.New("poll GitHub device authorization: unexpected OAuth error")
		}
	}
}

// UserID returns the stable numeric GitHub user ID for a token. It pins the
// identity so a reconnect cannot silently switch GitHub accounts.
func (c *CopilotDeviceClient) UserID(ctx context.Context, token string) (string, error) {
	var user struct {
		ID int64 `json:"id"`
	}
	status, err := c.do(ctx, http.MethodGet, c.UserURL, nil, token, &user, setGitHubRESTHeaders)
	if err != nil {
		return "", fmt.Errorf("read GitHub user: %w", err)
	}
	if status != http.StatusOK || user.ID <= 0 {
		return "", fmt.Errorf("read GitHub user: HTTP %d", status)
	}
	return strconv.FormatInt(user.ID, 10), nil
}

// CheckEntitlement asks GitHub whether the account may use Copilot chat. Only
// an explicit "no" fails: a failed or malformed lookup is left to Session, so
// a GitHub hiccup is never reported as a missing plan.
func (c *CopilotDeviceClient) CheckEntitlement(ctx context.Context, token string) error {
	var user struct {
		ChatEnabled         *bool `json:"chat_enabled"`
		CanSignupForLimited bool  `json:"can_signup_for_limited"`
	}
	status, err := c.do(ctx, http.MethodGet, c.CopilotUserURL, nil, token, &user, SetCopilotEditorHeaders)
	if err != nil || status != http.StatusOK || user.ChatEnabled == nil || *user.ChatEnabled {
		return nil
	}
	if user.CanSignupForLimited {
		return ErrCopilotNotSignedUp
	}
	return ErrCopilotNotEntitled
}

// Session exchanges a GitHub token for a Copilot session. It returns
// ErrCopilotNotEntitled when GitHub refuses because Copilot is unavailable.
func (c *CopilotDeviceClient) Session(ctx context.Context, token string) (CopilotSession, error) {
	var reply struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	status, err := c.do(ctx, http.MethodGet, c.SessionURL, nil, token, &reply, SetCopilotEditorHeaders)
	if err != nil {
		return CopilotSession{}, fmt.Errorf("start Copilot session: %w", err)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		return CopilotSession{}, ErrCopilotNotEntitled
	case status != http.StatusOK || reply.Token == "" || reply.ExpiresAt <= c.clock().Unix():
		return CopilotSession{}, fmt.Errorf("start Copilot session: HTTP %d", status)
	}
	return CopilotSession{Token: reply.Token, ExpiresAt: reply.ExpiresAt, APIURL: reply.Endpoints.API}, nil
}

// do sends a bounded JSON request. A non-empty token is sent with the GitHub
// "token" scheme; headers adds the endpoint's client headers.
func (c *CopilotDeviceClient) do(ctx context.Context, method, endpoint string, form url.Values, token string, out any, headers ...func(http.Header)) (int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	for _, set := range headers {
		set(req.Header)
	}
	client := c.HTTP
	if client == nil {
		client = oauthHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCopilotReplyBytes+1))
	if err != nil || len(data) > maxCopilotReplyBytes {
		return resp.StatusCode, errors.New("invalid reply")
	}
	if resp.StatusCode == http.StatusOK || form != nil {
		// GitHub reports device-flow states as OAuth errors in JSON bodies.
		if json.Unmarshal(data, out) != nil && resp.StatusCode == http.StatusOK {
			return resp.StatusCode, errors.New("invalid reply")
		}
	}
	return resp.StatusCode, nil
}

// gitHubRESTAPIVersion is a public REST API version. The Copilot editor's
// API version is valid only on Copilot's internal endpoints: the REST API
// rejects it with HTTP 400.
const gitHubRESTAPIVersion = "2022-11-28"

func setGitHubRESTHeaders(h http.Header) {
	h.Set("User-Agent", "term-llm")
	h.Set("X-Github-Api-Version", gitHubRESTAPIVersion)
}

// Copilot editor identity sent by every Copilot client request.
const (
	CopilotUserAgent     = "GitHubCopilotChat/0.35.0"
	CopilotEditorVersion = "vscode/1.107.0"
	CopilotPluginVersion = "copilot-chat/0.35.0"
)

// Copilot uses two API versions. CopilotAPIVersion selects the request and
// response formats on the Copilot API hosts (api.*.githubcopilot.com): model
// catalog, chat completions and responses. 2026-08-01 renamed the catalog's
// cache_price to cache_read_price and adds copilot_usage billing data.
// CopilotGitHubAPIVersion is for GitHub's copilot_internal endpoints on
// api.github.com, which reject the Copilot API host's versions.
const (
	CopilotAPIVersion       = "2026-08-01"
	CopilotGitHubAPIVersion = "2025-04-01"
)

func setCopilotEditor(h http.Header) {
	h.Set("User-Agent", CopilotUserAgent)
	h.Set("Editor-Version", CopilotEditorVersion)
	h.Set("Editor-Plugin-Version", CopilotPluginVersion)
}

// SetCopilotEditorHeaders identifies requests to GitHub's copilot_internal
// endpoints (such as the session exchange) as the Copilot editor client.
func SetCopilotEditorHeaders(h http.Header) {
	setCopilotEditor(h)
	h.Set("X-Github-Api-Version", CopilotGitHubAPIVersion)
}

// SetCopilotAPIHeaders identifies requests to a Copilot API host as the
// Copilot editor client and selects the Copilot API version.
func SetCopilotAPIHeaders(h http.Header) {
	setCopilotEditor(h)
	h.Set("X-Github-Api-Version", CopilotAPIVersion)
}

func (c *CopilotDeviceClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *CopilotDeviceClient) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// GitHub user codes look like "ABCD-1234"; anything else is not displayed.
func validCopilotUserCode(code string) bool {
	if len(code) == 0 || len(code) > 32 {
		return false
	}
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
