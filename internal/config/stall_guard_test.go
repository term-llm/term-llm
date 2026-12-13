package config

import (
	"strings"
	"testing"
)

func TestStallGuardConfigDefaultsAndResolution(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	defaults, err := loadUnresolved()
	if err != nil {
		t.Fatal(err)
	}
	if defaults.StallGuard != (StallGuardConfig{TimeoutMS: 2000, Threshold: 0.2, MaxNudges: 1}) || defaults.StallGuardEnabled() {
		t.Fatalf("defaults = %+v, enabled = %v", defaults.StallGuard, defaults.StallGuardEnabled())
	}
	writeTestConfig(t, configHome, `
stall_guard:
  provider: unconfigured-classifier
  threshold: 0.1
  max_nudges: 3
providers:
  openai:
    stall_guard:
      enabled: true
      max_nudges: 2
    models:
      - id: tuned
        alias: alias
        reasoning_efforts: [high]
        stall_guard:
          threshold: 0
      - id: off
        stall_guard:
          enabled: false
          max_nudges: 1
      - plain
  gemini:
    stall_guard:
      threshold: 0.9
      enabled: false
    models:
      - id: opt-in
        stall_guard:
          enabled: true
          threshold: 1
  claude-bin:
    stall_guard:
      enabled: true
`)
	cfg, err := loadUnresolved()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.StallGuardEnabled() || cfg.StallGuard.Provider != "unconfigured-classifier" || cfg.StallGuard.TimeoutMS != 2000 {
		t.Fatalf("shared config = %+v, enabled=%v", cfg.StallGuard, cfg.StallGuardEnabled())
	}
	for _, tc := range []struct {
		provider, model string
		want            StallGuardPolicy
	}{
		{"openai", "tuned", StallGuardPolicy{Enabled: true, Threshold: 0, MaxNudges: 2}},
		{"openai", "tuned-high", StallGuardPolicy{Enabled: true, Threshold: 0, MaxNudges: 2}},
		{"openai", "alias-high", StallGuardPolicy{Enabled: true, Threshold: 0, MaxNudges: 2}},
		{"openai", "off", StallGuardPolicy{Threshold: 0.1, MaxNudges: 1}},
		{"openai", "plain", StallGuardPolicy{Enabled: true, Threshold: 0.1, MaxNudges: 2}},
		{"openai", "unlisted", StallGuardPolicy{Enabled: true, Threshold: 0.1, MaxNudges: 2}},
		{"gemini", "opt-in", StallGuardPolicy{Enabled: true, Threshold: 1, MaxNudges: 3}},
		{"gemini", "unknown", StallGuardPolicy{Threshold: 0.9, MaxNudges: 3}},
		{"unknown", "opt-in", StallGuardPolicy{Threshold: 0.1, MaxNudges: 3}},
	} {
		if got := StallGuardForProviderModel(cfg, tc.provider, tc.model); got != tc.want {
			t.Errorf("%s:%s = %+v, want %+v", tc.provider, tc.model, got, tc.want)
		}
	}
}

func TestStallGuardConfigBounds(t *testing.T) {
	for _, tc := range []struct{ yaml, key string }{
		{"stall_guard: {timeout_ms: 0}", "stall_guard.timeout_ms"},
		{"stall_guard: {timeout_ms: 10001}", "stall_guard.timeout_ms"},
		{"stall_guard: {threshold: -0.1}", "stall_guard.threshold"},
		{"stall_guard: {threshold: .nan}", "stall_guard.threshold"},
		{"stall_guard: {max_nudges: 0}", "stall_guard.max_nudges"},
		{"providers: {openai: {stall_guard: {threshold: 1.1}}}", "providers.openai.stall_guard.threshold"},
		{"providers: {openai: {models: [{id: model, stall_guard: {max_nudges: 4}}]}}", "providers.openai.models.model.stall_guard.max_nudges"},
		{"providers: {openai: {models: [{id: model, stall_guard: invalid}]}}", "providers.openai.models.model.stall_guard"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			writeTestConfig(t, home, tc.yaml)
			if _, err := loadUnresolved(); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("got %v; expected validation error for %s", err, tc.key)
			}
		})
	}
}

func TestStallGuardShadowResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeTestConfig(t, home, `
stall_guard: {shadow: true}
providers:
  openai:
    stall_guard: {enabled: true, shadow: false}
    models:
      - id: observe
        stall_guard: {shadow: true}
  gemini:
    stall_guard: {enabled: true}
`)
	cfg, err := loadUnresolved()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, model string
		enabled, shadow bool
	}{
		{"openai", "observe", true, true},
		{"openai", "other", true, false},
		{"gemini", "other", true, true},
		{"missing", "other", false, true},
	} {
		got := StallGuardForProviderModel(cfg, tc.provider, tc.model)
		if got.Enabled != tc.enabled || got.Shadow != tc.shadow {
			t.Errorf("%s:%s = %+v, want enabled=%v shadow=%v", tc.provider, tc.model, got, tc.enabled, tc.shadow)
		}
	}
}
