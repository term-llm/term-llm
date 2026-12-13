package wire

import (
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// PopulateResponsesToolResultNames fills names omitted by Responses clients.
// Consult warm history first, then scan the durable transcript in reverse.
func PopulateResponsesToolResultNames(ctx context.Context, store session.Store, sessionID string, snapshot func() []core.Message, messages []core.Message) {
	missing := missingResponsesToolResultNames(messages)
	if len(missing) == 0 {
		return
	}

	names := make(map[string]string, len(missing))
	collectParts := func(parts []core.Part) bool {
		for _, part := range parts {
			if part.Type != core.PartToolCall || part.ToolCall == nil {
				continue
			}
			id := strings.TrimSpace(part.ToolCall.ID)
			if id == "" || !missing[id] || names[id] != "" {
				continue
			}
			if name := strings.TrimSpace(part.ToolCall.Name); name != "" {
				names[id] = name
			}
		}
		return len(names) == len(missing)
	}
	collectHistory := func(history []core.Message) bool {
		for i := len(history) - 1; i >= 0; i-- {
			if collectParts(history[i].Parts) {
				return true
			}
		}
		return len(names) == len(missing)
	}

	if snapshot != nil && collectHistory(snapshot()) {
		applyResponsesToolResultNames(messages, names)
		return
	}
	if len(names) < len(missing) && store != nil && sessionID != "" {
		collectResponsesToolCallNamesFromStore(ctx, store, sessionID, collectParts)
	}
	applyResponsesToolResultNames(messages, names)
}

func missingResponsesToolResultNames(messages []core.Message) map[string]bool {
	missing := map[string]bool{}
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Type != core.PartToolResult || part.ToolResult == nil {
				continue
			}
			id := strings.TrimSpace(part.ToolResult.ID)
			if id == "" || strings.TrimSpace(part.ToolResult.Name) != "" {
				continue
			}
			missing[id] = true
		}
	}
	return missing
}

const responsesToolNameLookupPageSize = 128

func collectResponsesToolCallNamesFromStore(ctx context.Context, store session.Store, sessionID string, collectParts func([]core.Part) bool) {
	if pager, ok := store.(session.MessagesDescendingPager); ok {
		beforeSeq := 0
		for {
			page, err := pager.GetMessagesPageDescending(ctx, sessionID, beforeSeq, responsesToolNameLookupPageSize)
			if err != nil || len(page) == 0 {
				return
			}
			for i := range page {
				if collectParts(page[i].Parts) {
					return
				}
			}
			if len(page) < responsesToolNameLookupPageSize {
				return
			}
			nextBeforeSeq := page[len(page)-1].Sequence
			if nextBeforeSeq <= 0 || (beforeSeq > 0 && nextBeforeSeq >= beforeSeq) {
				return
			}
			beforeSeq = nextBeforeSeq
		}
	}

	stored, err := store.GetMessages(ctx, sessionID, 0, 0)
	if err != nil {
		return
	}
	for i := len(stored) - 1; i >= 0; i-- {
		if collectParts(stored[i].Parts) {
			return
		}
	}
}

func applyResponsesToolResultNames(messages []core.Message, names map[string]string) {
	if len(names) == 0 {
		return
	}
	for msgIndex := range messages {
		for partIndex := range messages[msgIndex].Parts {
			part := &messages[msgIndex].Parts[partIndex]
			if part.Type != core.PartToolResult || part.ToolResult == nil {
				continue
			}
			if strings.TrimSpace(part.ToolResult.Name) != "" {
				continue
			}
			if name := names[strings.TrimSpace(part.ToolResult.ID)]; name != "" {
				part.ToolResult.Name = name
			}
		}
	}
}
