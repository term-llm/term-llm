package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	extapp "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/app/serve/extinstall"
	"github.com/term-llm/term-llm/internal/extensions"
)

const (
	installCommitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	installCommitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type installFetcher struct {
	head    string
	commits map[string]map[string][]byte
}

func (f *installFetcher) ResolveCommit(context.Context, extensions.Source) (string, error) {
	return f.head, nil
}

func (f *installFetcher) Download(_ context.Context, _ extensions.Source, commit string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for k, v := range f.commits[commit] {
		files[k] = append([]byte{}, v...)
	}
	return files, nil
}

type installReviewer struct {
	review *extapp.Review
	err    error
	calls  int
}

func (r *installReviewer) Review(context.Context, extapp.ReviewInput) (*extapp.Review, error) {
	r.calls++
	return r.review, r.err
}

func installFixture(t *testing.T) (*serveExtensions, *installFetcher, *installReviewer, *http.ServeMux) {
	t.Helper()
	e := extensionFixture(t)
	f := &installFetcher{head: installCommitA, commits: map[string]map[string][]byte{
		installCommitA: {"extension.yaml": []byte("title: Glow\nformat_version: 1\ncss: style.css\n"), "style.css": []byte("a{}")},
		installCommitB: {"extension.yaml": []byte("title: Glow\nformat_version: 1\ncss: style.css\njs: main.js\n"), "style.css": []byte("a{}"), "main.js": []byte("export function activate(){}\n")},
	}}
	r := &installReviewer{review: &extapp.Review{Summary: "Looks fine.", Model: "fake"}}
	e.install.Host = e
	e.install.Fetcher = f
	e.install.Reviewer = r
	mux := http.NewServeMux()
	(&serveServer{extensions: e}).registerExtensionRoutes(mux)
	return e, f, r, mux
}

func postExtension(t *testing.T, mux *http.ServeMux, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func errorType(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		s, _ := e["type"].(string)
		return s
	}
	return ""
}

func TestSettingsInstallPreviewApplyLeavesExtensionDisabled(t *testing.T) {
	e, _, reviewer, mux := installFixture(t)
	code, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/term-llm-glow"})
	if code != http.StatusOK || plan["id"] != "glow" || plan["has_js"] != false || plan["review_recommended"] != false || plan["risky"] != false {
		t.Fatalf("preview: %d %v", code, plan)
	}
	code, status := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]})
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v", code, status)
	}
	installed, _ := status["installed"].(map[string]any)
	if installed["glow"] == nil {
		t.Fatalf("installed missing glow: %v", status["installed"])
	}
	for _, id := range e.manager.Status().Enabled {
		if id == "glow" {
			t.Fatal("install enabled the extension")
		}
	}
	if reviewer.calls != 0 {
		t.Fatal("apply ran the AI review on its own")
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusGone {
		t.Fatalf("reapply: %d %v", code, out)
	}
}

