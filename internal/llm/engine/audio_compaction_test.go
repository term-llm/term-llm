package engine

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestAudioCompactionUsesDurationAndPreservesRawRecentReferences(t *testing.T) {
	file := &core.ToolFileData{MediaType: core.WAVMediaType, UploadID: "test-original", DurationMS: 2400, Base64: strings.Repeat("a", 1024*1024)}
	audio := &core.ToolAudioData{MediaType: core.WAVMediaType, DurationMS: 2301, BlobID: "test-tool-recording", Base64: file.Base64}
	prompt := core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartFile, FileData: file}}}
	tool := core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "sample", ContentParts: []core.ToolContentPart{{Type: core.ToolContentPartAudioData, AudioData: audio}}}}}}
	if got := EstimateMessageTokens([]core.Message{prompt, tool}); got != 48 {
		t.Fatalf("duration-based context estimate = %d, want 48 irrespective of binary length", got)
	}
	messages := []core.Message{
		core.UserText("Earlier task"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "Earlier reply"}}},
		prompt,
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "sample", Name: "inspect_media"}}}},
		tool,
	}
	cfg := CompactionConfig{RecentRawTurns: 1, RecentRawTokenBudget: 2000}
	prepared := (CompactionEnv{}).PrepareCompactionContext(messages, cfg, "")
	if len(prepared.RecentMessages) < 3 || len(prepared.SummaryMessages) < 1 {
		t.Fatalf("compaction split: raw %d, summarized %d", len(prepared.RecentMessages), len(prepared.SummaryMessages))
	}
	recent := prepared.RecentMessages[len(prepared.RecentMessages)-3:]
	if recent[0].Role != core.RoleUser || recent[0].Parts[0].FileData.UploadID != file.UploadID || recent[2].Parts[0].ToolResult.ContentParts[0].AudioData.BlobID != audio.BlobID {
		t.Fatal("compaction lost references or result ordering in recent raw turns")
	}
}
