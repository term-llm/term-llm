package sidequestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

const (
	HistoryLimit = 20

	// sideInputBudgetRatio leaves room for provider serialization overhead and
	// estimation error. InputLimitForProviderModel is already the input-only
	// limit, so this is safety headroom rather than an output-token reservation.
	sideInputBudgetRatio = 0.80
	// Unknown/custom models still need a bounded request. This conservative
	// fallback avoids reverting to the previous unbounded behavior when model
	// metadata is unavailable.
	fallbackSideInputLimit = 8_000

	SystemPolicy = `This is a private side question about the current conversation.
Answer directly in one response, with enough detail to answer the question well.
Use clear Markdown structure when it improves readability, including short headings, bullets, tables, or code blocks where appropriate.
For a simple question, give a simple answer; do not add ornament, sections, or verbosity that do not help.
The main conversation continues independently.
Use only the supplied conversation and side-question history.
You have no tools and cannot inspect files, run commands, search, delegate, or take actions.
If the answer is not available in the provided context, say so.
Do not promise future action.`
	ToolAttemptResponse = "Side questions cannot use tools. Ask using only the supplied conversation context."
)

type Entry struct {
	Receipt   *Receipt   `json:"receipt,omitempty"`
	Question  string     `json:"question"`
	Response  string     `json:"response"`
	CreatedAt time.Time  `json:"created_at"`
	Usage     core.Usage `json:"usage"`
}

type Result struct {
	Receipt   *Receipt   `json:"receipt,omitempty"`
	Proposal  *Proposal  `json:"-"`
	Response  string     `json:"response"`
	Usage     core.Usage `json:"usage"`
	Synthetic bool       `json:"synthetic"`
}

// PrepareContextSnapshot returns a provider-safe point-in-time deep copy. It
// preserves cache anchors while removing incomplete tool protocol fragments.
func PrepareContextSnapshot(messages []core.Message) []core.Message {
	copied := deepCopyMessages(messages)
	type position struct{ message, part int }
	pending := make(map[string]position)
	seen := make(map[string]struct{})
	complete := make(map[position]struct{})
	for messageIndex, msg := range copied {
		for partIndex, part := range msg.Parts {
			pos := position{messageIndex, partIndex}
			switch {
			case part.ToolCall != nil:
				id := strings.TrimSpace(part.ToolCall.ID)
				if id == "" {
					continue
				}
				if _, duplicate := seen[id]; duplicate {
					continue
				}
				seen[id] = struct{}{}
				pending[id] = pos
			case part.ToolResult != nil:
				id := strings.TrimSpace(part.ToolResult.ID)
				callPos, ok := pending[id]
				if !ok {
					continue
				}
				complete[callPos] = struct{}{}
				complete[pos] = struct{}{}
				delete(pending, id)
			}
		}
	}
	out := make([]core.Message, 0, len(copied))
	for messageIndex, msg := range copied {
		if msg.Role == core.RoleEvent {
			continue
		}
		partial := false
		parts := make([]core.Part, 0, len(msg.Parts))
		for partIndex, part := range msg.Parts {
			if part.ToolCall != nil || part.ToolResult != nil {
				if _, ok := complete[position{messageIndex, partIndex}]; !ok {
					partial = true
					continue
				}
			}
			parts = append(parts, part)
		}
		if partial {
			filtered := parts[:0]
			for _, part := range parts {
				if part.Type != core.PartProviderReplay {
					filtered = append(filtered, part)
				}
			}
			parts = filtered
		}
		msg.Parts = parts
		if len(parts) > 0 {
			out = append(out, msg)
		}
	}
	return out
}

// CloneMessages returns a point-in-time deep copy without changing provider
// protocol metadata. Request construction performs sanitization once after all
// context fragments have been assembled.
func CloneMessages(messages []core.Message) []core.Message {
	return deepCopyMessages(messages)
}

