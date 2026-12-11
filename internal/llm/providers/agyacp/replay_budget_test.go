package agyacp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestReplayCompactsHistoricalToolsBeforeSpillingAndKeepsCurrentTurnVerbatim(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	req := core.Request{
		SessionID: "fork-child",
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system"}}},
			user("first user turn"),
			{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "t1", Name: "read_file"}}}},
			{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "t1", Name: "read_file", Content: "TOOL_HEAD_" + strings.Repeat("x", 200_000) + "_TOOL_TAIL"}}}},
			core.AssistantText("first assistant conclusion"),
			user("CURRENT_FORK_QUESTION_VERBATIM"),
		},
	}

	blocks, err := p.promptBlocks(req)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := splitTextAndImages(blocks)
	if len(text) > promptBudget {
		t.Fatalf("replay text length = %d, exceeds promptBudget %d", len(text), promptBudget)
	}
	if !strings.Contains(text, "CURRENT_FORK_QUESTION_VERBATIM") {
		t.Fatalf("current user turn lost in replay: %s", text)
	}
	if !strings.Contains(text, "TOOL_HEAD_") || !strings.Contains(text, "_TOOL_TAIL") || !strings.Contains(text, "earlier tool output omitted") {
		t.Fatalf("historical tool output was not compacted with head+tail")
	}
	if entries, err := os.ReadDir(filepath.Join(p.state.SessionDir, "spills")); err == nil && len(entries) != 0 {
		t.Fatalf("expected zero spills after tool compaction, found %d", len(entries))
	}
}

