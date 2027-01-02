// Package modelpolicy enforces the ordered intersection of agent model rules.
package modelpolicy

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

type Rule struct {
	Agent   string   `json:"agent"`
	Allowed []string `json:"allowed"`
}

type Policy struct {
	Rules []Rule `json:"rules,omitempty"`
}

func (p Policy) With(agent string, allowed []string) Policy {
	if len(allowed) == 0 || p.hasRule(agent, allowed) {
		// Rules intersect, so repeating an identical rule (for example a live
		// parent snapshot over the same persisted ancestry) adds nothing.
		return p
	}
	next := Policy{Rules: append([]Rule(nil), p.Rules...)}
	next.Rules = append(next.Rules, Rule{Agent: agent, Allowed: append([]string(nil), allowed...)})
	return next
}

func (p Policy) Append(other Policy) Policy {
	out := Policy{Rules: append([]Rule(nil), p.Rules...)}
	for _, rule := range other.Rules {
		out = out.With(rule.Agent, rule.Allowed)
	}
	return out
}

func (p Policy) hasRule(agent string, allowed []string) bool {
	for _, rule := range p.Rules {
		if rule.Agent == agent && slices.Equal(rule.Allowed, allowed) {
			return true
		}
	}
	return false
}

func (p Policy) Restricted() bool { return len(p.Rules) > 0 }

// CheckPersistent checks the model the adapter actually sends. An effort-only
// rule cannot authorize a mode that discards that effort, even via inheritance.
func (p Policy) CheckPersistent(cfg *config.Config, agent, provider, model string) error {
	if !llm.SupportsPersistentReasoning(provider, model) {
		return fmt.Errorf("persistent requires %s on ChatGPT or OpenAI", llm.PersistentModel)
	}
	return p.CheckWithConfig(cfg, agent, provider, llm.PersistentModel)
}

func (p Policy) CheckWithConfig(cfg *config.Config, agent, provider, model string) error {
	if err := llm.CheckProviderModelAllowed(cfg, provider, model); err != nil {
		return err
	}
	for i, rule := range p.Rules {
		ok := false
		for _, entry := range rule.Allowed {
			key, allowed, found := strings.Cut(entry, ":")
			if found && provider == key && (allowed == "*" || llm.IsModelOrEffortVariantForConfig(cfg, provider, model, allowed)) {
				ok = true
				break
			}
		}
		if !ok {
			return &DeniedError{Agent: agent, Selected: provider + ":" + model, RuleAgent: rule.Agent, Allowed: deniedAllowedForConfig(cfg, rule.Allowed), Inherited: i < len(p.Rules)-1 || rule.Agent != agent}
		}
	}
	return nil
}

type DeniedError struct {
	Agent, Selected, RuleAgent string
	Allowed                    []string
	Inherited                  bool
}

func (e *DeniedError) Error() string {
	if e.Inherited {
		return fmt.Sprintf("model %q is not allowed for agent %q: parent agent %q allows only %s", e.Selected, e.Agent, e.RuleAgent, strings.Join(e.Allowed, ", "))
	}
	return fmt.Sprintf("model %q is not allowed for agent %q (allowed: %s)", e.Selected, e.Agent, strings.Join(e.Allowed, ", "))
}

// ParentModel captures the live model identity supplied at child admission.
// Model is empty when the provider manages its own default, as agy-bin does.
type ParentModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Or fills missing fields from fallback. It never pairs a provider with a model
// that belongs to a different provider.
func (p ParentModel) Or(fallback ParentModel) ParentModel {
	if p.Provider != "" && p.Provider != fallback.Provider {
		return p
	}
	return ParentModel{Provider: fallback.Provider, Model: cmp.Or(p.Model, fallback.Model)}
}
