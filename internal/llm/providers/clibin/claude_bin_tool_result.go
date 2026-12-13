package clibin

import (
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/mcpcontent"
	"github.com/term-llm/term-llm/internal/mcphttp"
)

// formatToolResultForClaude builds the MCP tool result for Claude Code. Content
// carries all text (plus any pending inline-flush notice). When the output has
// images, Parts preserves the tool's text/image order (see mcpcontent.Parts).
// Claude Code runs with --tools "" so it cannot Read a temp-file path; images
// must travel inline over MCP.
func (p *ClaudeBinProvider) formatToolResultForClaude(output core.ToolOutput) mcphttp.ToolResult {
	result := &core.ToolResult{Content: output.Content, ContentParts: output.ContentParts}
	base := core.ToolResultTextContent(result)
	text := p.appendInlineFlushNotice(base)
	parts := mcpcontent.Parts(core.ToolResultContentParts(result), base)
	if !mcpcontent.HasImage(parts) {
		return mcphttp.ToolResult{Content: text}
	}
	parts = mcpcontent.AppendText(parts, text[len(base):])
	return mcphttp.ToolResult{Content: text, Parts: parts}
}
