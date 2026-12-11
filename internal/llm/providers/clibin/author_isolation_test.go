package clibin

import (
	"bytes"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestAuthorCLIRequestBuildersUnchanged(t *testing.T) {
	messages := []core.Message{core.SystemText("system"), core.UserText("question"), core.AssistantText("answer"), core.UserText("next")}
	cursor := buildCursorPrompt(messages)
	grok, err := buildGrokACPPrompt(messages)
	if err != nil {
		t.Fatal(err)
	}
	for i := range messages {
		messages[i].AuthorID = "AUTHOR_CANARY"
	}
	if buildCursorPrompt(messages) != cursor {
		t.Fatal("attribution changed CLI prompt")
	}
	attributedGrok, err := buildGrokACPPrompt(messages)
	if err != nil || !bytes.Equal(grok, attributedGrok) {
		t.Fatalf("attribution changed Grok request: %v", err)
	}
	if messages[0].AuthorID == "" {
		t.Fatal("prompt builder mutated original history")
	}
}
