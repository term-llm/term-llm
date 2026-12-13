package serve

import (
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// turnMessages assembles a run's provider history as a turn sends it: the
// runtime system prompt when neither history nor input has one, then history
// and input. Manual compaction uses the same assembly so its summary request
// matches the prefix the provider has cached. The bool indicates whether the
// injected prompt belongs in the durable transcript.
func (rt *serveRuntime) turnMessages(baseHistory, inputMessages []core.Message) ([]core.Message, bool) {
	messages := make([]core.Message, 0, len(baseHistory)+len(inputMessages)+1)
	systemPromptInjected := rt.systemPrompt != "" && !containsSystemMessage(baseHistory) && !containsSystemMessage(inputMessages)
	if systemPromptInjected {
		messages = append(messages, core.SystemText(rt.systemPrompt))
	}
	messages = append(messages, baseHistory...)
	// A selected prompt is request-only after existing history (e.g. a
	// compacted context, from which ApplyCompaction strips leading system rows).
	// Appending it after that history would turn it into a stale mid-context
	// system message on reload. Retain legacy behavior without selected inputs.
	persistPrompt := systemPromptInjected && (len(baseHistory) == 0 || rt.inputs.Load() == nil)
	return append(messages, inputMessages...), persistPrompt
}

// projectSessionPrompt applies the selected session prompt to provider-bound
// messages, as every turn does.
func (rt *serveRuntime) projectSessionPrompt(messages []core.Message) []core.Message {
	if selected := rt.inputs.Load(); selected != nil {
		return session.ProjectSelectedSessionPrompt(messages, selected.Prompt)
	}
	return messages
}
