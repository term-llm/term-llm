package clibin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// claudeListModelsFixture is trimmed from Claude Code 2.1.303's response to
// the stream-json list_models control request.
const claudeListModelsFixture = `{"type":"system","subtype":"init"}
{"type":"control_response","response":{"subtype":"success","request_id":"other","response":{"models":[{"value":"ignored"}]}}}
{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[` +
	`{"value":"default","resolvedModel":"claude-mythos-5-1","displayName":"Default (recommended)","description":"Mythos 5.1","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"]},` +
	`{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"]},` +
	`{"value":"claude-haiku-4-5-20251001","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku 4.5","supportsThinkingOff":true},` +
	`{"value":"claude-sonnet-4-6","resolvedModel":"claude-sonnet-4-6","displayName":"Sonnet 4.6","supportsEffort":true,"supportedEffortLevels":["low","medium","high","max"]}` +
	`]}}}
`

func TestParseClaudeListModelsOutput(t *testing.T) {
	models, err := parseClaudeListModelsOutput([]byte(claudeListModelsFixture))
	must.NoErr(t, err, "parse")
	want := []struct {
		id      string
		name    string
		efforts []string
	}{
		{"opus", "Opus 5.5", []string{"low", "medium", "high", "xhigh", "max"}},
		{"claude-haiku-4-5-20251001", "Haiku 4.5", nil},
		{"claude-sonnet-4-6", "Sonnet 4.6", []string{"low", "medium", "high", "max"}},
		// "default" is replaced by the model it resolves to.
		{"claude-mythos-5-1", "Mythos 5.1", []string{"low", "medium", "high", "xhigh", "max"}},
	}
	if len(models) != len(want) {
		t.Fatalf("models = %v, want %d entries", modelIDs(models), len(want))
	}
	for i, w := range want {
		got := models[i]
		if got.ID != w.id || got.DisplayName != w.name || !slices.Equal(got.ReasoningEfforts, w.efforts) {
			t.Errorf("models[%d] = %q/%q/%v, want %q/%q/%v", i, got.ID, got.DisplayName, got.ReasoningEfforts, w.id, w.name, w.efforts)
		}
	}
}

func TestParseClaudeListModelsOutputDefaultAlreadyListed(t *testing.T) {
	output := `{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[` +
		`{"value":"default","resolvedModel":"claude-opus-5-5","description":"Opus 5.5"},{"value":"claude-opus-5-5","displayName":"Opus 5.5"}]}}}`
	models, err := parseClaudeListModelsOutput([]byte(output))
	must.NoErr(t, err, "parse")
	if ids := modelIDs(models); !slices.Equal(ids, []string{"claude-opus-5-5"}) {
		t.Fatalf("models = %v, want only claude-opus-5-5", ids)
	}
}

