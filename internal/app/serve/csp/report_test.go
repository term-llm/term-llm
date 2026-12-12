package csp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var testScope = Scope{Hosts: []string{"host"}, Prefixes: []string{"/chat"}}

func postReportFrom(r *Recorder, peer, contentType, body string) int {
	req := httptest.NewRequest(http.MethodPost, ReportPath, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	r.serve(w, req, peer, testScope)
	return w.Code
}

func postReport(r *Recorder, contentType, body string) int {
	return postReportFrom(r, "192.0.2.1", contentType, body)
}

func legacy(document, directive, blocked, source string) string {
	return `{"csp-report":{"document-uri":"` + document + `","effective-directive":"` + directive +
		`","blocked-uri":"` + blocked + `","source-file":"` + source + `"}}`
}

func TestRecorderNormalizesAndAttributesLegacyReports(t *testing.T) {
	r := NewRecorder()
	body := `{"csp-report":{"document-uri":"https://host/chat/s/secret?token=x","violated-directive":"connect-src 'self'",` +
		`"blocked-uri":"https://evil.example.com/collect?data=secret","source-file":"https://host/chat/extensions/0123456789abcdef0123/weather/main.js?v=1",` +
		`"disposition":"report","script-sample":"fetch(secret)"}}`
	if code := postReport(r, "application/csp-report", body); code != http.StatusNoContent {
		t.Fatalf("status = %d", code)
	}
	got := r.Recent()
	if len(got) != 1 {
		t.Fatalf("violations = %#v", got)
	}
	v := got[0]
	if v.Directive != "connect-src" || v.Blocked != "https://evil.example.com" || v.Extension != "weather" ||
		v.SourcePath != "/chat/extensions/0123456789abcdef0123/weather/main.js" || v.Disposition != "report" || v.Count != 1 {
		t.Fatalf("violation = %#v", v)
	}

	// App code is unattributed; keywords are kept as-is.
	postReport(r, "application/csp-report", legacy("https://host/chat/", "script-src-elem", "inline", "https://host/chat/assets/app.js"))
	if v := r.Recent()[0]; v.Extension != "" || v.Blocked != "inline" || v.Directive != "script-src-elem" {
		t.Fatalf("app violation = %#v", v)
	}
}

func TestRecorderReportsAPIBatch(t *testing.T) {
	r := NewRecorder()
	body := `[{"type":"csp-violation","url":"https://host/chat/","body":{"effectiveDirective":"img-src","blockedURL":"https://images.example.com/a.png","sourceFile":"https://host/chat/extensions/abc/gallery/x.js","disposition":"enforce"}},` +
		`{"type":"csp-violation","body":{"documentURL":"https://evil.example/chat/","effectiveDirective":"img-src","blockedURL":"https://x.example.com/","sourceFile":"https://host/chat/extensions/abc/gallery/x.js"}},` +
		`{"type":"deprecation","body":{}}]`
	if code := postReport(r, "application/reports+json", body); code != http.StatusNoContent {
		t.Fatalf("status = %d", code)
	}
	got := r.Recent()
	if len(got) != 1 || got[0].Extension != "gallery" || got[0].Blocked != "https://images.example.com" || got[0].Disposition != "enforce" {
		t.Fatalf("violations = %#v", got)
	}
}

func TestRecorderDropsOutOfScopeReports(t *testing.T) {
	r := NewRecorder()
	ext := "https://host/chat/extensions/abc/weather/main.js"
	for name, body := range map[string]string{
		"no document":        legacy("", "connect-src", "https://a.example.com", ext),
		"other host":         legacy("https://attacker.example/chat/", "connect-src", "https://a.example.com", ext),
		"host suffix":        legacy("https://host.attacker.example/chat/", "connect-src", "https://a.example.com", ext),
		"outside base path":  legacy("https://host/other/", "connect-src", "https://a.example.com", ext),
		"base path prefix":   legacy("https://host/chatter/", "connect-src", "https://a.example.com", ext),
		"foreign source":     legacy("https://host/chat/", "connect-src", "https://a.example.com", "https://attacker.example/extensions/abc/weather/main.js"),
		"non-http document":  legacy("file:///chat/", "connect-src", "https://a.example.com", ext),
		"credentials in uri": legacy("https://host@attacker.example/chat/", "connect-src", "https://a.example.com", ext),
	} {
		if code := postReport(r, "application/csp-report", body); code != http.StatusNoContent {
			t.Errorf("%s: status %d", name, code)
		}
		if got := r.Recent(); len(got) != 0 {
			t.Fatalf("%s: forged report recorded: %#v", name, got)
		}
	}
	// Default ports, case and browser-extension sources stay in scope.
	for _, body := range []string{
		legacy("https://HOST:443/chat", "img-src", "https://a.example.com", ""),
		legacy("http://host:80/chat/x", "img-src", "https://b.example.com", "chrome-extension://abc/x.js"),
	} {
		postReport(r, "application/csp-report", body)
	}
	if got := r.Recent(); len(got) != 2 {
		t.Fatalf("in-scope reports = %#v", got)
	}
}

func TestRecorderRejectsBadRequests(t *testing.T) {
	r := NewRecorder()
	big := `{"csp-report":{"effective-directive":"img-src","blocked-uri":"` + strings.Repeat("a", MaxReportBytes) + `"}}`
	for name, tc := range map[string]struct {
		method, contentType, body string
		want                      int
	}{
		"get":          {http.MethodGet, "", "", http.StatusMethodNotAllowed},
		"too large":    {http.MethodPost, "application/csp-report", big, http.StatusRequestEntityTooLarge},
		"content type": {http.MethodPost, "text/plain", `{"csp-report":{}}`, http.StatusBadRequest},
		"malformed":    {http.MethodPost, "application/csp-report", `{`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, ReportPath, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		w := httptest.NewRecorder()
		r.serve(w, req, "192.0.2.1", testScope)
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, tc.want)
		}
	}
	if len(r.Recent()) != 0 {
		t.Fatalf("rejected reports were recorded: %#v", r.Recent())
	}
	// Invalid directives are accepted but not stored.
	postReport(r, "application/csp-report", legacy("https://host/chat/", "<script>", "x", ""))
	if len(r.Recent()) != 0 {
		t.Fatal("invalid directive recorded")
	}
}

