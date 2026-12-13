package config

import (
	"fmt"
	"strings"

	"github.com/go-viper/mapstructure/v2"
)

const (
	DefaultStallGuardTimeoutMS = 2000
	DefaultStallGuardThreshold = 0.2
	DefaultStallGuardMaxNudges = 1
	MaxStallGuardTimeoutMS     = 10000
	MaxStallGuardNudges        = 3
)

// StallGuardConfig holds shared classifier settings and defaults. It does not
// enable the guard on any provider or model.
type StallGuardConfig struct {
	Shadow    bool    `mapstructure:"shadow" yaml:"shadow"`
	Provider  string  `mapstructure:"provider" yaml:"provider,omitempty"`
	TimeoutMS int     `mapstructure:"timeout_ms" yaml:"timeout_ms"`
	Threshold float64 `mapstructure:"threshold" yaml:"threshold"`
	MaxNudges int     `mapstructure:"max_nudges" yaml:"max_nudges"`
}

// StallGuardOverride optionally overrides individual fields at provider or model scope.
type StallGuardOverride struct {
	Shadow    *bool    `mapstructure:"shadow" yaml:"shadow,omitempty"`
	Enabled   *bool    `mapstructure:"enabled" yaml:"enabled,omitempty"`
	Threshold *float64 `mapstructure:"threshold" yaml:"threshold,omitempty"`
	MaxNudges *int     `mapstructure:"max_nudges" yaml:"max_nudges,omitempty"`
	decodeErr error
}

// Validate rejects out-of-range settings. A missing classifier provider is not
// a config error: deterministic stop review can still run.
func (c StallGuardConfig) Validate() error {
	if c.TimeoutMS < 1 || c.TimeoutMS > MaxStallGuardTimeoutMS {
		return fmt.Errorf("stall_guard.timeout_ms must be between 1 and %d", MaxStallGuardTimeoutMS)
	}
	return (&StallGuardOverride{Threshold: &c.Threshold, MaxNudges: &c.MaxNudges}).validate("stall_guard")
}

func (o *StallGuardOverride) validate(path string) error {
	if o == nil {
		return nil
	}
	if o.decodeErr != nil {
		return fmt.Errorf("%s: %w", path, o.decodeErr)
	}
	if o.Threshold != nil && !(*o.Threshold >= 0 && *o.Threshold <= 1) {
		return fmt.Errorf("%s.threshold must be between 0 and 1", path)
	}
	if o.MaxNudges != nil && (*o.MaxNudges < 1 || *o.MaxNudges > MaxStallGuardNudges) {
		return fmt.Errorf("%s.max_nudges must be between 1 and %d", path, MaxStallGuardNudges)
	}
	return nil
}

func (c *Config) validateStallGuard() error {
	if err := c.StallGuard.Validate(); err != nil {
		return err
	}
	for name, provider := range c.Providers {
		path := "providers." + name
		if err := provider.StallGuard.validate(path + ".stall_guard"); err != nil {
			return err
		}
		for _, model := range provider.ModelConfigs {
			if err := model.StallGuard.validate(path + ".models." + model.DisplayName() + ".stall_guard"); err != nil {
				return err
			}
		}
	}
	return nil
}

// StallGuardPolicy is the resolved set of settings for one provider and model.
type StallGuardPolicy struct {
	Shadow    bool
	Enabled   bool
	Threshold float64
	MaxNudges int
}

// StallGuardForProviderModel resolves each field independently: model, provider,
// then the shared block (filled with defaults at load). Unlisted models inherit
// an explicit provider policy.
func StallGuardForProviderModel(cfg *Config, provider, model string) StallGuardPolicy {
	if cfg == nil {
		return StallGuardPolicy{}
	}
	policy := StallGuardPolicy{Shadow: cfg.StallGuard.Shadow, Threshold: cfg.StallGuard.Threshold, MaxNudges: cfg.StallGuard.MaxNudges}
	provider = strings.TrimSpace(provider)
	policy.apply(cfg.Providers[provider].StallGuard)
	if entry, ok := ModelConfigForProviderModel(cfg, provider, model); ok {
		policy.apply(entry.StallGuard)
	}
	return policy
}

func (p *StallGuardPolicy) apply(o *StallGuardOverride) {
	if o == nil {
		return
	}
	if o.Shadow != nil {
		p.Shadow = *o.Shadow
	}
	if o.Enabled != nil {
		p.Enabled = *o.Enabled
	}
	if o.Threshold != nil {
		p.Threshold = *o.Threshold
	}
	if o.MaxNudges != nil {
		p.MaxNudges = *o.MaxNudges
	}
}

// StallGuardEnabled reports whether any provider or model opts in.
func (c *Config) StallGuardEnabled() bool {
	if c == nil {
		return false
	}
	enabled := func(o *StallGuardOverride) bool { return o != nil && o.Enabled != nil && *o.Enabled }
	for _, p := range c.Providers {
		if enabled(p.StallGuard) {
			return true
		}
		for _, m := range p.ModelConfigs {
			if enabled(m.StallGuard) {
				return true
			}
		}
	}
	return false
}

func modelStallGuardFromMap(m map[string]any) *StallGuardOverride {
	raw, _ := lookupMapValue(m, "stall_guard")
	if raw == nil {
		return nil
	}
	var out StallGuardOverride
	out.decodeErr = mapstructure.WeakDecode(raw, &out)
	return &out
}

func providerModelConfigFromMap(m map[string]any) ProviderModelConfig {
	return ProviderModelConfig{
		ID:                     firstNonEmpty(stringFromMap(m, "id"), stringFromMap(m, "model")),
		Alias:                  stringFromMap(m, "alias"),
		ContextWindow:          intFromMap(m, "context_window"),
		MaxOutputTokens:        intFromMap(m, "max_output_tokens"),
		ParseReasoning:         boolPtrFromMap(m, "parse_reasoning"),
		IncludeReasoning:       boolPtrFromMap(m, "include_reasoning"),
		ThinkingParam:          stringFromMap(m, "thinking_param"),
		ReasoningEfforts:       stringSliceFromMap(m, "reasoning_efforts"),
		DefaultReasoningEffort: stringFromMap(m, "default_reasoning_effort"),
		VisionVia:              stringFromMap(m, "vision_via"),
		StallGuard:             modelStallGuardFromMap(m),
	}
}