func deepCopyMessages(messages []core.Message) []core.Message {
	out := make([]core.Message, len(messages))
	for i, msg := range messages {
		out[i] = msg
		out[i].Parts = append([]core.Part(nil), msg.Parts...)
		for j := range out[i].Parts {
			part := &out[i].Parts[j]
			part.ReasoningSummaryParts = append([]string(nil), part.ReasoningSummaryParts...)
			if part.ImageData != nil {
				image := *part.ImageData
				part.ImageData = &image
			}
			if part.FileData != nil {
				file := *part.FileData
				part.FileData = &file
			}
			if part.ProviderReplay != nil {
				replay := *part.ProviderReplay
				replay.Raw = append([]byte(nil), replay.Raw...)
				part.ProviderReplay = &replay
			}
			if part.ToolCall != nil {
				call := *part.ToolCall
				call.Arguments = append([]byte(nil), call.Arguments...)
				call.ThoughtSig = append([]byte(nil), call.ThoughtSig...)
				part.ToolCall = &call
			}
			if part.ToolResult != nil {
				result := *part.ToolResult
				result.ContentParts = append([]core.ToolContentPart(nil), result.ContentParts...)
				for k := range result.ContentParts {
					if result.ContentParts[k].ImageData != nil {
						image := *result.ContentParts[k].ImageData
						result.ContentParts[k].ImageData = &image
					}
				}
				result.Diffs = append([]core.DiffData(nil), result.Diffs...)
				result.Images = append([]string(nil), result.Images...)
				result.Media = append([]core.MediaArtifact(nil), result.Media...)
				result.ThoughtSig = append([]byte(nil), result.ThoughtSig...)
				part.ToolResult = &result
			}
		}
	}
	return out
}

const sidePromptByteHeadroom = 1024

type sideBudget struct {
	tokens int
	bytes  int // 0 means no extra serialized prompt byte cap
}

func (b sideBudget) fits(messages []core.Message) bool {
	if estimateSideMessageTokens(messages) > b.tokens {
		return false
	}
	return b.bytes <= 0 || estimateFlattenedPromptBytes(messages) <= b.bytes
}

// BuildMessages constructs a bounded provider request. It preserves the exact
// main-session prefix whenever possible for prompt-cache reuse, then drops old
// side history before trimming main history at complete user-turn boundaries.
func BuildMessages(snapshot []core.Message, history []Entry, question, providerName, model string, runtimeInputLimit int) ([]core.Message, error) {
	return BuildMessagesWithByteBudget(snapshot, history, question, providerName, model, runtimeInputLimit, 0)
}

// BuildMessagesWithByteBudget is like BuildMessages and additionally enforces a
// serialized prompt byte cap (when maxPromptBytes > 0) for tool-free providers
// that reject oversized flattened prompts instead of spilling them.
func BuildMessagesWithByteBudget(snapshot []core.Message, history []Entry, question, providerName, model string, runtimeInputLimit, maxPromptBytes int) ([]core.Message, error) {
	budget := replayBudget(providerName, model, runtimeInputLimit, maxPromptBytes)
	return buildMessagesWithinSideBudget(snapshot, history, question, budget)
}

func replayBudget(providerName, model string, runtimeInputLimit, maxPromptBytes int) sideBudget {
	inputLimit := runtimeInputLimit
	if inputLimit <= 0 {
		// Providers that manage their own context report no runtime input limit
		// and no model table limit. Use the helper budget so a large CLI
		// transcript is trimmed against a realistic number instead of collapsing
		// into the unknown-model fallback.
		inputLimit = llm.HelperInputLimitForProviderModel(providerName, model)
	}
	if inputLimit <= 0 {
		inputLimit = fallbackSideInputLimit
	}
	budget := int(float64(inputLimit) * sideInputBudgetRatio)
	effectiveBytes := 0
	if maxPromptBytes > 0 {
		effectiveBytes = maxPromptBytes - sidePromptByteHeadroom
		if effectiveBytes < 1024 {
			effectiveBytes = maxPromptBytes
		}
	}
	return sideBudget{tokens: budget, bytes: effectiveBytes}
}

