package mentionsearch

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mentions"
)

// AugmentMessages attaches explicitly mentioned paths within an already trusted root.
func AugmentMessages(ctx context.Context, root string, messages []core.Message) {
	// A first-party @ mention is explicit authorization to attach that path.
	// LoadEagerAttachments still confines resolution to root, rejects symlink
	// escapes, and applies all file, token, binary, and directory limits.
	allowed := func(string) bool { return true }
	for i := range messages {
		if messages[i].Role != core.RoleUser || messages[i].DisplayText != "" {
			continue
		}
		text := core.MessageText(messages[i])
		visibleText := llm.StripEmbeddedFileText(text)
		if visibleText == "" {
			continue
		}
		attachments := mentions.LoadEagerAttachments(ctx, root, visibleText, allowed)
		if suffix := mentions.FormatEagerAttachments(attachments); suffix != "" {
			messages[i].DisplayText = visibleText
			messages[i].Parts = append(messages[i].Parts, core.UserPromptPart("", suffix))
		}
	}
}
