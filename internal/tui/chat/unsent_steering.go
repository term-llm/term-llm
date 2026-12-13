package chat

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tui/chat/agentbarrier"
)

func (m *Model) processUnsent() *agentbarrier.Unsent {
	if m.mainRunManager != nil {
		return &m.mainRunManager.unsent
	}
	return &m.localUnsent
}

func (m *Model) chatTransitionBusy() bool {
	return !m.currentChatStop().Settled() || m.steeringHandoff != "" || (m.mainRunManager != nil && m.mainRunManager.steeringCoordinator(m.SessionID()) != nil)
}

func (m *Model) hasSteeringDraft() bool {
	return strings.TrimSpace(m.textarea.Value()) != "" || len(m.files)+len(m.images)+len(m.pasteChunks) > 0 || m.fileLoad != nil
}

func (m *Model) cmdUnsent(input string, args []string) (tea.Model, tea.Cmd) {
	if m.chatTransitionBusy() {
		return m.showFooterWarning("Wait for the interruption to settle before recovering queued guidance.")
	}
	if strings.TrimSpace(m.textarea.Value()) == strings.TrimSpace(input) {
		m.setTextareaValue("")
		m.completions.Hide()
	}
	id := m.SessionID()
	var rows []session.PendingSteering
	var deleteRow func(string) error
	if durable, ok := session.AsUnsentSteeringStore(m.store); ok {
		ctx, cancel := context.WithTimeout(m.rootContext(), turnLeaseAdmitTimeout)
		defer cancel()
		var err error
		rows, err = durable.ListUnsentSteering(ctx, id)
		if err != nil {
			return m.showFooterError(fmt.Sprintf("Could not list unsent guidance: %v", err))
		}
		deleteRow = func(rowID string) error { return durable.DeleteUnsentSteering(ctx, id, rowID) }
	} else {
		local := m.processUnsent()
		rows = local.List(id)
		deleteRow = func(rowID string) error { local.Delete(id, rowID); return nil }
	}
	if len(args) == 0 {
		return m.showSystemMessage(formatUnsentSteering(rows))
	}
	index, err := strconv.Atoi(args[0])
	if len(args) != 1 || err != nil || index < 1 || index > len(rows) {
		return m.showFooterWarning("Use /unsent to list queued guidance, then /unsent <number> to restore one draft.")
	}
	if m.hasSteeringDraft() {
		return m.showFooterWarning("Keep your current draft elsewhere or clear it before restoring unsent guidance.")
	}
	row := rows[index-1]
	if err := deleteRow(row.ID); err != nil {
		return m.showFooterError(fmt.Sprintf("Could not restore unsent guidance: %v", err))
	}
	m.restoreSteeringToComposer([]engine.QueuedSteering{{Message: row.Message, DisplayText: row.DisplayText}})
	return m.showFooterMuted("Restored as a draft; press Enter to send it.")
}

func formatUnsentSteering(rows []session.PendingSteering) string {
	if len(rows) == 0 {
		return "No unsent guidance."
	}
	var result strings.Builder
	result.WriteString("# Unsent guidance\nUse `/unsent <number>` to restore a message to an empty composer without sending it.\n\n")
	for i, row := range rows {
		summary := row.DisplayText
		if summary == "" {
			summary = row.AttachmentSummary
		}
		fmt.Fprintf(&result, "%d. %s\n", i+1, summary)
	}
	return result.String()
}
