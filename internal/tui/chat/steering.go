package chat

import (
	"context"
	"errors"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tui/chat/agentbarrier"
	"github.com/term-llm/term-llm/internal/ui"
)

type steeringReadyMsg struct {
	sessionID   string
	operationID string
	err         error
	rows        []*session.Message
}

func (m *MainRunManager) steeringCoordinator(sessionID string) *agentbarrier.Steering {
	if m == nil {
		return nil
	}
	value, ok := m.steering.Load(sessionID)
	if !ok {
		return nil
	}
	return value.(*agentbarrier.Steering)
}

func (m *MainRunManager) Rush(id, expectedRunID string, eng *engine.Engine, store session.Store) (tea.Cmd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	source := m.runs[id]
	if source == nil || source.id != expectedRunID || m.steeringCoordinator(id) != nil || !m.chatStops[id].Settled() {
		return nil, errors.New("transition_in_progress")
	}
	if source.engine != nil {
		eng = source.engine
	}
	opID := session.NewID()
	op := session.RushOperation{SessionID: id, RequestID: opID, SourceResponseID: source.id, SourceEpoch: source.epoch, Fence: int64(m.nextRun.Add(1)), ReplacementResponseID: "tui-rush-" + opID}
	coordinator, err := agentbarrier.Freeze(m.ctx, eng, store, op, func() { source.userStop.Store(true); cancelMainRunPendingUI(source); source.cancel() }, source.done, &m.unsent,
		func(c *agentbarrier.Steering) { m.steering.CompareAndDelete(id, c) })
	if err != nil || coordinator == nil {
		return nil, err
	}
	m.steering.Store(id, coordinator)
	return func() tea.Msg {
		rows, err := coordinator.Run(func(entries []engine.QueuedSteering) []*session.Message {
			rows := []*session.Message{session.NewMessage(id, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: engine.SteeringInterruptionNotice}}}, -1)}
			for _, entry := range entries {
				rows = append(rows, sessionMessageForSteering(id, entry.DisplayText, entry.Message))
			}
			return rows
		})
		return steeringReadyMsg{sessionID: id, operationID: opID, rows: rows, err: err}
	}, nil
}

func (m *Model) rushPendingSteering() (tea.Model, tea.Cmd) {
	if m.steeringHandoff != "" {
		return m, nil
	}
	if m.mainRunManager == nil || m.engine == nil || !m.engine.SteeringAvailability().CanRush {
		return m, nil
	}
	command, err := m.mainRunManager.Rush(m.SessionID(), m.mainRunID, m.engine, m.store)
	if err != nil {
		return m.showFooterWarning("Could not start a steered run. Your queued messages are still pending.")
	}
	if command == nil {
		return m, nil
	}
	coordinator := m.mainRunManager.steeringCoordinator(m.SessionID())
	m.steeringHandoff = coordinator.ID
	if m.store == nil {
		m.pauseGoalForLocalAction("paused because the conversation was steered")
	}
	m.interruptNotice = "Interrupting…"
	return m, command
}

func (m *Model) handleSteeringReady(msg steeringReadyMsg) (tea.Model, tea.Cmd) {
	if msg.sessionID != m.SessionID() || msg.operationID != m.steeringHandoff {
		return m, nil
	}
	if msg.err != nil {
		m.steeringHandoff = ""
		if m.currentChatStop() != nil && m.chatTurnStopped() {
			return m, nil
		}
		m.interruptNotice = "Could not steer now: " + msg.err.Error() + " — check /unsent or the queue"
		return m, nil
	}
	coordinator := m.mainRunManager.steeringCoordinator(msg.sessionID)
	if coordinator == nil || coordinator.Cancelled() {
		// Initial input was already committed: show the unanswered rows, never
		// reclassify them as pending or lose them in the last UI-tick Stop race.
		m.interruptNotice = "Stopped before the steered run started — guidance kept in /unsent"
		if m.store != nil {
			m.appendSteeringInitialRows(msg.rows)
			m.interruptNotice = "Stopped before the steered run started — guidance kept in the conversation"
		}
		m.clearPendingSteering()
		m.steeringHandoff = ""
		return m, nil
	}
	coordinator.Commit()
	rows := msg.rows
	// Materialize the source's partial output before starting a new generation.
	if m.streaming {
		_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(context.Canceled), generation: m.streamGeneration, mainRunID: m.mainRunID, mainRunSubscription: m.mainRunSubscription})
	}
	m.appendSteeringInitialRows(rows)
	m.clearPendingSteering()
	draft := m.textarea.Value()
	images := m.images
	files := m.files
	pastes := m.pasteChunks
	_, cmd := m.beginUserResponse("", fmt.Sprintf("❯ %d pending steering message(s)", len(rows)-1), nil)
	m.setTextareaValue(draft)
	m.images = images
	m.files = files
	m.pasteChunks = pastes
	m.interruptNotice = "Starting steered run…"
	return m, cmd
}

// Source terminal processing can reload the transcript after Rush's initial
// input transaction commits. Do not append those same rows a second time.
func (m *Model) appendSteeringInitialRows(rows []*session.Message) {
	before := len(m.messages)
	for _, row := range rows {
		if slices.ContainsFunc(m.messages, func(existing session.Message) bool {
			return (row.ID > 0 && existing.ID == row.ID) ||
				(row.ClientMessageID != "" && existing.ClientMessageID == row.ClientMessageID)
		}) {
			continue
		}
		m.messages = append(m.messages, *row)
	}
	if len(m.messages) != before {
		m.invalidateHistoryCache()
		m.scrollToBottom = true
	}
}

type steeringStartFailedMsg struct {
	generation  uint64
	operationID string
	err         error
}
