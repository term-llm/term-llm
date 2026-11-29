package clibin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestParseVibeModelOptions(t *testing.T) {
	for _, raw := range []string{``, `null`, `{}`, `not json`, `[{"id":"mode","currentValue":"accept-edits"}]`} {
		if _, ok := parseVibeModelOptions(json.RawMessage(raw)); ok {
			t.Errorf("parseVibeModelOptions(%s) found a model option", raw)
		}
	}
	option, ok := parseVibeModelOptions(json.RawMessage(`[{"id":"model","currentValue":"glm-5-3","options":[{"value":"glm-5-3","name":"GLM"},{"value":"mistral-large-4-0-3"}]}]`))
	if !ok || option.CurrentValue != "glm-5-3" || len(option.Options) != 2 || option.Options[0].Name != "GLM" {
		t.Fatalf("parseVibeModelOptions = %+v, %t", option, ok)
	}
}

func TestVibeListedModels(t *testing.T) {
	for _, raw := range []string{``, `null`, `[]`, `[{"id":"mode"}]`, `[{"id":"model","currentValue":"x","options":[]}]`, `[{"id":"model","options":[{"value":"bad id"},{"value":""}]}]`} {
		if _, err := vibeListedModels(json.RawMessage(raw)); err == nil {
			t.Errorf("vibeListedModels(%s) accepted an unusable catalog", raw)
		}
	}
	models, err := vibeListedModels(json.RawMessage(`[{"id":"model","currentValue":"glm-5-3","options":[{"value":"mistral-large-4-0-3","name":"Mistral Large"},{"value":"glm-5-3"},{"value":"glm-5-3"},{"value":"bad id"}]}]`))
	if err != nil {
		t.Fatalf("vibeListedModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "mistral-large-4-0-3" || models[0].DisplayName != "Mistral Large" || models[1].ID != "glm-5-3" {
		t.Fatalf("models = %+v", models)
	}
}

// installFakeVibeACPWithModels installs a vibe-acp stand-in whose session/new
// response carries a multi-entry model catalog, and returns its log path.
func installFakeVibeACPWithModels(t *testing.T) string {
	t.Helper()
	script := strings.Replace(fakeVibeACP, `\"configOptions\":[{\"id\":\"model\",\"currentValue\":\"glm-5-3\",\"options\":[{\"value\":\"glm-5-3\"}]}]`,
		`\"configOptions\":[{\"id\":\"model\",\"currentValue\":\"glm-5-3\",\"options\":[{\"value\":\"mistral-large-4-0-3\",\"name\":\"Mistral Large\"},{\"value\":\"glm-5-3\"},{\"value\":\"glm-5-3\"},{\"value\":\"bad id\"}]}]`, 1)
	if script == fakeVibeACP {
		t.Fatal("fake vibe-acp session/new response not found for replacement")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, vibeACPBinary), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	logPath := filepath.Join(t.TempDir(), "vibe.log")
	t.Setenv("VIBE_FAKE_LOG", logPath)
	t.Setenv("MISTRAL_API_KEY", "must-not-leak")
	return logPath
}

func TestVibeBinListModelsReadsLiveCatalogAndCachesIt(t *testing.T) {
	logPath := installFakeVibeACPWithModels(t)

	p := NewVibeBinProvider("", nil)
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "mistral-large-4-0-3" || models[0].DisplayName != "Mistral Large" || models[1].ID != "glm-5-3" {
		t.Fatalf("models = %+v", models)
	}

	// The listing must not send a prompt; only the ACP handshake runs.
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), `"method":"session/prompt"`) {
		t.Fatalf("ListModels sent a prompt:\n%s", log)
	}
	if strings.Contains(string(log), "ENV MISTRAL_API_KEY=unset") == false {
		t.Fatalf("inherited MISTRAL_API_KEY reached vibe-acp:\n%s", log)
	}

	// The live list is cached for pickers and shell completion.
	cached := GetCachedVibeBinModels()
	if len(cached) != 2 || cached[0] != "mistral-large-4-0-3" || cached[1] != "glm-5-3" {
		t.Fatalf("cached models = %v", cached)
	}
}

func TestVibeBinListModelsWithoutBinary(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	_, err := NewVibeBinProvider("", nil).ListModels(context.Background())
	var userErr *UserFacingProviderError
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Summary, "not installed") {
		t.Fatalf("ListModels error = %v, want a not-installed user-facing error", err)
	}
}

func TestRefreshVibeBinModelsIfStaleSkipsFreshCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no vibe-acp: any spawn would fail
	RefreshVibeBinCacheSync([]core.ModelInfo{{ID: "glm-5-3"}})
	if err := RefreshVibeBinModelsIfStale(context.Background(), "", nil); err != nil {
		t.Fatalf("fresh cache must not trigger a vibe-acp spawn: %v", err)
	}
}