func TestReplaySpillsOlderProseWhilePreservingRecentTailAndCurrentTurn(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	msgs := []core.Message{
		{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system"}}},
		user("OLDEST_TURN_SPILLED " + strings.Repeat("a", 90_000)),
		core.AssistantText("OLDEST_ANSWER_SPILLED " + strings.Repeat("b", 90_000)),
		user("RECENT_KEPT_TURN " + strings.Repeat("c", 20_000)),
		core.AssistantText("RECENT_KEPT_ANSWER " + strings.Repeat("d", 20_000)),
		user("BRAND_NEW_FORK_PROMPT_AT_TAIL"),
	}
	blocks, err := p.promptBlocks(core.Request{SessionID: "fork-child", Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := splitTextAndImages(blocks)
	if len(text) > promptBudget {
		t.Fatalf("replay text length = %d, exceeds promptBudget %d", len(text), promptBudget)
	}
	if !strings.Contains(text, "read_spill(") {
		t.Fatal("expected spill marker for omitted older history")
	}
	if !strings.Contains(text, "RECENT_KEPT_TURN") || !strings.Contains(text, "RECENT_KEPT_ANSWER") {
		t.Fatal("recent historical turns were not retained inline")
	}
	if !strings.Contains(text, "BRAND_NEW_FORK_PROMPT_AT_TAIL") {
		t.Fatal("current user turn was not retained inline")
	}
	if strings.Contains(text, "OLDEST_TURN_SPILLED") {
		t.Fatal("expected oldest turn to be spilled, not kept inline")
	}
	entries, err := os.ReadDir(filepath.Join(p.state.SessionDir, "spills"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("spill count = %d (%v), want 1", len(entries), err)
	}
	spilled, err := os.ReadFile(filepath.Join(p.state.SessionDir, "spills", entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spilled), "OLDEST_TURN_SPILLED") {
		t.Fatal("spilled file missing omitted oldest turn")
	}
}

func TestSingleHugePromptPreservesHeadAndTailAndSpillsFullPrompt(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	huge := "PROMPT_START_MARKER\n" + strings.Repeat("m", 200_000) + "\nPROMPT_END_QUESTION_MARKER"
	bounded, err := p.budgetPrompt(huge)
	if err != nil {
		t.Fatal(err)
	}
	if len(bounded) > promptBudget {
		t.Fatalf("bounded length = %d > %d", len(bounded), promptBudget)
	}
	if !strings.Contains(bounded, "PROMPT_START_MARKER") || !strings.Contains(bounded, "PROMPT_END_QUESTION_MARKER") {
		t.Fatal("budgetPrompt lost head or tail of huge prompt")
	}
	if !strings.Contains(bounded, "read_spill(") {
		t.Fatal("budgetPrompt missing read_spill marker")
	}
}

func TestToolFreeForkAndEphemeralStillRefuseOversizedPrompts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Provider)
	}{
		{"ephemeral", func(p *Provider) { p.ephemeral = true }},
		{"noTools", func(p *Provider) { p.noTools = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureProvider(t)
			tc.setup(p)
			if _, err := p.budgetPrompt(strings.Repeat("z", promptBudget+1000)); err == nil {
				t.Fatalf("%s unexpectedly accepted oversized prompt", tc.name)
			}
		})
	}
}

func TestReplayStripsThoughtSigCompactsToolArgsPreservesContentPartsAndSpillMetadata(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	req := core.Request{
		SessionID: "fork-child",
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system"}}},
			user("first"),
			{Role: core.RoleAssistant, Parts: []core.Part{{
				Type: core.PartToolCall,
				ToolCall: &core.ToolCall{
					ID:         "c1",
					Name:       "write_file",
					Arguments:  []byte(`{"content":"` + strings.Repeat("w", 200_000) + `"}`),
					ThoughtSig: []byte("OPAQUE_THOUGHT_SIG_SECRET"),
				},
			}}},
			{Role: core.RoleTool, Parts: []core.Part{{
				Type: core.PartToolResult,
				ToolResult: &core.ToolResult{
					ID:   "c1",
					Name: "write_file",
					ContentParts: []core.ToolContentPart{
						{Type: core.ToolContentPartText, Text: "CONTENT_PART_ONLY_TEXT"},
					},
				},
			}}},
			user("CURRENT_TURN"),
		},
	}
	blocks, err := p.promptBlocks(req)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := splitTextAndImages(blocks)
	if len(text) > promptBudget {
		t.Fatalf("text length = %d > %d", len(text), promptBudget)
	}
	if strings.Contains(text, "OPAQUE_THOUGHT_SIG_SECRET") {
		t.Fatal("ThoughtSig leaked into replay prompt")
	}
	if !strings.Contains(text, "CONTENT_PART_ONLY_TEXT") {
		t.Fatal("ToolResult ContentParts text was dropped in replay")
	}
	if !strings.Contains(text, "CURRENT_TURN") {
		t.Fatal("current user turn lost")
	}

	// Verify >200 messages notice stays inline and omitted images are noted in Pass 2 spill marker.
	var many []core.Message
	many = append(many, core.Message{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system"}}})
	for i := range 205 {
		if i == 10 {
			many = append(many, core.Message{
				Role: core.RoleUser,
				Parts: []core.Part{
					{Type: core.PartText, Text: "old with image " + strings.Repeat("a", 80_000)},
					{Type: core.PartImage, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "AAAA"}},
				},
			})
		} else {
			many = append(many, user(strings.Repeat("b", 1200)))
		}
	}
	many = append(many, user("FINAL_QUESTION"))
	blocks2, err := p.promptBlocks(core.Request{SessionID: "fork-child", Messages: many})
	if err != nil {
		t.Fatal(err)
	}
	text2, _ := splitTextAndImages(blocks2)
	if len(text2) > promptBudget {
		t.Fatalf("text2 length = %d > %d", len(text2), promptBudget)
	}
	if !strings.Contains(text2, "retains the latest 200 messages") {
		t.Fatal(">200 messages notice was buried inside spill instead of kept inline")
	}
	if !strings.Contains(text2, "1 images omitted") {
		t.Fatalf("omitted image count missing from spill marker: %.400s", text2)
	}
	if !strings.Contains(text2, "FINAL_QUESTION") {
		t.Fatal("final user question missing")
	}
}
