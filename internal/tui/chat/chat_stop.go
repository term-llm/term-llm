package chat

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tui/chat/agentbarrier"
)

func (m *MainRunManager) chatStopFor(sessionID string) *agentbarrier.Stop {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.chatStops[sessionID]
}

func (m *Model) currentChatStop() *agentbarrier.Stop {
	if m.mainRunManager != nil {
		return m.mainRunManager.chatStopFor(m.SessionID())
	}
	return m.chatStop
}

func (m *Model) chatTurnStopped() bool {
	stopped := m.agentUserStop.Load()
	return stopped != nil && stopped.Load()
}

func (m *Model) hasChatWork() bool {
	id := m.SessionID()
	if (m.streaming && !m.chatTurnStopped()) || m.streamCancelFunc != nil || len(m.pendingSteering) != 0 || m.steeringHandoff != "" || m.autoSendPending || m.sideQuestion.Running ||
		m.agentBarrierStarting.Load() || m.agentBarrierAdmitting.Load() || !m.currentChatStop().Settled() {
		return true
	}
	if m.mainRunManager != nil && m.mainRunManager.HasActive(id) {
		return true
	}
	if m.engine != nil && m.engine.HasLiveCodeModeCells(id) {
		return true
	}
	if tools.HasRunningAgents(id) {
		return true
	}
	if delivery := session.AsAgentRunDeliveryStore(m.store); delivery != nil {
		ctx, cancel := context.WithTimeout(m.rootContext(), turnLeaseAdmitTimeout)
		defer cancel()
		return agentbarrier.NeedsResources(ctx, delivery, id)
	}
	return false
}

// startChatStop publishes the gate and records human authority before any
// cancellation callbacks can publish a terminal event or race admission.
func (m *Model) startChatStop() tea.Cmd {
	id := m.SessionID()
	previous := m.currentChatStop()
	if previous != nil {
		select {
		case <-previous.Done: // allow retry of a failed durable stop
		default:
			return nil
		}
	}
	stop := &agentbarrier.Stop{SessionID: id, Done: make(chan struct{})}
	m.chatStop = stop
	eng, store, ctx := m.engine, m.store, m.rootContext()
	done := m.streamDone
	var run *mainRunState
	var rush *agentbarrier.Steering
	manager := m.mainRunManager
	if manager != nil {
		manager.mu.Lock()
		if manager.chatStops == nil {
			manager.chatStops = make(map[string]*agentbarrier.Stop)
		}
		manager.chatStops[id] = stop
		run, rush = manager.runs[id], manager.steeringCoordinator(id)
		if run != nil {
			run.userStop.Store(true)
			done = run.done
			if run.engine != nil {
				eng = run.engine
			}
		}
		if rush != nil {
			rush.Cancel()
		}
		manager.mu.Unlock()
		ctx = manager.ctx
	}
	wait := runpkg.InterruptConversation(eng, id, done)
	m.cancelChatTurn(run)
	m.cancelLocalInterruptWork()
	m.pauseGoalForLocalAction("paused because the conversation was stopped")
	var handoff <-chan struct{}
	if rush != nil {
		handoff = rush.Released()
	}
	go stop.Settle(ctx, store, m.processUnsent(), eng, wait, handoff)
	m.interruptNotice = "Stop requested."
	return stop.NoticeCmd(ctx, streamCancelMaxWait)
}

func (m *Model) cancelChatTurn(run *mainRunState) {
	m.autoSendQueue, m.queuedMainSkillActivations = nil, nil
	m.autoSendPending = false
	m.pendingStreamModelSwitch = nil
	m.branchAutoSend, m.handoverAutoSend = "", ""
	m.inlineCompletionPendingKey = nil
	m.restoreQueuedBranchSend()
	m.cancelSideQuestion()
	stopped := m.agentUserStop.Load()
	if stopped == nil {
		stopped = &atomic.Bool{}
		m.agentUserStop.Store(stopped)
	}
	stopped.Store(true)
	if run != nil {
		cancelMainRunPendingUI(run)
		run.cancel()
	}
	if m.streaming || m.streamCancelFunc != nil {
		m.phase = "Stopping..."
		m.setStreamCancelRequested(true)
		if m.streamCancelFunc != nil {
			m.streamCancelFunc()
			m.streamCancelFunc = nil
		}
	}
	m.clearPendingSteering()
}

func (m *Model) handleChatStopNotice(msg agentbarrier.StopNotice) (tea.Model, tea.Cmd) {
	if m.currentChatStop() != msg.Stop || m.SessionID() != msg.Stop.SessionID {
		return m, nil
	}
	if msg.Waiting {
		m.interruptNotice = "Stop requested — work has not settled yet"
		return m, msg.Stop.NoticeCmd(m.rootContext(), 0)
	}
	if msg.Stop.Err != nil {
		return m.showFooterWarning(fmt.Sprintf("Could not finish Stop: %v. Retry /stop before sending.", msg.Stop.Err))
	}
	m.interruptNotice = "Stopped. Use /unsent to recover queued guidance."
	return m, nil
}

func isChatStopCommand(value string) bool {
	action, ok := engine.ClassifyInterruptImmediate(value)
	return ok && action == engine.InterruptCancel
}

func (m *Model) executeChatStop(input string) (tea.Model, tea.Cmd) {
	if strings.TrimSpace(m.textarea.Value()) == strings.TrimSpace(input) {
		m.setTextareaValue("")
		m.completions.Hide()
	}
	return m, m.startChatStop()
}