func buildMessagesWithinBudget(snapshot []core.Message, history []Entry, question string, budget int) ([]core.Message, error) {
	return buildMessagesWithinSideBudget(snapshot, history, question, sideBudget{tokens: budget})
}

func buildMessagesWithinSideBudget(snapshot []core.Message, history []Entry, question string, budget sideBudget) ([]core.Message, error) {
	if budget.tokens <= 0 {
		return nil, errors.New("cannot safely build side question: input token budget is unavailable")
	}

	required, err := fitRequiredSideMessages(question, budget)
	if err != nil {
		return nil, err
	}

	return fitReplay(snapshot, history, required, budget)
}

func fitReplay(snapshot []core.Message, history []Entry, required []core.Message, budget sideBudget) ([]core.Message, error) {
	snapshot = PrepareContextSnapshot(snapshot)
	if len(history) > HistoryLimit {
		history = history[len(history)-HistoryLimit:]
	}
	sideMessages := make([]core.Message, 0, len(history)*2)
	for _, entry := range history {
		sideMessages = append(sideMessages, core.UserText(entry.Question), core.AssistantText(entry.Response))
	}

	if candidate := joinMessages(snapshot, sideMessages, required); budget.fits(candidate) {
		return candidate, nil
	}

	// Side history is optional. Remove its oldest exchanges first so the exact
	// main snapshot remains the request prefix (and remains cache-reusable).
	for len(sideMessages) > 0 {
		sideMessages = sideMessages[2:]
		if candidate := joinMessages(snapshot, sideMessages, required); budget.fits(candidate) {
			return candidate, nil
		}
	}

	// Preserve stable instructions and a compaction anchor/ack when one begins
	// the conversation, then retain the largest recent suffix beginning at a
	// user turn. Re-sanitize each selected main-context candidate so unusual
	// user steering cannot leave an orphaned tool result after the cut.
	prefixEnd := stableMainPrefixEnd(snapshot)
	prefix := snapshot[:prefixEnd]
	suffixTokens, suffixBytes := messageSuffixCosts(snapshot)
	prefixTokens := suffixTokens[0] - suffixTokens[prefixEnd]
	prefixBytes := suffixBytes[0] - suffixBytes[prefixEnd]
	requiredTokens := estimateSideMessageTokens(required)
	requiredBytes := estimateFlattenedPromptBytes(required)

	for start := prefixEnd; start < len(snapshot); start++ {
		if snapshot[start].Role != core.RoleUser ||
			prefixTokens+suffixTokens[start]+requiredTokens > budget.tokens ||
			(budget.bytes > 0 && prefixBytes+suffixBytes[start]+requiredBytes > budget.bytes) {
			continue
		}
		if candidate, ok := fitTrimCandidate(joinMessages(prefix, snapshot[start:]), required, budget); ok {
			return candidate, nil
		}
	}

	lastUser := lastUserMessageIndex(snapshot, prefixEnd)
	if lastUser >= 0 {
		if candidate, ok := truncateMainCandidate(joinMessages(prefix, snapshot[lastUser:]), required, budget); ok {
			return candidate, nil
		}
	}
	if candidate, ok := fitTrimCandidate(prefix, required, budget); ok {
		return candidate, nil
	}

	// If even the stable prefix is oversized, favor recent coherent context over
	// failing the provider request. This is the only path that sacrifices all
	// parent-prefix cache reuse.
	for start := 0; start < len(snapshot); start++ {
		if snapshot[start].Role != core.RoleUser ||
			suffixTokens[start]+requiredTokens > budget.tokens ||
			(budget.bytes > 0 && suffixBytes[start]+requiredBytes > budget.bytes) {
			continue
		}
		if candidate, ok := fitTrimCandidate(snapshot[start:], required, budget); ok {
			return candidate, nil
		}
	}
	if lastUser = lastUserMessageIndex(snapshot, 0); lastUser >= 0 {
		if candidate, ok := truncateMainCandidate(snapshot[lastUser:], required, budget); ok {
			return candidate, nil
		}
	}
	if !budget.fits(required) {
		return nil, fmt.Errorf("cannot safely build side question within %d-token budget", budget.tokens)
	}
	return required, nil
}

