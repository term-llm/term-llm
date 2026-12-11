package oauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func copilotFixture(t *testing.T, handler http.HandlerFunc) *CopilotDeviceClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := NewCopilotDeviceClient(server.Client())
	c.DeviceCodeURL, c.TokenURL, c.UserURL, c.SessionURL, c.CopilotUserURL = server.URL+"/device", server.URL+"/token", server.URL+"/user", server.URL+"/session", server.URL+"/copilot-user"
	now := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return now }
	c.sleep = func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
	return c
}

func TestCopilotDeviceFlow(t *testing.T) {
	polls := 0
	c := copilotFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device":
			if r.FormValue("client_id") != CopilotClientID || r.FormValue("scope") != CopilotScope {
				t.Error("device request")
			}
			io.WriteString(w, `{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`)
		case "/token":
			polls++
			switch polls {
			case 1:
				io.WriteString(w, `{"error":"authorization_pending"}`)
			case 2:
				io.WriteString(w, `{"error":"slow_down"}`)
			default:
				io.WriteString(w, `{"access_token":"gho_fixture","token_type":"bearer"}`)
			}
		case "/user":
			if r.Header.Get("Authorization") != "token gho_fixture" {
				t.Error("user auth")
			}
			// Like GitHub, reject API versions the public REST API does not support.
			if v := r.Header.Get("X-Github-Api-Version"); v != "" && v != gitHubRESTAPIVersion {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"message":"Bad Request"}`)
				return
			}
			io.WriteString(w, `{"id":4242,"login":"octocat"}`)
		case "/session":
			if r.Header.Get("Authorization") != "token gho_fixture" || r.Header.Get("Editor-Version") == "" {
				t.Error("session headers")
			}
			io.WriteString(w, `{"token":"tid=fixture","expires_at":1700003600,"endpoints":{"api":"https://api.business.githubcopilot.com"}}`)
		}
	})
	ctx := context.Background()
	device, err := c.RequestDeviceCode(ctx)
	if err != nil || device.UserCode != "ABCD-1234" {
		t.Fatal(device, err)
	}
	token, err := c.PollToken(ctx, device)
	if err != nil || token != "gho_fixture" || polls != 3 {
		t.Fatal(token, err, polls)
	}
	if id, err := c.UserID(ctx, token); err != nil || id != "4242" {
		t.Fatal(id, err)
	}
	session, err := c.Session(ctx, token)
	if err != nil || session.Token != "tid=fixture" || session.APIURL != "https://api.business.githubcopilot.com" {
		t.Fatal(session, err)
	}
}

func TestCopilotDeviceFlowFailures(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{
		"foreign verification page": `{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://evil.example/login/device","expires_in":900,"interval":5}`,
		"unsafe user code":          `{"device_code":"dc","user_code":"<b>x</b>","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`,
		"missing device code":       `{"user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900}`,
	} {
		c := copilotFixture(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
		if _, err := c.RequestDeviceCode(ctx); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for reply, want := range map[string]error{
		`{"error":"access_denied"}`: ErrCopilotAccessDenied,
		`{"error":"expired_token"}`: ErrCopilotDeviceCodeExpired,
	} {
		c := copilotFixture(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, reply) })
		if _, err := c.PollToken(ctx, &CopilotDeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 900, Interval: 5}); !errors.Is(err, want) {
			t.Errorf("%s: %v", reply, err)
		}
	}
	pending := copilotFixture(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"error":"authorization_pending"}`) })
	if _, err := pending.PollToken(ctx, &CopilotDeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 30, Interval: 5}); !errors.Is(err, ErrCopilotDeviceCodeExpired) {
		t.Errorf("never-approved code: %v", err)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		c := copilotFixture(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if _, err := c.Session(ctx, "gho_fixture"); !errors.Is(err, ErrCopilotNotEntitled) {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
}

func TestCopilotEntitlement(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"chat enabled", 200, `{"chat_enabled":true,"endpoints":{"api":"https://api.individual.githubcopilot.com"}}`, nil},
		{"can sign up for Free", 200, `{"chat_enabled":false,"can_signup_for_limited":true}`, ErrCopilotNotSignedUp},
		{"no seat", 200, `{"chat_enabled":false,"can_signup_for_limited":false}`, ErrCopilotNotEntitled},
		// A GitHub hiccup or an unfamiliar reply is never reported as a missing plan.
		{"lookup failed", 502, `{}`, nil},
		{"field missing", 200, `{"login":"octocat"}`, nil},
	} {
		c := copilotFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/copilot-user" || r.Header.Get("Authorization") != "token gho_fixture" || r.Header.Get("Editor-Version") == "" {
				t.Errorf("%s: unexpected request %s", tc.name, r.URL.Path)
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		})
		if err := c.CheckEntitlement(ctx, "gho_fixture"); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}