func TestParseClaudeListModelsOutputErrors(t *testing.T) {
	for _, tc := range []struct {
		name, output, want string
	}{
		{"rejected", `{"type":"control_response","response":{"subtype":"error","request_id":"term-llm-list-models","error":"Unsupported control request subtype: list_models"}}`, "Unsupported control request"},
		{"empty", `{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[]}}}`, "no models"},
		{"no response", "not json\n{\"type\":\"result\"}\n", "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseClaudeListModelsOutput([]byte(tc.output))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestClaudeBinListModelsCachesCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := claudeModelsCommandOutput
	t.Cleanup(func() { claudeModelsCommandOutput = original })

	calls := 0
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		calls++
		return []byte(claudeListModelsFixture), nil
	}
	must.NoErr(t, RefreshClaudeBinModelsIfStale(context.Background(), "", nil), "initial refresh")
	must.NoErr(t, RefreshClaudeBinModelsIfStale(context.Background(), "", nil), "fresh-cache refresh")
	if calls != 1 {
		t.Fatalf("model command calls = %d, want 1", calls)
	}
	if ids := modelIDs(GetCachedClaudeBinModelInfos()); !containsModelID(ids, "claude-mythos-5-1") {
		t.Fatalf("cached models = %v, want claude-mythos-5-1", ids)
	}
	for _, m := range GetCachedClaudeBinModelInfos() {
		if m.ID == "claude-sonnet-4-6" && !slices.Equal(m.ReasoningEfforts, []string{"low", "medium", "high", "max"}) {
			t.Fatalf("cached sonnet-4-6 efforts = %v", m.ReasoningEfforts)
		}
	}
}

func TestClaudeBinListModelsSupplementsProxiedPicker(t *testing.T) {
	binding := proxyclient.Binding{Root: "https://catalog-proxy.example.test/claude/", Kind: "claude-bin", Token: "scoped-test-token"}
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{binding}))
	original, originalProxy := claudeModelsCommandOutput, listClaudeProxyModels
	t.Cleanup(func() { claudeModelsCommandOutput, listClaudeProxyModels = original, originalProxy })
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		return []byte(`{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[{"value":"opus","displayName":"Picker Opus"}]}}}`), nil
	}
	for _, tc := range []struct {
		name, root string
		catalogErr error
		wantCalls  int
		wantIDs    []string
	}{
		{name: "shared catalog", root: binding.Root, wantCalls: 1, wantIDs: []string{"opus", "claude-mythos-5-2"}},
		{name: "catalog unavailable", root: binding.Root, catalogErr: context.DeadlineExceeded, wantCalls: 1, wantIDs: []string{"opus"}},
		{name: "local CLI only", wantIDs: []string{"opus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			calls := 0
			listClaudeProxyModels = func(_ context.Context, got proxyclient.Binding) ([]core.ModelInfo, error) {
				calls++
				if !proxyclient.SameRoot(got.Root, binding.Root) || !got.SamePrincipal(binding) {
					t.Fatal("catalog did not use the registered Claude binding")
				}
				return []core.ModelInfo{{ID: "opus", DisplayName: "API Opus"}, {ID: "claude-mythos-5-2", ReasoningEfforts: []string{"high"}}, {ID: "bad id"}}, tc.catalogErr
			}
			models, err := NewClaudeBinProvider("", map[string]string{claudeProxyRootEnv: tc.root}).ListModels(t.Context())
			if err != nil || !slices.Equal(modelIDs(models), tc.wantIDs) || calls != tc.wantCalls {
				t.Fatalf("models = %v, calls = %d, err = %v; want %v, %d calls", modelIDs(models), calls, err, tc.wantIDs, tc.wantCalls)
			}
			if models[0].DisplayName != "Picker Opus" {
				t.Fatal("picker metadata was not retained")
			}
			if tc.root == "" {
				if !slices.Equal(modelIDs(GetCachedClaudeBinModelInfos()), tc.wantIDs) {
					t.Fatal("local picker was not cached")
				}
				return
			}
			cached, fresh, err := CachedDelegatedClaudeBinModels(tc.root)
			if err != nil || len(modelIDs(GetCachedClaudeBinModelInfos())) != 0 {
				t.Fatalf("route cache error or leaked local entries: %v", err)
			}
			if tc.catalogErr != nil && (len(cached) != 0 || fresh) || tc.catalogErr == nil && (!slices.Equal(modelIDs(cached), tc.wantIDs) || !fresh) {
				t.Fatalf("cached = %v, fresh = %v", modelIDs(cached), fresh)
			}
		})
	}
}

func TestClaudeBinProxyCatalogFailurePreservesCacheAndScopesBackoff(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	a := proxyclient.Binding{Root: "https://catalog-proxy.example.test/route-a", Kind: "claude-bin", Token: "scoped-test-a"}
	b := proxyclient.Binding{Root: "https://catalog-proxy.example.test/route-b", Kind: "claude-bin", Token: a.Token}
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{a, b}))
	env := func(root string) map[string]string { return map[string]string{claudeProxyRootEnv: root} }
	original, originalProxy := claudeModelsCommandOutput, listClaudeProxyModels
	t.Cleanup(func() { claudeModelsCommandOutput, listClaudeProxyModels = original, originalProxy })
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		return []byte(`{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[{"value":"opus"}]}}}`), nil
	}
	calls := map[string]int{}
	listClaudeProxyModels = func(_ context.Context, binding proxyclient.Binding) ([]core.ModelInfo, error) {
		calls[binding.Root]++
		if binding.Root == a.Root && calls[a.Root] == 2 {
			return nil, context.DeadlineExceeded
		}
		return []core.ModelInfo{{ID: "claude-" + binding.Root[strings.LastIndex(binding.Root, "/")+1:]}}, nil
	}
	RefreshClaudeBinCacheSync([]core.ModelInfo{{ID: "claude-local"}})
	must.NoErr(t, RefreshClaudeBinModelsIfStale(t.Context(), "", env(a.Root)))
	aKey, _ := claudeModelCacheKeys(a)
	before, err := cache.ReadModelCache(aKey)
	if err != nil || !slices.Equal(before.Models, []string{"opus", "claude-route-a"}) {
		t.Fatalf("route A catalog = %v, err = %v", before, err)
	}
	models, err := NewClaudeBinProvider("", env(a.Root)).ListModels(t.Context())
	if err != nil || !slices.Equal(modelIDs(models), []string{"opus"}) {
		t.Fatalf("transient failure did not return picker results: %v, %v", modelIDs(models), err)
	}
	after, err := cache.ReadModelCache(aKey)
	if err != nil || !after.FetchedAt.Equal(before.FetchedAt) || !slices.Equal(after.Models, before.Models) {
		t.Fatalf("transient failure replaced or freshened route A: %v, %v", after, err)
	}
	must.NoErr(t, RefreshClaudeBinModelsIfStale(t.Context(), "", env(b.Root)))
	bModels, fresh, err := CachedDelegatedClaudeBinModels(b.Root)
	if err != nil || !fresh || !slices.Equal(modelIDs(bModels), []string{"opus", "claude-route-b"}) || calls[b.Root] != 1 {
		t.Fatalf("route B was blocked by another scope's cache or backoff: %v, fresh=%t, calls=%v, err=%v", modelIDs(bModels), fresh, calls, err)
	}
	if local := modelIDs(GetCachedClaudeBinModelInfos()); !slices.Equal(local, []string{"claude-local"}) {
		t.Fatalf("proxy models replaced local models: %v", local)
	}
	otherCaller := a
	otherCaller.Token = b.Token + "-different"
	if key, _ := claudeModelCacheKeys(otherCaller); key == aKey {
		t.Fatal("different callers at the same route share a catalog")
	}
}

