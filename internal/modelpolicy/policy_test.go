package modelpolicy

import (
	"errors"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPolicyIntersection(t *testing.T) {
	p := Policy{}.With("boss", []string{"debug:*"}).With("child", []string{"debug:allowed"})
	must.NoErr(t, p.CheckWithConfig(nil, "child", "debug", "allowed"))
	if p.CheckWithConfig(nil, "child", "debug", "denied") == nil {
		t.Fatal("own restriction ignored")
	}
	var denied *DeniedError
	if err := p.CheckWithConfig(nil, "child", "other", "allowed"); !errors.As(err, &denied) || denied.RuleAgent != "boss" || !denied.Inherited || !strings.Contains(err.Error(), "parent agent \"boss\"") {
		t.Fatalf("inherited denial: %v", err)
	}
	must.NoErr(t, (Policy{}).CheckWithConfig(nil, "any", "other", "anything"), "empty policy restricted")
	if !p.Append(Policy{}.With("grandchild", []string{"debug:allowed"})).Restricted() {
		t.Fatal("append lost rules")
	}
}

func TestPolicyWithSkipsIdenticalRule(t *testing.T) {
	p := Policy{}.With("boss", []string{"debug:*"})
	if got := p.With("boss", []string{"debug:*"}).Append(p); len(got.Rules) != 1 {
		t.Fatalf("rules = %+v, want one deduplicated rule", got.Rules)
	}
	if got := p.With("boss", []string{"debug:allowed"}); len(got.Rules) != 2 {
		t.Fatalf("rules = %+v, want distinct rules kept", got.Rules)
	}
}

func TestPersistentRequiresBareModelAcrossAgentRules(t *testing.T) {
	for _, provider := range []string{"chatgpt", "openai"} {
		const base = "gpt-6.3-astra"
		pinned := Policy{}.With("parent", []string{provider + ":" + base + "-low"})
		child := Policy{}.With("child", []string{provider + ":*"})
		allow := Policy{}.With("parent", []string{provider + ":" + base}).Append(child)
		if pinned.CheckWithConfig(nil, "", provider, base+"-low") != nil {
			t.Fatal("ordinary effort denied")
		}
		for _, p := range []Policy{pinned, pinned.Append(child)} {
			if err := p.CheckPersistent(nil, "child", provider, base+"-low"); err == nil {
				t.Fatal("effort-only rule granted Persistent")
			}
		}
		must.NoErr(t, allow.CheckPersistent(nil, "child", provider, base+"-low"))
	}
}

func TestParentModelOrKeepsProviderAndModelTogether(t *testing.T) {
	stored := ParentModel{Provider: "chatgpt", Model: "gpt-main"}
	for _, tc := range []struct{ live, want ParentModel }{
		{ParentModel{}, stored},
		{ParentModel{Provider: "chatgpt"}, stored},
		{ParentModel{Provider: "chatgpt", Model: "gpt-small"}, ParentModel{Provider: "chatgpt", Model: "gpt-small"}},
		{ParentModel{Provider: "agy-bin"}, ParentModel{Provider: "agy-bin"}},
	} {
		if got := tc.live.Or(stored); got != tc.want {
			t.Errorf("%+v.Or(stored) = %+v, want %+v", tc.live, got, tc.want)
		}
	}
}
