package recall

import (
	"encoding/json"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"strings"
	"testing"
)

func TestProjectionIsAnAllowlist(t *testing.T) {
	text := func(s string) core.Part { return core.Part{Type: core.PartText, Text: s} }
	hidden := text("injected")
	hidden.ReasoningContent = "private"
	project := func(role string, parts ...core.Part) string {
		b, _ := json.Marshal(parts)
		s, _ := (row{Role: role, Parts: string(b)}).project()
		return s
	}
	for _, typ := range []core.PartType{core.PartGoalSteering, core.PartJobNotification, core.PartStallGuardNudge, core.PartPlatformContext, core.PartConversationStart, core.PartPathNote} {
		if got := project("user", core.Part{Type: typ}, hidden); got != "" {
			t.Errorf("%s leaked %q", typ, got)
		}
	}
	if project("system", hidden) != "" || project("assistant", text(engine.CompactionAckText)) != "" || project("tool", hidden) != "" {
		t.Fatal("synthetic or internal message included")
	}
	excerpt := core.Part{Type: core.PartText, Text: "expanded", PromptExcerpt: new("question")}
	if got := project("user", excerpt, core.Part{Type: core.PartFile, Text: "attachment"}); got != "question" {
		t.Fatal(got)
	}
	if got := project("user", hidden, core.Part{Type: core.PartDisplayText, Text: "original\n\n" + llm.EmbeddedFileIntro + "body"}); got != "original" {
		t.Fatal(got)
	}
	if got := project("assistant", text("api_key: sk-synthetic_credential_1234567890")); strings.Contains(got, "synthetic") || got == "" {
		t.Fatal(got)
	}
	if got := project("assistant", core.Part{Type: core.PartProviderReplay, Text: "private"}, core.Part{Type: core.PartText, Text: "visible", ReasoningContent: "private"}); got != "visible" {
		t.Fatal(got)
	}
}

func TestRecallLocators(t *testing.T) {
	r := row{ID: 11000000000000001}
	text := "שלום again"
	token := makeRef("chat", r, text, 2)
	ref, ok := parseRef(token)
	if !ok || !ref.matches(r, text) || ref.matches(r, text+"!") {
		t.Fatal("stale reference")
	}
	ref.Offset = 1
	if ref.matches(r, text) {
		t.Fatal("UTF-8 split")
	}
	a := Access{SessionID: "one"}
	pending := encodeCursor(a, Read, "offset")
	pending.publish()
	c := pending.token
	var out string
	if !decodeCursor(a, Read, c, &out) || out != "offset" || decodeCursor(a, Search, c, &out) || decodeCursor(Access{SessionID: "two"}, Read, c, &out) || decodeCursor(Access{SessionID: a.SessionID, StoreIdentity: "other"}, Read, c, &out) || decodeCursor(a, Read, c+"a", &out) {
		t.Fatal("cursor binding")
	}
}
