package engine

import (
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestCodeModeRecallOutputCompaction(t *testing.T) {
	messages := []core.Message{core.UserText("older request")}
	appendObservation := func(id, name string, recall bool) {
		messages = append(messages,
			core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: id, Name: name}}}},
			core.ToolResultMessageFromOutput(id, name, core.ToolOutput{
				Content:      "status " + id,
				ContentParts: []core.ToolContentPart{{Type: core.ToolContentPartText, Text: "emitted " + id}},
				RecallOutput: recall,
				IsError:      id == "wait",
				PreserveJSON: true,
			}, []byte(id)))
	}
	appendObservation("spawn", "spawn_script", true)
	messages = append(messages, core.UserText("latest request"))
	appendObservation("wait", "wait_script", true)
	appendObservation("ordinary", "wait_script", false)

	want := map[string]*core.ToolResult{
		"spawn":    {ID: "spawn", Name: "spawn_script", ThoughtSig: []byte("spawn"), Content: "Session recall output omitted during compaction."},
		"wait":     {ID: "wait", Name: "wait_script", ThoughtSig: []byte("wait"), IsError: true, Content: "Session recall output omitted during compaction."},
		"ordinary": messages[len(messages)-1].Parts[0].ToolResult,
	}
	assertResults := func(msgs []core.Message, ids ...string) {
		t.Helper()
		seen := make(map[string]*core.ToolResult)
		for _, msg := range msgs {
			for _, part := range msg.Parts {
				if tr := part.ToolResult; tr != nil {
					seen[tr.ID] = tr
				}
			}
		}
		if len(seen) != len(ids) {
			t.Errorf("projected %d tool results, want %v", len(seen), ids)
		}
		for _, id := range ids {
			if !reflect.DeepEqual(seen[id], want[id]) {
				t.Errorf("projected result %q = %+v, want %+v", id, seen[id], want[id])
			}
		}
	}

	prepared := (CompactionEnv{}).PrepareCompactionContext(messages, CompactionConfig{RecentRawTurns: 1, RecentRawTokenBudget: 512}, "")
	assertResults(prepared.SummaryMessages, "spawn")
	assertResults(prepared.RecentMessages, "wait", "ordinary")

	e := NewEngine(&fakeProvider{}, nil)
	t.Cleanup(e.CloseCodeMode)
	brief := e.prepareRecallBrief(core.Request{Messages: messages}, false)
	assertResults(brief.Messages, "spawn", "wait", "ordinary")
	assertResults(brief.ProviderConversation.Messages, "spawn", "wait", "ordinary")

	for _, i := range []int{2, 5} {
		result := messages[i].Parts[0].ToolResult
		if !result.RecallOutput || result.Content != "status "+result.ID || len(result.ContentParts) != 1 {
			t.Errorf("projection changed original result %+v", result)
		}
	}
}
