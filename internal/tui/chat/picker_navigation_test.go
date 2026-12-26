package chat

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestSlashEnterActivatesVisibleEleventhRow(t *testing.T) {
	m := newTestChatModel(false)
	m.setTextareaValue("/")
	items := make([]Command, 10)
	for i := range items {
		items[i].Name = "model"
	}
	m.completions.SetItems(append(items, Command{Name: "help"}))
	for range 10 {
		_, _ = m.handleKeyMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if view := ui.StripANSI(m.completions.View()); !strings.Contains(view, "❯ /help") {
		t.Fatalf("eleventh command is not highlighted:\n%s", view)
	}
	_, _ = m.handleKeyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.dialog.Type() != DialogContent || m.completions.IsVisible() {
		t.Fatal("Enter did not open /help")
	}
}

func TestModelPickerKeysPreserveComposerAttachments(t *testing.T) {
	openPicker := func(m *Model) {
		m.dialog.ShowModelPicker("mock:first", []ProviderInfo{{Name: "mock", Models: []string{"first", "second"}}}, nil)
	}
	t.Run("filter editing", func(t *testing.T) {
		m := newTestChatModel(false)
		m.images = []ImageAttachment{{MediaType: "image/png", Data: []byte("attached image")}}
		openPicker(m)

		_, _ = m.Update(tea.PasteMsg{Content: "first"})
		_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})

		if got := m.dialog.Query(); got != "firs" || len(m.images) != 1 || m.selectedImage != -1 {
			t.Fatalf("after picker Backspace: query = %q, images = %d, selected image = %d; want firs, 1, -1", got, len(m.images), m.selectedImage)
		}
	})
	t.Run("clipboard shortcut", func(t *testing.T) {
		m := newTestChatModel(false)
		m.setTextareaValue("draft")
		openPicker(m)

		original := readClipboardImage
		readClipboardImage = func() ([]byte, error) { return []byte("\x89PNG\r\n\x1a\n"), nil }
		t.Cleanup(func() { readClipboardImage = original })

		_, _ = m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
		_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
		if got := m.textarea.Value(); got != "draft" || len(m.images) != 0 || m.dialog.IsOpen() {
			t.Fatalf("after picker dismissal: draft = %q, images = %d, picker open = %t; want draft, 0, false", got, len(m.images), m.dialog.IsOpen())
		}
	})
}

func TestModelPickerCtrlNavigation(t *testing.T) {
	m := newTestChatModel(false)
	m.dialog.ShowModelPicker("mock:first", []ProviderInfo{{Name: "mock", Models: []string{"first", "second"}}}, nil)
	for _, tt := range []struct {
		key  rune
		want string
	}{{'n', "mock:second"}, {'p', "mock:first"}} {
		_, _ = m.handleKeyMsg(tea.KeyPressMsg{Code: tt.key, Mod: tea.ModCtrl})
		if selected := m.dialog.Selected(); selected == nil || selected.ID != tt.want {
			t.Fatalf("Ctrl+%c selected %#v, want %s", tt.key, selected, tt.want)
		}
	}
}
