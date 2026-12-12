package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/csp"
)

var inlineScriptPattern = regexp.MustCompile(`<script>([^<]*)</script>`)

func shellResponse(t *testing.T, s *serveServer, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleUI(w, httptest.NewRequest(http.MethodGet, target, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status %d", target, w.Code)
	}
	return w
}

func TestShellCSPHeadersPerMode(t *testing.T) {
	for _, tc := range []struct {
		mode       csp.Mode
		reportOnly bool
		enforced   string
	}{
		{"", true, csp.Baseline},
		{csp.ModeReportOnly, true, csp.Baseline},
		{csp.ModeOff, false, csp.Baseline},
		{csp.ModeEnforce, false, ""},
	} {
		s := &serveServer{cfg: serveServerConfig{ui: true, basePath: "/chat"}, csp: csp.NewHost(tc.mode)}
		w := shellResponse(t, s, "/")
		policy := w.Header().Get(csp.HeaderReportOnly)
		if tc.mode == csp.ModeEnforce {
			policy = w.Header().Get(csp.HeaderEnforce)
		} else if got := w.Header().Get(csp.HeaderEnforce); got != tc.enforced {
			t.Errorf("%q: enforced = %q, want %q", tc.mode, got, tc.enforced)
		}
		if tc.mode == csp.ModeOff {
			if policy != "" {
				t.Errorf("off mode sent report-only policy %q", policy)
			}
			continue
		}
		if tc.reportOnly != (w.Header().Get(csp.HeaderReportOnly) != "") {
			t.Errorf("%q: report-only header presence wrong", tc.mode)
		}
		if !strings.Contains(policy, "report-uri /chat/v1/csp-report") || !strings.Contains(policy, "connect-src 'self';") {
			t.Errorf("%q: policy = %s", tc.mode, policy)
		}
		// Every inline bootstrap script is allowed by hash, nothing more broad.
		scripts := inlineScriptPattern.FindAllStringSubmatch(w.Body.String(), -1)
		if len(scripts) == 0 {
			t.Fatal("shell has no inline scripts to hash")
		}
		for _, m := range scripts {
			if hash := csp.ScriptHash([]byte(m[1])); !strings.Contains(policy, hash) {
				t.Errorf("%q: policy lacks hash for %q", tc.mode, m[1])
			}
		}
	}
}

func cspExtensionFixture(t *testing.T) *serveExtensions {
	t.Helper()
	e := extensionFixture(t)
	root := e.manager.Status().Directory
	manifest := "title: Dracula\nformat_version: 1\ncss: style.css\njs: main.js\npermissions:\n  connect: [https://api.example.com]\n  img: [https://img.example.com]\n  font: [https://fonts.example.com]\n"
	if err := os.WriteFile(filepath.Join(root, "dracula", "extension.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	disabled := filepath.Join(root, "unused")
	if err := os.MkdirAll(disabled, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range map[string]string{"extension.yaml": "title: Unused\nformat_version: 1\ncss: s.css\npermissions:\n  connect: [https://disabled.example.com]\n", "s.css": "a{}"} {
		if err := os.WriteFile(filepath.Join(disabled, n), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.reload(); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestShellCSPIncludesEnabledExtensionHosts(t *testing.T) {
	e := cspExtensionFixture(t)
	s := &serveServer{cfg: serveServerConfig{ui: true, basePath: "/chat", requireAuth: true, token: "secret"}, extensions: e}

	// Hosts apply even before the page is authenticated: a bearer-token page
	// starts extensions after sign-in without reloading.
	policy := shellResponse(t, s, "/").Header().Get(csp.HeaderReportOnly)
	for _, want := range []string{"connect-src 'self' https://api.example.com", "img-src 'self' data: blob: https://img.example.com", "font-src 'self' data: https://fonts.example.com"} {
		if !strings.Contains(policy, want) {
			t.Errorf("policy missing %q: %s", want, policy)
		}
	}
	if strings.Contains(policy, "disabled.example.com") {
		t.Fatalf("disabled extension widened policy: %s", policy)
	}
	if safe := shellResponse(t, s, "/?safe-mode=1").Header().Get(csp.HeaderReportOnly); strings.Contains(safe, "example.com") {
		t.Fatalf("safe mode must not include extension hosts: %s", safe)
	}

	// The authorized variant splices extension links; hashes must still cover the final page.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.handleUI(w, r)
	if !strings.Contains(w.Body.String(), "data-extension") {
		t.Fatal("authorized shell lacks extension links")
	}
	for _, m := range inlineScriptPattern.FindAllStringSubmatch(w.Body.String(), -1) {
		if !strings.Contains(w.Header().Get(csp.HeaderReportOnly), csp.ScriptHash([]byte(m[1]))) {
			t.Fatalf("authorized policy lacks hash for %q", m[1])
		}
	}
}

func TestCSPReportEndpointIsPublicAndFeedsExtensionStatus(t *testing.T) {
	e := cspExtensionFixture(t)
	s := &serveServer{cfg: serveServerConfig{ui: true, basePath: "/chat", requireAuth: true, token: "secret"}, extensions: e, csp: csp.NewHost(csp.ModeReportOnly)}
	e.manager.SetCSPStatus(func() any { return s.csp.Status() })
	handler := s.httpHandler()
	generation := e.manager.Status().Generation
	report := `{"csp-report":{"document-uri":"http://example.com/chat/s/1","effective-directive":"connect-src","blocked-uri":"https://evil.example.com/x?secret=1","source-file":"http://example.com/chat/extensions/` + generation + `/dracula/main.js"}}`
	req := httptest.NewRequest(http.MethodPost, "/chat/v1/csp-report", strings.NewReader(report))
	req.Header.Set("Content-Type", "application/csp-report")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("report without credentials: status %d %s", w.Code, w.Body)
	}
	// A report about another site's document is dropped.
	forged := httptest.NewRequest(http.MethodPost, "/chat/v1/csp-report", strings.NewReader(strings.Replace(report, "example.com/chat", "attacker.example/chat", 1)))
	forged.Header.Set("Content-Type", "application/csp-report")
	handler.ServeHTTP(httptest.NewRecorder(), forged)

	status := httptest.NewRequest(http.MethodGet, "/chat/admin/extensions/status", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, status)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status must stay authenticated: %d", w.Code)
	}
	status.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, status)
	var body struct {
		Entries []struct {
			ID          string              `json:"id"`
			Permissions map[string][]string `json:"permissions"`
		} `json:"entries"`
		CSP struct {
			Mode       string          `json:"mode"`
			Violations []csp.Violation `json:"violations"`
		} `json:"csp"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("status: %v %s", err, w.Body)
	}
	if body.CSP.Mode != "report-only" || len(body.CSP.Violations) != 1 || body.CSP.Violations[0].Extension != "dracula" || body.CSP.Violations[0].Count != 1 || body.CSP.Violations[0].Blocked != "https://evil.example.com" {
		t.Fatalf("csp status = %+v", body.CSP)
	}
	found := false
	for _, entry := range body.Entries {
		if entry.ID == "dracula" {
			found = strings.Join(entry.Permissions["connect"], ",") == "https://api.example.com"
		}
	}
	if !found {
		t.Fatalf("status lacks declared permissions: %s", w.Body)
	}
}
