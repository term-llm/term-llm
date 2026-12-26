package ask

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAskJSONRetryDiscard(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	configDir := filepath.Join(configHome, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(`
default_provider: mock
providers: {mock: {model: mock-model}}
sessions: {enabled: false}
skills: {enabled: false}
`), 0o600))

	for _, tc := range []struct {
		name, firstText string
		want            []string
	}{
		{"after text", "bad", []string{"bad", "attempt.discard", "retry", "good", "done"}},
		{"before text", "", []string{"retry", "good", "done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &disconnectingJSONProvider{
				MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("good"),
				firstText:    tc.firstText,
			}
			var stdout, stderr bytes.Buffer
			deps := testDependencies(&stdout, &stderr)
			deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
			err := Run(t.Context(), []string{"Explain git rebase"}, Options{JSON: true, Text: true, MaxTurns: 5}, deps)
			if err != nil {
				t.Fatalf("Run() error: %v\nstderr: %s", err, &stderr)
			}

			var text strings.Builder
			var timeline []string
			for _, event := range parseJSONL(t, stdout.String()) {
				switch event["type"] {
				case "text.delta":
					delta := event["text"].(string)
					text.WriteString(delta)
					timeline = append(timeline, delta)
				case "attempt.discard":
					if event["text_deltas"] != float64(1) {
						t.Errorf("expected one retracted text delta, got %v", event)
					}
					text.Reset()
					fallthrough
				case "retry", "done":
					timeline = append(timeline, event["type"].(string))
				}
			}
			if got := text.String(); got != "good" {
				t.Errorf("reconstructed text = %q, want good", got)
			}
			if !slices.Equal(timeline, tc.want) {
				t.Errorf("stream timeline = %q, want %q", timeline, tc.want)
			}
		})
	}
}

type disconnectingJSONProvider struct {
	*mockprovider.MockProvider
	firstText string
	started   bool
}

func (p *disconnectingJSONProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if p.started {
		return p.MockProvider.Stream(ctx, req)
	}
	p.started = true
	return corestream.New(ctx, func(_ context.Context, send corestream.Sender) error {
		if p.firstText != "" {
			if err := send.Send(core.Event{Type: core.EventTextDelta, Text: p.firstText}); err != nil {
				return err
			}
		}
		return &corestream.StreamIncompleteError{Transport: "test stream", Terminal: "done"}
	}), nil
}

func TestJSONDiscardPreservesTextBeforeHiddenProgressTool(t *testing.T) {
	bridge := NewProgressiveBridge(16)
	for _, event := range []core.Event{
		{Type: core.EventTextDelta, Text: "kept"},
		{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "u1", Name: "update_progress"}},
		{Type: core.EventTextDelta, Text: "bad"},
		{Type: core.EventTextDelta, Text: " partial"},
		{Type: core.EventAttemptDiscard},
		{Type: core.EventRetry},
		{Type: core.EventTextDelta, Text: "good"},
	} {
		must.NoErr(t, bridge.HandleEvent(event))
	}
	bridge.CloseSuccess()
	var buf bytes.Buffer
	_, streamErr, err := StreamJSONEvents(t.Context(), bridge.Events(), NewJSONEmitter(&buf))
	must.NoErr(t, err)
	must.NoErr(t, streamErr)
	var chunks []string
	for _, ev := range parseJSONL(t, buf.String()) {
		switch ev["type"] {
		case "text.delta":
			chunks = append(chunks, ev["text"].(string))
		case "attempt.discard":
			if ev["text_deltas"] != float64(2) {
				t.Fatalf("expected only two provisional chunks retracted, got %v", ev)
			}
			chunks = chunks[:len(chunks)-int(ev["text_deltas"].(float64))]
		}
	}
	if got := strings.Join(chunks, ""); got != "keptgood" {
		t.Fatalf("reconstructed text: %q", got)
	}
}

func TestFinalizationDiscardDoesNotRetractTimedOutPass(t *testing.T) {
	bridge := NewProgressiveBridge(4)
	text := core.Event{Type: core.EventTextDelta, Text: "partial", ProviderTurnIndexSet: true}
	must.NoErr(t, bridge.HandleEvent(text))
	// Timeout: the first stream never emitted Done.
	must.NoErr(t, bridge.nextPass(nil)(t.Context(), core.UserText("finalize")))
	must.NoErr(t, bridge.HandleEvent(text))
	must.NoErr(t, bridge.HandleEvent(core.Event{Type: core.EventAttemptDiscard}))
	bridge.CloseSuccess()
	<-bridge.Events()
	<-bridge.Events()
	if got := (<-bridge.Events()).DiscardTextDeltas; got != 1 {
		t.Fatalf("discarded %d text chunks, want 1", got)
	}
}
