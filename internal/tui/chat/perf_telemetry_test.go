package chat

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestLoadStreamPerfConfigFromEnv(t *testing.T) {
	cfg := loadStreamPerfConfigFromEnv(func(key string) string {
		switch key {
		case streamPerfEnvSummary:
			return "1"
		case streamPerfEnvTrace:
			return "true"
		default:
			return ""
		}
	})

	if !cfg.enabled {
		t.Fatalf("expected enabled=true")
	}
	if !cfg.trace {
		t.Fatalf("expected trace=true")
	}

	disabled := loadStreamPerfConfigFromEnv(func(key string) string {
		switch key {
		case streamPerfEnvSummary:
			return "0"
		case streamPerfEnvTrace:
			return "false"
		default:
			return ""
		}
	})

	if disabled.enabled {
		t.Fatalf("expected enabled=false")
	}
	if disabled.trace {
		t.Fatalf("expected trace=false")
	}
}

func TestStreamPerfTelemetryAggregatesDurationsAndBacklog(t *testing.T) {
	var out bytes.Buffer
	telemetry := newStreamPerfTelemetry(streamPerfConfig{enabled: true}, &out)

	start := time.Unix(1700000000, 0)
	telemetry.StartTurn("sess-1", start)

	telemetry.RecordTextEvent(120)
	telemetry.RecordSmoothTickScheduled()
	telemetry.RecordSmoothTickScheduled()
	telemetry.RecordSmoothTickHandled(true, 90)

	telemetry.RecordFrameAt(start)
	telemetry.RecordFrameAt(start.Add(100 * time.Millisecond))
	telemetry.RecordFrameAt(start.Add(380 * time.Millisecond))

	telemetry.RecordDuration(durationMetricStreamEvent, 10*time.Millisecond)
	telemetry.RecordDuration(durationMetricStreamEvent, 20*time.Millisecond)
	telemetry.RecordDuration(durationMetricStreamEvent, 30*time.Millisecond)
	telemetry.RecordDuration(durationMetricSetContent, 7*time.Millisecond)

	summary := telemetry.SnapshotAt(start.Add(2 * time.Second))

	if summary.TextEvents != 1 {
		t.Fatalf("TextEvents=%d, want 1", summary.TextEvents)
	}
	if summary.SmoothTicksScheduled != 2 {
		t.Fatalf("SmoothTicksScheduled=%d, want 2", summary.SmoothTicksScheduled)
	}
	if summary.SmoothTicksHandled != 1 {
		t.Fatalf("SmoothTicksHandled=%d, want 1", summary.SmoothTicksHandled)
	}
	if summary.MaxSmoothTickBacklog != 2 {
		t.Fatalf("MaxSmoothTickBacklog=%d, want 2", summary.MaxSmoothTickBacklog)
	}
	if summary.MaxViewInterval != 280*time.Millisecond {
		t.Fatalf("MaxViewInterval=%v, want %v", summary.MaxViewInterval, 280*time.Millisecond)
	}
	if summary.StreamEventDurations.P50 != 20*time.Millisecond {
		t.Fatalf("StreamEventDurations.P50=%v, want %v", summary.StreamEventDurations.P50, 20*time.Millisecond)
	}
	if summary.StreamEventDurations.P95 != 30*time.Millisecond {
		t.Fatalf("StreamEventDurations.P95=%v, want %v", summary.StreamEventDurations.P95, 30*time.Millisecond)
	}
}

func TestModelStreamPerfSummaryEmitsOnceOnDone(t *testing.T) {
	model := newTestChatModel(false)

	var out bytes.Buffer
	model.streamPerf = newStreamPerfTelemetry(streamPerfConfig{enabled: true}, &out)
	model.streamPerf.StartTurn("sess-test", time.Now())

	model.streaming = true
	_, _ = model.Update(streamEventMsg{event: ui.TextEvent("hello world")})
	_, _ = model.Update(ui.SmoothTickMsg{})
	_, _ = model.Update(streamEventMsg{event: ui.DoneEvent(42)})
	_, _ = model.Update(streamEventMsg{event: ui.DoneEvent(0)})

	got := out.String()
	if strings.Count(got, "[stream-perf]") != 1 {
		t.Fatalf("expected one summary emission, got output: %q", got)
	}
}