func fitRequiredSideMessages(question string, budget sideBudget) ([]core.Message, error) {
	policy := core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}}
	trimmed := strings.TrimSpace(question)
	required := []core.Message{policy, core.UserText(trimmed)}
	if budget.fits(required) {
		return required, nil
	}
	emptyRequired := []core.Message{policy, core.UserText("")}
	availableTokens := budget.tokens - estimateSideMessageTokens(emptyRequired)
	if availableTokens <= 0 {
		return nil, fmt.Errorf("cannot safely build side question: policy and request framing exceed the %d-token budget", budget.tokens)
	}
	text := truncateTextToTokens(trimmed, availableTokens)
	if budget.bytes > 0 {
		availableBytes := budget.bytes - estimateFlattenedPromptBytes(emptyRequired)
		if availableBytes <= 0 {
			return nil, fmt.Errorf("cannot safely build side question: policy and request framing exceed the %d-byte budget", budget.bytes)
		}
		text = truncateTextToChars(text, availableBytes)
	}
	return []core.Message{policy, core.UserText(text)}, nil
}

func messageSuffixCosts(snapshot []core.Message) ([]int, []int) {
	suffixTokens := make([]int, len(snapshot)+1)
	suffixBytes := make([]int, len(snapshot)+1)
	for i := len(snapshot) - 1; i >= 0; i-- {
		suffixTokens[i] = suffixTokens[i+1] + estimateSideMessageTokens(snapshot[i:i+1])
		suffixBytes[i] = suffixBytes[i+1] + estimateFlattenedPromptBytes(snapshot[i:i+1])
	}
	return suffixTokens, suffixBytes
}

func fitTrimCandidate(main, required []core.Message, budget sideBudget) ([]core.Message, bool) {
	main = PrepareContextSnapshot(main)
	candidate := joinMessages(main, required)
	return candidate, budget.fits(candidate)
}

func lastUserMessageIndex(messages []core.Message, start int) int {
	for i := len(messages) - 1; i >= start; i-- {
		if messages[i].Role == core.RoleUser {
			return i
		}
	}
	return -1
}

func truncateMainCandidate(main, required []core.Message, budget sideBudget) ([]core.Message, bool) {
	main = PrepareContextSnapshot(main)
	if len(main) == 0 || !budget.fits(required) {
		return nil, false
	}
	maxChars := budget.tokens * 4
	if budget.bytes > 0 && budget.bytes < maxChars {
		maxChars = budget.bytes
	}
	for ; maxChars >= 64; maxChars /= 2 {
		trimmed := truncateConversationPayloads(main, maxChars)
		candidate := joinMessages(trimmed, required)
		if budget.fits(candidate) {
			return candidate, true
		}
	}
	return nil, false
}

func estimateFlattenedPromptBytes(messages []core.Message) int {
	total := 0
	for _, msg := range messages {
		if msg.Role == core.RoleSystem || msg.Role == core.RoleEvent {
			continue
		}
		if msg.Role != core.RoleUser {
			total += len("\n[replayed ]\n") + len(msg.Role)
		}
		for _, part := range msg.Parts {
			total += estimatePartPromptBytes(part)
		}
	}
	return total
}

func estimatePartPromptBytes(part core.Part) int {
	switch part.Type {
	case core.PartText, core.PartAgentMention:
		return len(part.Text) + 1
	case core.PartFile:
		if part.FileData == nil {
			return 0
		}
		n := len(part.FileData.Base64)
		if n == 0 && part.FileData.SizeBytes > 0 {
			n = int((part.FileData.SizeBytes + 2) / 3 * 4)
		}
		return len("\n[attachment , MIME , base64]\n\n") + len(part.FileData.Filename) + len(part.FileData.MediaType) + n
	case core.PartToolCall:
		if part.ToolCall == nil {
			return 0
		}
		data, _ := json.Marshal(struct {
			ID        string          `json:"id,omitempty"`
			Name      string          `json:"name,omitempty"`
			Arguments json.RawMessage `json:"arguments,omitempty"`
		}{
			ID:        part.ToolCall.ID,
			Name:      part.ToolCall.Name,
			Arguments: part.ToolCall.Arguments,
		})
		return len(data)
	case core.PartToolResult:
		if part.ToolResult == nil {
			return 0
		}
		n := len(part.ToolResult.Content)
		for _, cp := range part.ToolResult.ContentParts {
			n += len(cp.Text) + 1
		}
		return n
	default:
		return len(part.Text)
	}
}