func TestClaudeBinProxyCatalogFailsClosedForUnregisteredRoot(t *testing.T) {
	original, originalProxy := claudeModelsCommandOutput, listClaudeProxyModels
	t.Cleanup(func() { claudeModelsCommandOutput, listClaudeProxyModels = original, originalProxy })
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		t.Fatal("unbound proxy spawned Claude Code")
		return nil, nil
	}
	listClaudeProxyModels = func(context.Context, proxyclient.Binding) ([]core.ModelInfo, error) {
		t.Fatal("unbound proxy attempted API discovery")
		return nil, nil
	}
	p := NewClaudeBinProvider("", map[string]string{claudeProxyRootEnv: "https://unregistered-proxy.example.test/claude"})
	if _, err := p.ListModels(t.Context()); err == nil {
		t.Fatal("expected unbound proxy error")
	}
}

func TestClaudeBinListModelsCommandFailure(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := claudeModelsCommandOutput
	t.Cleanup(func() { claudeModelsCommandOutput = original })
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		return nil, errors.New("exec: \"claude\": executable file not found in $PATH")
	}
	_, err := NewClaudeBinProvider("", nil).ListModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("err = %v, want command error", err)
	}
	if ids := modelIDs(GetCachedClaudeBinModelInfos()); len(ids) != 0 {
		t.Fatalf("failed listing cached %v", ids)
	}
}

func TestClaudeBinModelListEnvKeepsFeatureFlags(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "high")
	p := NewClaudeBinProvider("opus", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token"})
	env := envSliceMap(p.buildModelListEnv())
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("ANTHROPIC_API_KEY should be dropped when OAuth is preferred")
	}
	if env["CLAUDE_CODE_OAUTH_TOKEN"] != "token" {
		t.Fatalf("provider env not applied: %v", env["CLAUDE_CODE_OAUTH_TOKEN"])
	}
	// Feature flags gate the account catalog, so listing must not disable
	// them; every other isolation default still applies.
	for key, want := range forcedClaudeCodeIsolationEnv {
		got, ok := env[key]
		if claudeCatalogGateEnv[key] {
			if ok {
				t.Fatalf("model listing env sets catalog gate %s", key)
			}
			continue
		}
		if got != want {
			t.Fatalf("model listing env %s = %q, want %q", key, got, want)
		}
	}
}

func TestClaudeBinModelListEnvOverridesInheritedIsolation(t *testing.T) {
	t.Setenv("CLAUDE_CODE_DISABLE_CLAUDE_MDS", "0")
	t.Setenv("DISABLE_GROWTHBOOK", "1") // the user's own choice is kept
	env := envSliceMap(NewClaudeBinProvider("", nil).buildModelListEnv())
	if env["CLAUDE_CODE_DISABLE_CLAUDE_MDS"] != "1" {
		t.Fatalf("CLAUDE_CODE_DISABLE_CLAUDE_MDS = %q, want forced 1", env["CLAUDE_CODE_DISABLE_CLAUDE_MDS"])
	}
	if env["DISABLE_GROWTHBOOK"] != "1" {
		t.Fatalf("inherited DISABLE_GROWTHBOOK dropped")
	}
}