func TestSettingsInstallNeedsRiskAcceptance(t *testing.T) {
	_, f, _, mux := installFixture(t)
	f.commits[installCommitA] = map[string][]byte{
		"extension.yaml": []byte("title: Glow\nformat_version: 1\njs: main.js\n"),
		"main.js":        []byte("const t = localStorage.getItem('term_llm_token');\n"),
	}
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	if plan["risky"] != true || plan["review_recommended"] != true {
		t.Fatalf("preview: %v", plan)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusConflict || errorType(out) != extinstall.KindRisk {
		t.Fatalf("apply without acceptance: %d %v", code, out)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"], "accept_risk": true}); code != http.StatusOK {
		t.Fatalf("apply with acceptance: %d %v", code, out)
	}
}

func TestSettingsReviewFailureCountsAsRisky(t *testing.T) {
	_, f, reviewer, mux := installFixture(t)
	f.commits[installCommitA] = f.commits[installCommitB]
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	if plan["risky"] != false || plan["review_recommended"] != true {
		t.Fatalf("preview: %v", plan)
	}
	reviewer.review, reviewer.err = nil, errors.New("unparseable reply")
	code, reviewed := postExtension(t, mux, "/admin/extensions/install/review", map[string]any{"plan_id": plan["plan_id"]})
	if code != http.StatusOK || reviewed["risky"] != true || reviewed["review_error"] == "" {
		t.Fatalf("review: %d %v", code, reviewed)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusConflict {
		t.Fatalf("apply after failed review: %d %v", code, out)
	}
}

func TestSettingsReviewUnavailableFallsBackToStaticCheck(t *testing.T) {
	_, f, reviewer, mux := installFixture(t)
	f.commits[installCommitA] = f.commits[installCommitB]
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	reviewer.review, reviewer.err = nil, fmt.Errorf("%w: no provider", extapp.ErrReviewUnavailable)
	_, reviewed := postExtension(t, mux, "/admin/extensions/install/review", map[string]any{"plan_id": plan["plan_id"]})
	if reviewed["risky"] != false || reviewed["review_unavailable"] != true {
		t.Fatalf("review: %v", reviewed)
	}
}

func TestSettingsReviewHighConcernIsRisky(t *testing.T) {
	_, f, reviewer, mux := installFixture(t)
	f.commits[installCommitA] = f.commits[installCommitB]
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	reviewer.review = &extapp.Review{Summary: "Sends your token away.", Concerns: []extapp.Concern{{Severity: "high", File: "main.js", Line: 1, What: "exfiltration"}}}
	_, reviewed := postExtension(t, mux, "/admin/extensions/install/review", map[string]any{"plan_id": plan["plan_id"]})
	if reviewed["risky"] != true {
		t.Fatalf("review: %v", reviewed)
	}
}

func TestSettingsUpdateAddingJavaScriptNeedsApproval(t *testing.T) {
	_, f, _, mux := installFixture(t)
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]})
	if code, up := postExtension(t, mux, "/admin/extensions/update/preview", map[string]string{"id": "glow"}); code != http.StatusOK || up["up_to_date"] != true {
		t.Fatalf("up to date: %d %v", code, up)
	}
	f.head = installCommitB
	_, update := postExtension(t, mux, "/admin/extensions/update/preview", map[string]string{"id": "glow"})
	if update["adds_js"] != true || update["current_commit"] != installCommitA {
		t.Fatalf("update preview: %v", update)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": update["plan_id"]}); code != http.StatusConflict || errorType(out) != extinstall.KindAddsJS {
		t.Fatalf("apply without allow_js: %d %v", code, out)
	}
	code, status := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": update["plan_id"], "allow_js": true})
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v", code, status)
	}
	glow := status["installed"].(map[string]any)["glow"].(map[string]any)
	if glow["previous_commit"] != installCommitA || glow["has_js"] != true {
		t.Fatalf("installed: %v", glow)
	}
	code, status = postExtension(t, mux, "/admin/extensions/rollback", map[string]string{"id": "glow"})
	if code != http.StatusOK || status["installed"].(map[string]any)["glow"].(map[string]any)["commit"] != installCommitA {
		t.Fatalf("rollback: %d %v", code, status)
	}
	code, status = postExtension(t, mux, "/admin/extensions/remove", map[string]string{"id": "glow"})
	if code != http.StatusOK || status["installed"].(map[string]any)["glow"] != nil {
		t.Fatalf("remove: %d %v", code, status)
	}
}

func TestSettingsInstallRefusesFlagEnabledID(t *testing.T) {
	e, _, _, mux := installFixture(t)
	e.flagSet = true
	e.enabledFlag = []string{"dracula", "glow"}
	if err := e.reload(); err != nil {
		t.Fatal(err)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"}); code != http.StatusBadRequest {
		t.Fatalf("preview: %d %v", code, out)
	}
}

func TestSettingsRefusesHandMadeAndInvalidIDs(t *testing.T) {
	_, _, _, mux := installFixture(t)
	for _, path := range []string{"/admin/extensions/remove", "/admin/extensions/rollback"} {
		for _, id := range []string{"dracula", "../dracula"} {
			if code, out := postExtension(t, mux, path, map[string]string{"id": id}); code != http.StatusBadRequest {
				t.Fatalf("%s %s: %d %v", path, id, code, out)
			}
		}
	}
}