func TestModelCoalescesSmoothTickSchedulingForBurstTextEvents(t *testing.T) {
	model := newTestChatModel(false)

	var out bytes.Buffer
	model.streamPerf = newStreamPerfTelemetry(streamPerfConfig{enabled: true}, &out)
	model.streamPerf.StartTurn("sess-test", time.Now())
	model.streaming = true

	_, _ = model.Update(streamEventMsg{event: ui.TextEvent("hello")})
	_, _ = model.Update(streamEventMsg{event: ui.TextEvent(" world")})

	if model.streamPerf.smoothTicksScheduled != 1 {
		t.Fatalf("expected exactly one scheduled smooth tick before first tick fires, got %d", model.streamPerf.smoothTicksScheduled)
	}
}

func TestModelSchedulesNextStreamReadImmediatelyDuringSmoothStreaming(t *testing.T) {
	model := newTestChatModel(false)
	model.streaming = true
	streamChan := make(chan ui.StreamEvent, 1)
	streamChan <- ui.TextEvent("next chunk")
	model.streamChan = streamChan

	_, cmd := model.Update(streamEventMsg{event: ui.TextEvent("hello world")})
	if cmd == nil {
		t.Fatal("expected text event to schedule follow-up commands")
	}
	if !model.smoothTickPending {
		t.Fatal("expected smooth tick to be pending after text event")
	}

	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected batched follow-up commands, got %T", msg)
	}
	foundStreamRead := false
	for _, batchedCmd := range batch {
		batchedMsg := batchedCmd()
		if streamMsg, ok := batchedMsg.(streamEventMsg); ok {
			foundStreamRead = true
			if streamMsg.event.Type != ui.StreamEventText || streamMsg.event.Text != "next chunk" {
				t.Fatalf("stream read event = %#v, want next text chunk", streamMsg.event)
			}
		}
	}
	if !foundStreamRead {
		t.Fatal("expected one batched command to immediately read the next stream event")
	}
}

func TestViewAltScreenThrottlesSetContentDuringStreaming(t *testing.T) {
	model := newTestChatModel(true)

	model.streaming = true
	model.streamRenderMinInterval = time.Hour

	// Prime first render.
	model.tracker.AddTextSegment("first", model.width)
	_ = model.View()
	firstRenderedVersion := model.viewCache.lastRenderedVersion

	// New streaming content arrives immediately after.
	model.tracker.AddTextSegment(" second", model.width)
	_ = model.View()

	if model.viewCache.lastRenderedVersion != firstRenderedVersion {
		t.Fatalf("expected lastRenderedVersion to remain %d when throttled, got %d", firstRenderedVersion, model.viewCache.lastRenderedVersion)
	}
}

