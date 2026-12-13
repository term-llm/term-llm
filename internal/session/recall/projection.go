package recall

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/secrettext"
)

type row struct {
	ID       int64
	Sequence int
	Role     string
	Time     time.Time
	Parts    string
	Text     sql.NullString
	ClientID string
}

func clip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func redact(text string) (string, bool) {
	s, hits := secrettext.Default.Redact(text)
	return s, len(hits) > 0
}

// Decode an allowlist, never a whole provider replay payload. In particular
// text_content can include files and provider-only material, and a display
// override must win over every underlying text part.
func (m row) project() (string, bool) {
	if m.Role != "user" && m.Role != "assistant" {
		return "", false
	}
	var parts []struct {
		Type          core.PartType
		Text          string
		PromptExcerpt *string
	}
	if json.Unmarshal([]byte(m.Parts), &parts) != nil {
		return "", false
	}
	var display *string
	var lines []string
	for i, p := range parts {
		switch p.Type {
		case core.PartPathNote, core.PartGoalSteering, core.PartJobNotification, core.PartStallGuardNudge, core.PartPlatformContext, core.PartConversationStart:
			return "", false
		case core.PartDisplayText:
			display = &parts[i].Text
		case core.PartText:
			if p.PromptExcerpt != nil && m.Role == "user" {
				p.Text = *p.PromptExcerpt
			}
			if p.Text != "" {
				lines = append(lines, p.Text)
			}
		}
	}
	text := strings.Join(lines, "\n")
	if display != nil {
		text = *display
	}
	if m.Role == "user" {
		text = llm.StripEmbeddedFileText(text)
	}
	if m.synthetic(text) || strings.TrimSpace(text) == "" {
		return "", false
	}
	return redact(text)
}

func (m row) synthetic(text string) bool {
	if m.Role == "assistant" {
		return strings.TrimSpace(text) == engine.CompactionAckText || engine.IsHandoverAcknowledgement(text)
	}
	_, _, _, handover := engine.ParseHandoverDocument(text)
	return handover || engine.IsInternalCompactionSummaryText(text) || (m.ClientID == "" && core.IsLegacyGoalSteeringText(text))
}

type receipt struct {
	Tool, Status, CallID string
	Part                 int
}

func (m row) receipts() []receipt {
	type call struct {
		ID, Name string
		IsError  bool
	}
	var parts []struct {
		Type                 core.PartType
		ToolCall, ToolResult *call
	}
	if json.Unmarshal([]byte(m.Parts), &parts) != nil {
		return nil
	}
	var out []receipt
	for i, p := range parts {
		var c *call
		status := "unknown"
		switch p.Type {
		case core.PartToolCall:
			c = p.ToolCall
		case core.PartToolResult:
			c = p.ToolResult
			status = "completed"
			if c != nil && c.IsError {
				status = "reported_error"
			}
		}
		if c == nil || c.Name == "" || c.Name == Search || c.Name == Read {
			continue
		}
		name, _ := redact(c.Name)
		out = append(out, receipt{clip(name, 128), status, c.ID, i})
	}
	return out
}
