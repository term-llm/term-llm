package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
)

func providerCheck(t *testing.T, s *Service, name string, want int) providercheck.Result {
	t.Helper()
	admin, csrf := loginAdmin(t, s)
	w := adminRequest(s, "POST", "providers/"+name+"/test", nil, admin, csrf)
	var got providercheck.Result
	if w.Code != want {
		t.Fatalf("test %s: HTTP %d %s", name, w.Code, w.Body)
	}
	if want == 200 && json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("invalid reply %s", w.Body)
	}
	for _, private := range []string{"synthetic-new-access", "synthetic-github-token", "synthetic-old-access", "real-upstream-key"} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatal("check reply leaked a credential")
		}
	}
	return got
}

func TestProviderCheckCopilotAccountRefreshesAndListsModels(t *testing.T) {
	var models atomic.Int32
	status := http.StatusOK
	var upstreamURL string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			json.NewEncoder(w).Encode(map[string]any{"token": "synthetic-new-access", "expires_at": time.Now().Add(time.Hour).Unix(), "endpoints": map[string]string{"api": upstreamURL}})
			return
		}
		models.Add(1)
		if r.Method != "GET" || r.URL.Path != "/api/models" || r.Header.Get("Authorization") != "Bearer synthetic-new-access" || r.Header.Get("Copilot-Integration-Id") != "vscode-chat" {
			t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"data":[{"id":"gpt-4.1"},{"id":"claude-sonnet-4"},{"id":"o4-mini"}]}`)
	}))
	defer up.Close()
	upstreamURL = up.URL
	s := testService(t)
	testAccount(t, s, "copilot", up, true)
	r := accountRoute(up.URL)
	r.Provider, r.Profile = "copilot", "copilot"
	r.Allow = []string{"POST /responses", "GET /models"}
	configureAccount(t, s, r)

	got := providerCheck(t, s, "copilot", 200)
	if !got.OK || got.Status != 200 || got.Models != 3 || got.Route != r.Name || strings.Join(got.Sample, ",") != "gpt-4.1,claude-sonnet-4,o4-mini" {
		t.Fatalf("unexpected result %+v", got)
	}
	status = http.StatusForbidden
	if got = providerCheck(t, s, "copilot", 200); got.OK || got.Status != 403 || !strings.Contains(got.Message, "rejected") {
		t.Fatalf("rejection not reported: %+v", got)
	}
	if models.Load() != 2 {
		t.Fatalf("probe calls = %d", models.Load())
	}

	// A route policy that forbids model listing is never bypassed by the check.
	r.Allow = []string{"POST /responses"}
	configureAccount(t, s, r)
	if got = providerCheck(t, s, "copilot", 200); got.OK || !strings.Contains(got.Message, "policy") || models.Load() != 2 {
		t.Fatalf("policy bypassed: %+v", got)
	}
}

func TestProviderCheckStaticKeyAndAvailability(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("X-Upstream-Key") != "Real real-upstream-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"m1"}]}`)
	}))
	defer up.Close()
	s := testService(t)
	keyed := route("keyed", "/keyed/", up.URL+"/v1", "Authorization", "key")
	keyed.Profile = "openai"
	custom := route("custom", "/custom/", up.URL, "Authorization", "key")
	configure(t, s, Config{Routes: []Route{keyed, custom}}, map[string]material{"key": {Value: "real-upstream-key"}})

	if got := providerCheck(t, s, "keyed", 200); !got.OK || got.Models != 1 || got.Message != "Connected — 1 model available" {
		t.Fatalf("static key check: %+v", got)
	}
	if got := providerCheck(t, s, "custom", 200); got.OK || got.Route != "" || !strings.Contains(got.Message, "No automatic test") {
		t.Fatalf("untestable provider: %+v", got)
	}
	providerCheck(t, s, "missing", 404)
	admin, _ := loginAdmin(t, s)
	if w := adminRequest(s, "POST", "providers/keyed/test", nil, admin, ""); w.Code != 403 {
		t.Fatalf("check without CSRF: %d", w.Code)
	}
	infos, _ := s.snap.adminProviders(nil)
	testable := map[string]bool{}
	for _, info := range infos {
		testable[info.ID] = info.Testable
	}
	if !testable["keyed"] || testable["custom"] {
		t.Fatalf("testable flags %+v", testable)
	}
}