func TestSettingsPlansExpire(t *testing.T) {
	e, _, _, mux := installFixture(t)
	now := time.Now()
	e.install.Store.Now = func() time.Time { return now }
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	now = now.Add(extinstall.PlanTTL + time.Second)
	if code, out := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusGone {
		t.Fatalf("expired apply: %d %v", code, out)
	}
	for i := 0; i < extinstall.MaxPending+3; i++ {
		postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	}
	if n := e.install.Store.Len(); n > extinstall.MaxPending {
		t.Fatalf("pending plans = %d", n)
	}
}

func TestSettingsReviewRunsOncePerPlan(t *testing.T) {
	_, f, reviewer, mux := installFixture(t)
	f.commits[installCommitA] = f.commits[installCommitB]
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	reviewer.review = &extapp.Review{Concerns: []extapp.Concern{{Severity: "high", What: "bad"}}}
	postExtension(t, mux, "/admin/extensions/install/review", map[string]any{"plan_id": plan["plan_id"]})
	reviewer.review = &extapp.Review{Summary: "fine"}
	if code, out := postExtension(t, mux, "/admin/extensions/install/review", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusConflict || errorType(out) != "extension_busy" {
		t.Fatalf("second review: %d %v", code, out)
	}
	if code, _ := postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusConflict {
		t.Fatalf("risk cleared by a second review: %d", code)
	}
}

func TestSettingsDiscardDropsPlan(t *testing.T) {
	e, _, _, mux := installFixture(t)
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	if code, _ := postExtension(t, mux, "/admin/extensions/install/discard", map[string]any{"plan_id": plan["plan_id"]}); code != http.StatusOK || e.install.Store.Len() != 0 {
		t.Fatalf("discard: %d, %d pending", code, e.install.Store.Len())
	}
}

func TestSettingsInstallRefusesConfigListedID(t *testing.T) {
	e, _, _, mux := installFixture(t)
	// The fixture's config lists dracula; write an extensions.yaml that doesn't,
	// and list glow in the config instead.
	cfg, _ := os.ReadFile(e.configPath)
	if err := os.WriteFile(e.configPath, bytes.Replace(cfg, []byte("extensions: [dracula]"), []byte("extensions: [dracula, glow]"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.reload(); err != nil {
		t.Fatal(err)
	}
	if err := e.save([]string{}, e.manager.Status().ConfigRevision); err != nil {
		t.Fatal(err)
	}
	if code, out := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"}); code != http.StatusBadRequest {
		t.Fatalf("preview: %d %v", code, out)
	}
}

func TestSettingsRemoveStillListedInConfigWarnsAndRescans(t *testing.T) {
	e, _, _, mux := installFixture(t)
	_, plan := postExtension(t, mux, "/admin/extensions/install/preview", map[string]string{"source": "someone/glow"})
	postExtension(t, mux, "/admin/extensions/install/apply", map[string]any{"plan_id": plan["plan_id"]})
	cfg, _ := os.ReadFile(e.configPath)
	if err := os.WriteFile(e.configPath, bytes.Replace(cfg, []byte("extensions: [dracula]"), []byte("extensions: [dracula, glow]"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	code, status := postExtension(t, mux, "/admin/extensions/remove", map[string]string{"id": "glow"})
	if code != http.StatusOK || status["warning"] == nil {
		t.Fatalf("remove: %d %v", code, status)
	}
	for _, entry := range e.manager.Status().Entries {
		if entry.ID == "glow" {
			t.Fatal("removed extension still in the snapshot")
		}
	}
}

func TestSettingsInstallRoutesRequireAuth(t *testing.T) {
	e := extensionFixture(t)
	e.install.Host = e
	mux := http.NewServeMux()
	(&serveServer{cfg: serveServerConfig{requireAuth: true, token: "secret"}, extensions: e}).registerExtensionRoutes(mux)
	for _, path := range []string{"/admin/extensions/install/preview", "/admin/extensions/update/preview", "/admin/extensions/install/review", "/admin/extensions/install/apply", "/admin/extensions/install/discard", "/admin/extensions/rollback", "/admin/extensions/remove"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"source":"someone/glow","id":"dracula"}`)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a token: %d", path, w.Code)
		}
	}
}