func TestAttemptDiscardBypassesAltScreenRenderThrottle(t *testing.T) {
	model := newTestChatModel(true)
	model.streaming = true
	model.streamRenderMinInterval = 0
	model.messages = []session.Message{{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hello"}}, TextContent: "hello"}}
	model.bumpContentVersion()

	model.tracker.AddTextSegment("partial", model.width)
	model.viewCache.lastViewportView = "partial"
	model.viewCache.lastSetContentAt = time.Now()
	model.viewCache.lastRenderedVersion = model.viewCache.contentVersion
	model.streamRenderMinInterval = time.Hour
	if !strings.Contains(model.viewCache.lastViewportView, "partial") {
		t.Fatalf("precondition: expected partial text in viewport, got %q", model.viewCache.lastViewportView)
	}

	_, _ = model.Update(streamEventMsg{event: ui.AttemptDiscardEvent()})
	_ = model.View()

	if strings.Contains(model.viewCache.lastViewportView, "partial") {
		t.Fatalf("discarded partial text remained visible after immediate render: %q", model.viewCache.lastViewportView)
	}
	if model.viewCache.lastSetContentAt.IsZero() {
		t.Fatal("expected View to rebuild content immediately after discard")
	}
}

func TestModelSchedulesRenderTickWhenThrottledContentPending(t *testing.T) {
	model := newTestChatModel(true)
	model.streaming = true
	model.streamRenderMinInterval = time.Second
	model.viewCache.lastSetContentAt = time.Now()
	model.viewCache.contentVersion = 2
	model.viewCache.lastRenderedVersion = 1

	cmd := model.maybeScheduleStreamRenderTick()
	if cmd == nil {
		t.Fatal("expected a render tick command when throttled content is pending")
	}
	if !model.streamRenderTickPending {
		t.Fatal("expected streamRenderTickPending=true after scheduling render tick")
	}
}

func New(cfg *config.Config, provider core.Provider, engine *engine.Engine, providerKey string, modelName string, mcpManager *mcp.Manager, maxTurns int, forceExternalSearch bool, disableExternalWebFetch bool, searchEnabled bool, localTools []string, toolsStr string, mcpStr string, showStats bool, initialText string, store session.Store, sess *session.Session, altScreen bool, autoSendQueue []string, autoSendExitOnDone bool, textMode bool, agentName string, platformDeveloperMessage string, yolo bool, toolMgrs ...*tools.ToolManager) *Model {
	requested := tools.ModePrompt
	if yolo {
		requested = tools.ModeYolo
	} else if len(toolMgrs) > 0 && toolMgrs[0] != nil && toolMgrs[0].ApprovalMgr != nil {
		requested = toolMgrs[0].ApprovalMgr.ApprovalMode()
	}
	return NewWithFastProviderAndApproval(cfg, provider, nil, engine, providerKey, modelName, mcpManager, maxTurns, forceExternalSearch, disableExternalWebFetch, searchEnabled, localTools, toolsStr, mcpStr, showStats, initialText, store, sess, altScreen, autoSendQueue, autoSendExitOnDone, textMode, agentName, platformDeveloperMessage, yolo, requested, toolMgrs...)
}

func newTestChatModel(altScreen bool) *Model {
	provider := mockprovider.NewMockProvider("mock")
	eng := engine.NewEngine(provider, nil)

	return New(
		&config.Config{DefaultProvider: "mock", Chat: config.ChatConfig{TerminalTitle: string(TerminalTitleOff)}},
		provider,
		eng,
		"mock",
		"mock-model",
		nil,
		20,
		false,
		false,
		false,
		nil,
		"",
		"",
		false,
		"",
		nil,
		nil,
		altScreen,
		nil,
		false,
		false,
		"",
		"",
		false, // yolo
	)
}

func BenchmarkPasteAndSendMinifiedJSON(b *testing.B) {
	payload := `[` + strings.Repeat(`{"x":0},`, 4095) + `123456]`
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		m := newTestChatModel(true)
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.View()
		m.Update(tea.PasteMsg{Content: payload})
		m.View()
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.View()
		if len(m.messages) != 1 || m.messages[0].TextContent != payload {
			b.Fatal("minified payload changed")
		}
	}
}

func TestLargeDraftWrapCapacity(t *testing.T) {
	m := newTestChatModel(true)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	small := m.textarea.MaxHeight
	var lines []string
	for i := range 400 {
		lines = append(lines, fmt.Sprintf("row %d: inspect this", i))
	}
	draft := strings.Join(lines, "\n")
	m.Update(tea.PasteMsg{Content: draft})
	m.Update(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl})
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if m.textarea.Value() != draft+"x" || m.textarea.Height() != 10 || m.textarea.MaxHeight <= len(lines) {
		t.Fatalf("expanded draft: rows %d height %d capacity %d", m.textarea.LineCount(), m.textarea.Height(), m.textarea.MaxHeight)
	}
	m.setTextareaValue("short")
	if m.textarea.MaxHeight != small || m.textarea.Height() != 1 {
		t.Fatal("large draft settings leaked to a new draft")
	}
	lines[1] = strings.Repeat("z", 32768)
	if composerWrapCapacity(lines) != small {
		t.Fatal("large lines must keep the small cache")
	}
}

func BenchmarkEditExpandedDraft(b *testing.B) {
	m := newTestChatModel(true)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	var rows []string
	for i := range 400 {
		rows = append(rows, fmt.Sprintf("row %04d: %s", i, strings.Repeat("x", 70)))
	}
	m.setTextareaValue(strings.Join(rows, "\n"))
	m.View()
	for b.Loop() {
		m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
		m.View()
		m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
		m.View()
	}
}