func TestRecorderRateLimitsPerPeerAndGlobally(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	r := newRecorder(func() time.Time { return now })
	report := func(peer string, i int) int {
		return postReportFrom(r, peer, "application/csp-report",
			legacy("https://host/chat/", "img-src", "https://h"+strings.Repeat("x", i%5)+".example.com/", ""))
	}
	for i := 0; i < peerBurst; i++ {
		if code := report("192.0.2.1", i); code != http.StatusNoContent {
			t.Fatalf("report %d: status %d", i, code)
		}
	}
	if code := report("192.0.2.1", 0); code != http.StatusTooManyRequests {
		t.Fatalf("peer burst exceeded: status %d", code)
	}
	// One noisy peer does not exhaust another's budget.
	if code := report("192.0.2.2", 0); code != http.StatusNoContent {
		t.Fatalf("second peer: status %d", code)
	}
	now = now.Add(peerRefill)
	if code := report("192.0.2.1", 0); code != http.StatusNoContent {
		t.Fatalf("after refill: status %d", code)
	}
	// Many peers together hit the global cap.
	limited := false
	for i := 0; i < globalBurst; i++ {
		if report(fmt.Sprintf("198.51.100.%d", i), 0) == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("global cap never applied")
	}

	// Coalesced with counts, and the ring is bounded.
	if got := r.Recent(); len(got) != 5 {
		t.Fatalf("coalesced violations = %d entries", len(got))
	}
	for i := 0; i < MaxViolations+10; i++ {
		r.Record(Violation{Directive: "connect-src", Blocked: "https://a.example.com", SourcePath: "/p/" + strings.Repeat("x", i)})
	}
	if got := r.Recent(); len(got) != MaxViolations || got[0].SourcePath != "/p/"+strings.Repeat("x", MaxViolations+9) {
		t.Fatalf("ring = %d entries, newest %q", len(got), got[0].SourcePath)
	}
}

func TestHostReportScopesHubRequests(t *testing.T) {
	h := NewHost(ModeReportOnly)
	send := func(viaHub bool, document string) {
		req := httptest.NewRequest(http.MethodPost, "http://node:8080"+ReportPath, strings.NewReader(legacy(document, "connect-src", "https://a.example.com", "")))
		req.Header.Set("Content-Type", "application/csp-report")
		req.Header.Set("X-Forwarded-Host", "hub.example.com")
		req.Header.Set("X-Term-LLM-Public-Prefix", "/node/n1")
		h.Report(httptest.NewRecorder(), req, "/ui", viaHub)
	}
	send(false, "https://hub.example.com/node/n1/") // client-supplied forwarding headers are ignored
	if got := h.Status().Violations; len(got) != 0 {
		t.Fatalf("unauthenticated X-Forwarded-Host honoured: %#v", got)
	}
	send(true, "https://hub.example.com/elsewhere/")
	send(true, "https://hub.example.com/node/n1/s/1")
	send(true, "http://node:8080/ui/")
	if got := h.Status().Violations; len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("hub-scoped violations = %#v", got)
	}
}

func TestNilRecorderDiscards(t *testing.T) {
	var r *Recorder
	if code := postReport(r, "application/csp-report", `{}`); code != http.StatusNoContent {
		t.Fatalf("status = %d", code)
	}
	if got := r.Recent(); got == nil || len(got) != 0 {
		t.Fatalf("Recent = %#v", got)
	}
}