func truncateConversationPayloads(messages []core.Message, maxChars int) []core.Message {
	messages = CloneMessages(messages)
	out := make([]core.Message, 0, len(messages))
	for _, message := range messages {
		parts := make([]core.Part, 0, len(message.Parts))
		for _, part := range message.Parts {
			if part.ProviderReplay != nil || part.Type == core.PartProviderReplay {
				continue
			}
			part.Text = truncateTextToChars(part.Text, maxChars)
			part.ReasoningContent = truncateTextToChars(part.ReasoningContent, maxChars)
			part.ReasoningSummaryParts = nil
			part.ReasoningEncryptedContent = ""
			part.ImageData = nil
			part.ImagePath = ""
			part.FileData = nil
			part.FilePath = ""
			if part.ToolCall != nil {
				call := *part.ToolCall
				call.ThoughtSig = nil
				if len(call.Arguments) > maxChars {
					if maxChars < 64 {
						call.Arguments = json.RawMessage(`{}`)
					} else if encoded, err := json.Marshal(map[string]any{
						"_truncated": true,
						"preview":    truncateTextToChars(string(call.Arguments), maxChars-48),
					}); err == nil {
						call.Arguments = encoded
					}
				}
				part.ToolCall = &call
			}
			if part.ToolResult != nil {
				result := *part.ToolResult
				result.Content = truncateTextToChars(result.Content, maxChars)
				result.Images = nil
				result.Media = nil
				result.ContentParts = append([]core.ToolContentPart(nil), result.ContentParts...)
				for i := range result.ContentParts {
					result.ContentParts[i].Text = truncateTextToChars(result.ContentParts[i].Text, maxChars)
					result.ContentParts[i].ImageData = nil
				}
				part.ToolResult = &result
			}
			parts = append(parts, part)
		}
		message.Parts = parts
		if len(parts) > 0 {
			out = append(out, message)
		}
	}
	return PrepareContextSnapshot(out)
}

