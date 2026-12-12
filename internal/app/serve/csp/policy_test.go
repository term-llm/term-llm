package csp

import (
	"net/http"
	"strings"
	"testing"
)

func TestParseMode(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Mode
		err  bool
	}{
		{"", ModeReportOnly, false},
		{"report-only", ModeReportOnly, false},
		{" Enforce ", ModeEnforce, false},
		{"off", ModeOff, false},
		{"on", "", true},
		{"report", "", true},
	} {
		got, err := ParseMode(tc.in)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q, err=%v", tc.in, got, err, tc.want, tc.err)
		}
	}
}

func TestApplyHeadersPerMode(t *testing.T) {
	policy := Policy{ScriptHashes: []string{"'sha256-abc'"}, ReportURI: "/chat/v1/csp-report",
		Extra: Sources{Connect: []string{"https://api.example.com"}, Img: []string{"https://img.example.com"}, Font: []string{"https://fonts.example.com"}}}
	full := policy.String()
	for _, want := range []string{
		"default-src 'self'", "script-src 'self' blob: 'sha256-abc'", "style-src 'self' 'unsafe-inline'",
		"img-src 'self' data: blob: https://img.example.com", "font-src 'self' data: https://fonts.example.com",
		"connect-src 'self' https://api.example.com", "frame-src 'self'", "object-src 'none'",
		"base-uri 'self'", "form-action 'self'", "frame-ancestors 'self'", "report-uri /chat/v1/csp-report",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("policy missing %q:\n%s", want, full)
		}
	}
	if strings.Contains(full, "'unsafe-eval'") || strings.Contains(full, "script-src 'self' 'unsafe-inline'") {
		t.Fatalf("policy must not allow eval or inline scripts: %s", full)
	}

	for _, tc := range []struct {
		mode                Mode
		enforce, reportOnly string
	}{
		{ModeReportOnly, Baseline, full},
		{"", Baseline, full},
		{ModeEnforce, full, ""},
		{ModeOff, Baseline, ""},
	} {
		h := http.Header{}
		h.Set(HeaderReportOnly, "stale")
		Apply(h, tc.mode, policy)
		if got := h.Get(HeaderEnforce); got != tc.enforce {
			t.Errorf("%q enforced = %q, want %q", tc.mode, got, tc.enforce)
		}
		if got := h.Get(HeaderReportOnly); got != tc.reportOnly {
			t.Errorf("%q report-only = %q, want %q", tc.mode, got, tc.reportOnly)
		}
	}
}

func TestInlineScriptHashes(t *testing.T) {
	page := []byte(`<head><script>window.A=1;</script><script type="module" src="dist/app.js"></script>` +
		`<SCRIPT>window.B=2;</SCRIPT><script>window.A=1;</script></head>`)
	got := InlineScriptHashes(page)
	want := []string{ScriptHash([]byte("window.A=1;")), ScriptHash([]byte("window.B=2;"))}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("hashes = %v, want %v", got, want)
	}
	// Known vector: echo -n 'alert(1)' | openssl dgst -sha256 -binary | base64
	if h := ScriptHash([]byte("alert(1)")); h != "'sha256-bhHHL3z2vDgxUt0W3dWQOrprscmda2Y5pLsLg4GF+pI='" {
		t.Fatalf("ScriptHash = %s", h)
	}
}

func TestRewriteProxied(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderEnforce, Baseline)
	h.Set(HeaderReportOnly, "default-src 'self'; script-src 'self' 'sha256-node'; report-uri /chat/v1/csp-report;")
	rebase := func(p string) string { return strings.Replace(p, "/chat", "/node/n1", 1) }
	RewriteProxied(h, rebase, []string{"'sha256-hub'"})
	if got, want := h.Get(HeaderReportOnly), "default-src 'self'; script-src 'self' 'sha256-node' 'sha256-hub'; report-uri /node/n1/v1/csp-report"; got != want {
		t.Fatalf("report-only = %q, want %q", got, want)
	}
	if got := h.Get(HeaderEnforce); got != Baseline {
		t.Fatalf("enforced baseline changed: %q", got)
	}

	// Adding a hash to an 'unsafe-inline' policy would disable unsafe-inline.
	h = http.Header{}
	h.Set(HeaderEnforce, "script-src 'self' 'unsafe-inline'")
	RewriteProxied(h, nil, []string{"'sha256-hub'"})
	if got := h.Get(HeaderEnforce); got != "script-src 'self' 'unsafe-inline'" {
		t.Fatalf("unsafe-inline policy rewritten: %q", got)
	}
}

func TestAddedScriptHashes(t *testing.T) {
	got := AddedScriptHashes([]string{"a", "b"}, []string{"a", "c", "b", "d"})
	if strings.Join(got, ",") != "c,d" {
		t.Fatalf("added = %v", got)
	}
}

func TestResolveMode(t *testing.T) {
	for _, tc := range []struct {
		flag, config string
		want         Mode
		err          string
	}{
		{"", "", ModeReportOnly, ""},
		{"", "enforce", ModeEnforce, ""},
		{"off", "enforce", ModeOff, ""},
		{"bogus", "", "", "invalid --csp"},
		{"", "bogus", "", "invalid serve.csp"},
	} {
		got, err := ResolveMode(tc.flag, tc.config)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("(%q,%q) err = %v, want %q", tc.flag, tc.config, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("(%q,%q) = %q, %v; want %q", tc.flag, tc.config, got, err, tc.want)
		}
	}
}

func TestNilHostDefaults(t *testing.T) {
	var h *Host
	header := http.Header{}
	h.ApplyShell(header, []byte("<script>x()</script>"), "/ui", Sources{})
	if header.Get(HeaderEnforce) != Baseline || !strings.Contains(header.Get(HeaderReportOnly), ScriptHash([]byte("x()"))) {
		t.Fatalf("nil host headers = %v", header)
	}
	if st := h.Status(); st.Mode != ModeReportOnly || st.Violations == nil {
		t.Fatalf("nil host status = %+v", st)
	}
}

func TestRewriteProxiedMultiplePolicies(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderReportOnly, "script-src 'self' 'sha256-a'; report-uri /chat/r, script-src 'unsafe-inline'; report-uri /chat/r2")
	RewriteProxied(h, func(p string) string { return strings.Replace(p, "/chat", "/node/n1", 1) }, []string{"'sha256-hub'"})
	want := "script-src 'self' 'sha256-a' 'sha256-hub'; report-uri /node/n1/r, script-src 'unsafe-inline'; report-uri /node/n1/r2"
	if got := h.Get(HeaderReportOnly); got != want {
		t.Fatalf("rewritten = %q\nwant      %q", got, want)
	}
}

func TestStyleSources(t *testing.T) {
	got := Policy{Extra: Sources{Style: []string{"https://fonts.googleapis.com"}}}.String()
	if !strings.Contains(got, "style-src 'self' 'unsafe-inline' https://fonts.googleapis.com;") {
		t.Fatalf("policy = %s", got)
	}
}