func TestRefreshClaudeBinModelsBacksOffAfterFailure(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := claudeModelsCommandOutput
	t.Cleanup(func() { claudeModelsCommandOutput = original })
	calls := 0
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		calls++
		return nil, errors.New("signal: killed")
	}
	if err := RefreshClaudeBinModelsIfStale(context.Background(), "", nil); err == nil {
		t.Fatal("expected first refresh to fail")
	}
	must.NoErr(t, RefreshClaudeBinModelsIfStale(context.Background(), "", nil), "second refresh within retry interval")
	if calls != 1 {
		t.Fatalf("model command calls = %d, want 1", calls)
	}
}

func TestClaudeBinListModelsPrefersClaudeRejection(t *testing.T) {
	original := claudeModelsCommandOutput
	t.Cleanup(func() { claudeModelsCommandOutput = original })
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		return []byte(`{"type":"control_response","response":{"subtype":"error","request_id":"term-llm-list-models","error":"Unsupported control request subtype: list_models"}}`), errors.New("exit status 1")
	}
	_, err := NewClaudeBinProvider("", nil).ListModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Unsupported control request") {
		t.Fatalf("err = %v, want Claude's rejection message", err)
	}
}

func TestClaudeListedModelsRejectUnsafeIDs(t *testing.T) {
	models := claudeListedModelsToInfos([]claudeListedModel{
		{Value: "opus"},
		{Value: "bad\tid"},
		{Value: "bad\nid"},
		{Value: "bad id"},
		{Value: strings.Repeat("x", claudeModelIDMaxLen+1)},
	})
	if ids := modelIDs(models); !slices.Equal(ids, []string{"opus"}) {
		t.Fatalf("models = %q, want only opus", ids)
	}
}

func TestParseClaudeEffort(t *testing.T) {
	tests := []struct {
		input      string
		wantModel  string
		wantEffort string
	}{
		{"opus-max", "opus", "max"},
		{"opus-MAX", "opus", "max"},
		{"Claude-Opus-4-7-High", "Claude-Opus-4-7", "high"},
		{"opus-xhigh", "opus", "xhigh"},
		{"opus-low", "opus", "low"},
		{"opus-medium", "opus", "medium"},
		{"opus-high", "opus", "high"},
		{"opus", "opus", ""},
		{"sonnet-high", "sonnet", "high"},
		{"sonnet-xhigh", "sonnet", "xhigh"},
		{"sonnet", "sonnet", ""},
		{"fable-max", "fable", "max"},
		{"fable", "fable", ""},
		{"haiku", "haiku", ""},
		{"claude-mythos-5-1-max", "claude-mythos-5-1", "max"},
		{"claude-mythos-5-1-xhigh", "claude-mythos-5-1", "xhigh"},
		{"claude-mythos-5-1", "claude-mythos-5-1", ""},
		{"claude-haiku-4-5-20251001", "claude-haiku-4-5-20251001", ""},
		{"max", "max", ""},
		{"", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			model, effort := parseClaudeEffort(tt.input)
			if model != tt.wantModel || effort != tt.wantEffort {
				t.Errorf("parseClaudeEffort(%q) = (%q, %q), want (%q, %q)", tt.input, model, effort, tt.wantModel, tt.wantEffort)
			}
		})
	}
}

