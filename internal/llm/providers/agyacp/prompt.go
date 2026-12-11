package agyacp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const replayHistoricalToolCap = 2000

type promptBuilder struct {
	provider       *Provider
	compactHistory bool
	text           strings.Builder
	blocks         []acpContent
}

func (b *promptBuilder) flush() error {
	if b.text.Len() == 0 {
		return nil
	}
	b.blocks = append(b.blocks, acpContent{Type: "text", Text: b.text.String()})
	b.text.Reset()
	return nil
}

func (b *promptBuilder) add(part core.Part) error {
	switch part.Type {
	case core.PartText, core.PartAgentMention:
		b.text.WriteString(part.Text)
		b.text.WriteByte('\n')
	case core.PartImage:
		if part.ImageData != nil {
			if err := b.flush(); err != nil {
				return err
			}
			b.blocks = append(b.blocks, acpContent{Type: "image", Data: part.ImageData.Base64, MimeType: part.ImageData.MediaType})
		}
	case core.PartFile:
		if part.FileData != nil {
			if b.compactHistory && len(part.FileData.Base64) > replayHistoricalToolCap {
				fmt.Fprintf(&b.text, "\n[earlier attachment %s, MIME %s, %d base64 bytes omitted]\n", part.FileData.Filename, part.FileData.MediaType, len(part.FileData.Base64))
				return nil
			}
			fmt.Fprintf(&b.text, "\n[attachment %s, MIME %s, base64]\n%s\n", part.FileData.Filename, part.FileData.MediaType, part.FileData.Base64)
		}
	case core.PartToolCall:
		if part.ToolCall != nil {
			b.writeToolCall(part.ToolCall)
		}
	case core.PartToolResult:
		if part.ToolResult != nil {
			content := replayToolResultText(part.ToolResult)
			if b.compactHistory && len(content) > replayHistoricalToolCap {
				content = compactReplayText(content, replayHistoricalToolCap)
			}
			b.text.WriteString(content)
		}
	}
	return nil
}

