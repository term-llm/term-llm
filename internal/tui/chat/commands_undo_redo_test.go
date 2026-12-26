package chat

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestRejectedUndoRedoPreservesComposerDraft(t *testing.T) {
	for _, tc := range []struct {
		name, draft, footer string
		completion, async   bool
	}{
		{name: "invalid arguments", draft: "/undo 2\nnotes for my next prompt", footer: "Usage: /undo"},
		{name: "empty transcript", draft: "/undo", footer: "Nothing to undo.", async: true},
		{name: "empty redo stack from completion", draft: "/red", footer: "Nothing to redo.", completion: true, async: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sessiontest.New(t)
			sess := &session.Session{ID: session.NewID(), Mode: session.ModeChat}
			must.NoErr(t, store.Create(context.Background(), sess))
			m := newCmdTestModel(store)
			m.sess = sess
			m.keyMap = DefaultKeyMap()
			m.completions = NewCompletionsModel(m.styles)
			m.setTextareaValue(tc.draft)
			m.textarea.SetCursorColumn(2)
			if tc.completion {
				m.updateCompletions()
				if selected := m.completions.Selected(); !m.completions.IsVisible() || selected == nil || selected.Name != "redo" {
					t.Fatal("expected visible /redo completion")
				}
			}

			updated, cmd := m.handleKeyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = updated.(*Model)
			if tc.async {
				if cmd == nil || !m.transcriptMutationInFlight {
					t.Fatal("expected asynchronous transcript mutation")
				}
				updated, _ = m.Update(cmd())
				m = updated.(*Model)
			}
			if m.transcriptMutationInFlight || m.footerMessage != tc.footer {
				t.Fatalf("rejection: in flight = %v, footer = %q; want %q", m.transcriptMutationInFlight, m.footerMessage, tc.footer)
			}
			if got := m.textarea.Value(); got != tc.draft {
				t.Fatalf("composer after rejection = %q, want %q", got, tc.draft)
			}
			if got := m.textarea.Column(); got != 2 {
				t.Fatalf("composer column after rejection = %d, want 2", got)
			}
		})
	}
}

func TestTranscriptMutationPreservesNewerDraft(t *testing.T) {
	for _, redo := range []bool{false, true} {
		m := newTestChatModel(false)
		m.sess = &session.Session{ID: session.NewID()}
		m.setTextareaValue("/undo")
		if redo {
			m.setTextareaValue("/redo")
		}
		msg := transcriptMutationDoneMsg{sessionID: m.sess.ID, sess: m.sess, redo: redo, draft: m.captureComposerSnapshot()}
		msg.result.UserText = "undone prompt"
		m.setTextareaValue("new draft")
		_, _ = m.Update(msg)
		if got := m.textarea.Value(); got != "new draft" {
			t.Fatalf("redo=%t: newer draft replaced with %q", redo, got)
		}
	}
}

func TestPromptHistoryPasteCountsAsEdit(t *testing.T) {
	m := newTestChatModel(false)
	m.messages = []session.Message{{Role: core.RoleUser, TextContent: "recalled"}}
	for _, msg := range []tea.Msg{tea.KeyPressMsg{Code: tea.KeyUp}, tea.PasteMsg{Content: "x"}, tea.KeyPressMsg{Code: tea.KeyBackspace}, tea.KeyPressMsg{Code: tea.KeyDown}} {
		_, _ = m.Update(msg)
	}
	if got := m.textarea.Value(); got != "recalled" {
		t.Fatalf("Down after editing recalled prompt: %q", got)
	}
}
