package chat

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
)

func TestPersistentCommandRequiresExplicitNewAstraPrompt(t *testing.T) {
	for _, tc := range []struct {
		model, input string
		busy         bool
	}{
		{"gpt-6.3-astra", "/persistent", false},
		{"gpt-6.3-astra", "/pers do it", false},
		{"gpt-6.3-astra", "/persistent do it", true},
		{"gpt-6.2-astra", "/persistent do it", false},
	} {
		m, _ := newEffortCmdTestModel("openai", tc.model)
		m.streaming = tc.busy
		m.setTextareaValue(tc.input)
		m.ExecuteCommand(tc.input)
		if m.footerMessageTone != "warning" || m.textarea.Value() != tc.input || len(m.messages) != 0 {
			t.Errorf("unexpected submission for %+v: %s", tc, m.footerMessage)
		}
	}
}

func TestPersistentRunnerRequestIsNotSticky(t *testing.T) {
	m := newTestChatModel(false)
	runner := &capturingChatRunner{requests: make(chan runpkg.Request, 1)}
	m.SetRunner(runner)
	for _, optIn := range []*core.PersistentTurn{core.NewPersistentTurn(), nil} {
		cmd := m.startStreamTurn("hello", nil, optIn)
		done := make(chan struct{})
		go func() { defer close(done); cmd() }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream command did not finish")
		}
		select {
		case got := <-runner.requests:
			if got.Persistent != optIn {
				t.Fatal("opt-in was lost or inherited")
			}
		case <-time.After(time.Second):
			t.Fatal("no runner request")
		}
		if m.streamDone != nil {
			select {
			case <-m.streamDone:
			case <-time.After(time.Second):
				t.Fatal("unsettled run")
			}
		}
	}
}