func (b *promptBuilder) writeToolCall(call *core.ToolCall) {
	args := call.Arguments
	if b.compactHistory && len(args) > replayHistoricalToolCap {
		if encoded, err := json.Marshal(compactReplayText(string(args), replayHistoricalToolCap)); err == nil {
			args = encoded
		}
	}
	// Strip provider-internal opaque ThoughtSig when flattening tool calls.
	data, _ := json.Marshal(struct {
		ID        string          `json:"id,omitempty"`
		Name      string          `json:"name,omitempty"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}{
		ID:        call.ID,
		Name:      call.Name,
		Arguments: args,
	})
	b.text.Write(data)
}

func replayToolResultText(result *core.ToolResult) string {
	if len(result.ContentParts) > 0 {
		var joined strings.Builder
		for _, part := range result.ContentParts {
			if part.Type == core.ToolContentPartText && part.Text != "" {
				joined.WriteString(part.Text)
				joined.WriteByte('\n')
			}
		}
		if joined.Len() > 0 {
			return joined.String()
		}
	}
	return result.Content
}

func compactReplayText(text string, maxBytes int) string {
	half := maxBytes / 2
	head := utf8Head(text, half)
	tail := utf8Tail(text, half)
	omitted := len(text) - len(head) - len(tail)
	if omitted <= 0 {
		return text
	}
	return fmt.Sprintf("%s\n[... %d bytes of earlier tool output omitted ...]\n%s", head, omitted, tail)
}

func (p *Provider) promptBlocks(req core.Request) ([]acpContent, error) {
	logical := p.logicalMessages(req)
	prefixNotice := ""
	if p.state.MessagesSent == 0 && len(logical) > 200 {
		logical = logical[len(logical)-200:]
		prefixNotice = "[Earlier transcript omitted: bounded safe-mode replay retains the latest 200 messages.]\n"
	}
	blocks, err := p.renderMessages(logical, prefixNotice, -1)
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("agy ACP resumed session has no new messages to send")
	}
	if totalBlockTextBytes(blocks) <= promptBudget {
		return blocks, nil
	}
	// On replay with earlier history (such as mid-conversation forks or restarts),
	// keep the current user turn intact by compacting bulky historical tool
	// outputs first, then spilling older history while retaining the newest tail.
	if p.state.MessagesSent == 0 && !p.ephemeral && !p.noTools {
		if tailStart := replayTailStart(logical); tailStart > 0 {
			return p.budgetReplayPrompt(logical, prefixNotice, tailStart)
		}
	}
	// agy caps aggregate user text, not individual content blocks.
	return p.limitPrompt(blocks)
}

func (p *Provider) renderMessages(messages []core.Message, prefixNotice string, compactBefore int) ([]acpContent, error) {
	b := promptBuilder{provider: p}
	if prefixNotice != "" {
		b.text.WriteString(prefixNotice)
	}
	for i, message := range messages {
		if message.Role == core.RoleSystem || message.Role == core.RoleEvent {
			continue
		}
		b.compactHistory = compactBefore >= 0 && i < compactBefore
		if message.Role != core.RoleUser {
			fmt.Fprintf(&b.text, "\n[replayed %s]\n", message.Role)
		}
		for _, part := range message.Parts {
			if err := b.add(part); err != nil {
				return nil, err
			}
		}
	}
	if err := b.flush(); err != nil {
		return nil, err
	}
	return b.blocks, nil
}

func replayTailStart(messages []core.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == core.RoleUser {
			return i
		}
	}
	return 0
}

func totalBlockTextBytes(blocks []acpContent) int {
	total := 0
	for _, block := range blocks {
		total += len(block.Text)
	}
	return total
}

func (p *Provider) budgetReplayPrompt(logical []core.Message, prefixNotice string, tailStart int) ([]acpContent, error) {
	// Pass 1: compact bulky historical tool calls/results and attachments while
	// leaving the current user turn verbatim. Often eliminates any need to spill.
	compacted, err := p.renderMessages(logical, prefixNotice, tailStart)
	if err != nil {
		return nil, err
	}
	if totalBlockTextBytes(compacted) <= promptBudget {
		return compacted, nil
	}

	// Pass 2: preserve the full current user turn and as many newest compacted
	// historical messages as fit, spilling the omitted earlier history once.
	currentBlocks, err := p.renderMessages(logical[tailStart:], "", -1)
	if err != nil {
		return nil, err
	}
	currentText, currentImages := splitTextAndImages(currentBlocks)
	markerReserve := 400 + len(prefixNotice)
	historyBudget := promptBudget - len(currentText) - markerReserve
	if historyBudget < 0 {
		// Even the current turn alone exceeds the budget; spill everything once
		// and preserve head + tail via limitPrompt.
		return p.limitPrompt(compacted)
	}

	history := logical[:tailStart]
	renderedText := make([]string, len(history))
	renderedImages := make([][]acpContent, len(history))
	for i := range history {
		blocks, err := p.renderMessages(history[i:i+1], "", 1)
		if err != nil {
			return nil, err
		}
		renderedText[i], renderedImages[i] = splitTextAndImages(blocks)
	}
	keepFrom := len(history)
	keptBytes := 0
	for i := len(history) - 1; i >= 0; i-- {
		if keptBytes+len(renderedText[i]) > historyBudget {
			break
		}
		keptBytes += len(renderedText[i])
		keepFrom = i
	}
	if keepFrom == 0 {
		return p.limitPrompt(compacted)
	}

	omittedBlocks, err := p.renderMessages(history[:keepFrom], "", -1)
	if err != nil {
		return nil, err
	}
	omittedText, omittedImages := splitTextAndImages(omittedBlocks)
	spillID, err := p.spill(omittedText)
	if err != nil {
		return nil, err
	}

	var out strings.Builder
	if prefixNotice != "" {
		out.WriteString(prefixNotice)
	}
	imageNote := ""
	if len(omittedImages) > 0 {
		imageNote = fmt.Sprintf(", %d images omitted", len(omittedImages))
	}
	fmt.Fprintf(&out, "[Earlier replayed transcript (%d messages, %d bytes%s) spilled: read_spill(id=%q, offset=0). Recent history and current turn follow.]\n",
		keepFrom, len(omittedText), imageNote, spillID)
	var images []acpContent
	for i := keepFrom; i < len(history); i++ {
		out.WriteString(renderedText[i])
		images = append(images, renderedImages[i]...)
	}
	out.WriteString(currentText)
	images = append(images, currentImages...)
	return append([]acpContent{{Type: "text", Text: out.String()}}, images...), nil
}

func splitTextAndImages(blocks []acpContent) (string, []acpContent) {
	var text strings.Builder
	var images []acpContent
	for _, block := range blocks {
		if block.Type == "text" {
			text.WriteString(block.Text)
		} else {
			images = append(images, block)
		}
	}
	return text.String(), images
}

func (p *Provider) limitPrompt(blocks []acpContent) ([]acpContent, error) {
	if totalBlockTextBytes(blocks) <= promptBudget {
		return blocks, nil
	}
	allText, images := splitTextAndImages(blocks)
	bounded, err := p.budgetPrompt(allText)
	if err != nil {
		return nil, err
	}
	return append([]acpContent{{Type: "text", Text: bounded}}, images...), nil
}