func truncateTextToChars(text string, maxChars int) string {
	if len(text) <= maxChars {
		return text
	}
	cut := maxChars
	for cut > 0 && !utf8.ValidString(text[:cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}

func stableMainPrefixEnd(messages []core.Message) int {
	end := 0
	for end < len(messages) && (messages[end].Role == core.RoleSystem || messages[end].Role == core.RoleDeveloper) {
		end++
	}
	if end < len(messages) && messages[end].CacheAnchor {
		end++
		if end < len(messages) && messages[end].Role == core.RoleAssistant {
			end++
		}
	}
	return end
}

func joinMessages(groups ...[]core.Message) []core.Message {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	messages := make([]core.Message, 0, total)
	for _, group := range groups {
		messages = append(messages, group...)
	}
	return messages
}

func estimateSideMessageTokens(messages []core.Message) int {
	// The shared estimator covers model-visible text/reasoning/tool payloads.
	// Side snapshots can also contain opaque provider replay and multimodal data;
	// count their serialized bytes conservatively so they cannot bypass fitting.
	total := engine.EstimateMessageTokens(messages)
	for _, message := range messages {
		total += 4 // role and message envelope
		for _, part := range message.Parts {
			total += 4 // content-part envelope
			if part.ProviderReplay != nil {
				total += engine.EstimateTokens(string(part.ProviderReplay.Raw))
			}
			if part.ImageData != nil {
				total += engine.EstimateTokens(part.ImageData.Base64)
			}
			if part.ImagePath != "" {
				total += estimateFilePathTokens(part.ImagePath, 4)
			}
			if part.FileData != nil {
				total += engine.EstimateTokens(part.FileData.Base64)
				if part.FileData.Base64 == "" && part.FileData.SizeBytes > 0 {
					total += int(part.FileData.SizeBytes+2) / 3
				}
			}
			if part.FilePath != "" {
				total += estimateFilePathTokens(part.FilePath, 3)
			}
			if part.ToolResult != nil {
				for _, contentPart := range part.ToolResult.ContentParts {
					total += engine.EstimateTokens(contentPart.Text)
					if contentPart.ImageData != nil {
						total += engine.EstimateTokens(contentPart.ImageData.Base64)
					}
				}
			}
		}
	}
	return total
}

func estimateFilePathTokens(path string, bytesPerToken int64) int {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 {
		return 0
	}
	return int((info.Size() + bytesPerToken - 1) / bytesPerToken)
}

func truncateTextToTokens(text string, maxTokens int) string {
	maxBytes := maxTokens * 4
	if len(text) <= maxBytes {
		return text
	}
	for maxBytes > 0 && !utf8.ValidString(text[:maxBytes]) {
		maxBytes--
	}
	return strings.TrimSpace(text[:maxBytes])
}

func AppendHistory(history []Entry, entry Entry) []Entry {
	if strings.TrimSpace(entry.Response) == "" {
		return history
	}
	history = append(history, entry)
	if len(history) > HistoryLimit {
		history = append([]Entry(nil), history[len(history)-HistoryLimit:]...)
	}
	return history
}

// restrictedRequest disables executable capabilities for all side turns. A proposal
// may subsequently add a schema, but never a tool implementation.
func restrictedRequest(req core.Request, ephemeral bool) core.Request {
	req.Messages = core.WithoutMessageAuthors(req.Messages)
	req.Ephemeral = ephemeral
	if ephemeral {
		req.SessionID = ""
	}
	req.Tools = nil
	req.ToolMap = nil
	req.ToolChoice = core.ToolChoice{}
	req.LastTurnToolChoice = nil
	req.ParallelToolCalls = false
	req.Search = false
	req.ForceExternalSearch = false
	req.DisableExternalWebFetch = true
	req.MaxTurns = 1
	req.Responses = &core.ResponsesOptions{
		ReasoningMode:           reqReasoningMode(req),
		MultiAgent:              core.MultiAgentOptions{Enabled: false, EnabledSet: true},
		ProgrammaticToolCalling: core.ProgrammaticToolCallingOptions{Enabled: false, EnabledSet: true},
	}
	return req
}

func runRequest(ctx context.Context, provider core.Provider, req core.Request, ephemeral bool, emit func(core.Event)) (Result, error) {
	req = restrictedRequest(req, ephemeral)
	stream, err := provider.Stream(ctx, req)
	if err != nil {
		return Result{}, err
	}
	defer stream.Close()

	errToolAttempt := errors.New("side question attempted tool use")
	collected, err := core.CollectTextStream(stream, func(event core.Event) error {
		switch event.Type {
		case core.EventToolCall, core.EventToolExecStart, core.EventToolExecEnd:
			if emit != nil {
				emit(core.Event{Type: core.EventTextDelta, Text: ToolAttemptResponse})
			}
			return errToolAttempt
		default:
			if emit != nil {
				emit(event)
			}
			return nil
		}
	})
	if errors.Is(err, errToolAttempt) {
		return Result{Response: ToolAttemptResponse, Usage: collected.Usage, Synthetic: true}, nil
	}
	if err != nil {
		return Result{Response: collected.Text, Usage: collected.Usage}, err
	}
	return Result{Response: strings.TrimSpace(collected.Text), Usage: collected.Usage}, nil
}

func reqReasoningMode(req core.Request) string {
	if req.Responses != nil {
		return req.Responses.ReasoningMode
	}
	return ""
}