func TestMapModelToClaudeArg(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"opus", "opus"},
		{"sonnet", "sonnet"},
		{"haiku", "haiku"},
		{"fable", "fable"},
		{"claude-fable-5", "claude-fable-5"},
		{"claude-mythos-5-1", "claude-mythos-5-1"},
		{"Claude-Opus-4-7", "claude-opus-4-7"},
		{"sonnet[1m]", "sonnet[1m]"},
		{"claude-fable-5-1[1m]", "claude-fable-5-1[1m]"},
		// Legacy shorthand still maps to the alias it names.
		{"opus-4", "opus"},
		// Unknown names reach Claude Code instead of silently becoming sonnet.
		{"mythos", "mythos"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := mapModelToClaudeArg(tt.input); got != tt.want {
				t.Errorf("mapModelToClaudeArg(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestClaudeBinModelListEnvIgnoresSimpleMode(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SIMPLE", "1")
	env := envSliceMap(NewClaudeBinProvider("opus", nil).buildModelListEnv())
	if got, ok := env["CLAUDE_CODE_SIMPLE"]; ok {
		t.Fatalf("inherited CLAUDE_CODE_SIMPLE survived model listing as %q", got)
	}
}

func claudeListing(models string) []byte {
	return []byte(`{"type":"control_response","response":{"subtype":"success","request_id":"term-llm-list-models","response":{"models":[` + models + `]}}}`)
}

func TestClaudeListedModelNames(t *testing.T) {
	for _, tc := range []struct {
		name, listing string
		want          [][2]string
	}{
		{
			// Trimmed from Claude Code 2.1.345 without a login.
			"signed out",
			`{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)","description":"Use the default model (currently Opus 5.5) · $4/$20 per Mtok"},` +
				`{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus","description":"Opus 5.5 · Best for everyday, complex tasks · $4/$20 per Mtok"}`,
			[][2]string{{"opus", "Opus 5.5"}},
		},
		{
			"default not otherwise listed",
			`{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)","description":"Use the default model (currently Opus 5.5) · $4/$20 per Mtok"},` +
				`{"value":"opus","resolvedModel":"claude-opus-5-6","displayName":"Opus 5.6","description":"For complex work and everyday tasks"}`,
			[][2]string{{"opus", "Opus 5.6"}, {"claude-opus-5-5", "Opus 5.5"}},
		},
		{
			"description is never a name",
			`{"value":"opus","resolvedModel":"claude-opus-5-6","displayName":"Opus","description":"Opus is best for complex work"},` +
				`{"value":"haiku","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku"},` +
				`{"value":"next","resolvedModel":"unknown-shape","displayName":"Next","description":"Next is new"}`,
			[][2]string{{"opus", "Opus 5.6"}, {"haiku", "Haiku 4.5"}, {"next", "Next"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, err := parseClaudeListModelsOutput(claudeListing(tc.listing))
			must.NoErr(t, err, "parse")
			got := make([][2]string, 0, len(models))
			for _, m := range models {
				got = append(got, [2]string{m.ID, m.DisplayName})
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("models = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeBinUnavailableModelIsListedButNotCached(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := claudeModelsCommandOutput
	t.Cleanup(func() { claudeModelsCommandOutput = original })
	const reason = "Not supported in this version of Claude Code"
	claudeModelsCommandOutput = func(context.Context, *ClaudeBinProvider) ([]byte, error) {
		return claudeListing(`{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5"},` +
			`{"value":"claude-opus-5-6","resolvedModel":"claude-opus-5-6","displayName":"Opus 5.6","description":"` + reason + `","disabled":true}`), nil
	}
	models, err := NewClaudeBinProvider("", nil).ListModels(context.Background())
	must.NoErr(t, err, "list")
	i := slices.IndexFunc(models, func(m core.ModelInfo) bool { return m.ID == "claude-opus-5-6" })
	if i < 0 || models[i].UnavailableReason != reason {
		t.Fatalf("models = %+v, want claude-opus-5-6 unavailable: %s", models, reason)
	}
	if ids := modelIDs(GetCachedClaudeBinModelInfos()); !slices.Equal(ids, []string{"opus"}) {
		t.Fatalf("cached models = %v, want only opus", ids)
	}
}

func TestClaudeOverflowModelsAreOtherVersions(t *testing.T) {
	models, err := parseClaudeListModelsOutput(claudeListing(`{"value":"opus","displayName":"Opus 5.6"},{"value":"claude-opus-5","displayName":"Opus 5","overflow":true}`))
	must.NoErr(t, err, "parse")
	if len(models) != 2 || models[0].OtherVersion || !models[1].OtherVersion {
		t.Fatalf("models = %+v, want only claude-opus-5 marked as another version", models)
	}
}

func TestClaudeProxyCatalogModelsAreOtherVersions(t *testing.T) {
	models := mergeClaudeProxyModels(
		[]core.ModelInfo{{ID: "opus", DisplayName: "Opus 5.6"}},
		[]core.ModelInfo{{ID: "opus", DisplayName: "API Opus"}, {ID: "claude-opus-4-5-20251101", DisplayName: "Claude Opus 4.5"}},
	)
	if len(models) != 2 || models[0].DisplayName != "Opus 5.6" || models[0].OtherVersion {
		t.Fatalf("models = %+v, want the picker's opus in the main list", models)
	}
	if got := models[1]; got.DisplayName != "Opus 4.5" || !got.OtherVersion {
		t.Fatalf("catalog model = %q, other version = %t; want Opus 4.5 outside the main list", got.DisplayName, got.OtherVersion)
	}
}
