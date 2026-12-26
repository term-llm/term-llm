package chat

import (
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

func (m *Model) handleComposerPopupKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if handled, cmd := m.handleMentionPopupKey(msg); handled {
		return m, cmd, true
	}
	if m.emojiPopupVisible() {
		action := msg.String()
		if key.Matches(msg, m.keyMap.Send) {
			action = "enter"
		}
		handled, offset, err := m.emojiPopup.HandleKey(&m.textarea, action, pickerStep(msg))
		if err != nil {
			updated, cmd := m.showFooterWarning(err.Error())
			return updated, cmd, true
		}
		if offset >= 0 {
			m.updateTextareaHeight()
			m.moveTextareaCursorToByteOffset(offset)
			m.resetPromptHistoryIfEdited()
			m.selection = Selection{}
		}
		if handled {
			return m, nil, true
		}
	}
	if m.completions.IsVisible() {
		return m.handleCompletionKey(msg)
	}
	return m, nil, false
}

func (m *Model) handleCompletionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if step := pickerStep(msg); step != 0 {
		m.completions.moveCursor(step)
		return m, nil, true
	}
	switch {
	case key.Matches(msg, key.NewBinding(key.WithKeys("enter"))):
		// Enter executes the selected command; a partly typed skill that takes
		// arguments is completed first so they can be added.
		selected := m.completions.Selected()
		if selected != nil {
			// Capture typed input before clearing. Worktree and undo/redo commands
			// manage their own composer so failed commands remain editable.
			input := m.textarea.Value()
			if completesBeforeRunning(*selected, input) {
				m.setTextareaValue("/" + selected.Name + " ")
				m.updateCompletions()
				return m, nil, true
			}
			m.completions.Hide()
			clearBeforeExecute := selected.Kind != SlashEntrySkill && !strings.HasPrefix(selected.Name, "worktree") &&
				selected.Name != "undo" && selected.Name != "redo"
			if clearBeforeExecute {
				m.setTextareaValue("")
			}

			// Multi-word completion items (e.g., "handover @developer",
			// "mcp start server") already contain the selected arg.
			// Preserve any typed suffix beyond what the completion covers.
			if strings.Contains(selected.Name, " ") {
				// Count words in selected name to find where extra args start
				selectedParts := strings.Fields(selected.Name)
				inputParts := strings.Fields(strings.TrimPrefix(input, "/"))
				// If user typed more words than the selection, keep the extra
				if len(inputParts) > len(selectedParts) {
					extra := strings.Join(inputParts[len(selectedParts):], " ")
					updated, cmd := m.ExecuteCommand("/" + selected.Name + " " + extra)
					return updated, cmd, true
				}
				updated, cmd := m.ExecuteCommand("/" + selected.Name)
				return updated, cmd, true
			}
			// Single-word command: extract any args the user typed
			args := ""
			if idx := strings.Index(input, " "); idx != -1 {
				args = strings.TrimSpace(input[idx+1:])
			}
			if args != "" {
				updated, cmd := m.ExecuteCommand("/" + selected.Name + " " + args)
				return updated, cmd, true
			}
			updated, cmd := m.ExecuteCommand("/" + selected.Name)
			return updated, cmd, true
		}
		return m, nil, true
	case key.Matches(msg, key.NewBinding(key.WithKeys("tab"))):
		// Tab completes but doesn't execute (for adding args)
		selected := m.completions.Selected()
		if selected != nil {
			m.setTextareaValue("/" + selected.Name + " ")
			// Re-run completions — commands like /handover may show
			// argument completions (e.g., agent names) at this point
			m.updateCompletions()
			if !m.completions.IsVisible() {
				m.completions.Hide()
			}
		}
		return m, nil, true
	case key.Matches(msg, key.NewBinding(key.WithKeys("esc"))):
		m.completions.Hide()
		return m, nil, true
	}
	// Typing and deletion edit the composer at the cursor; the composer key
	// handlers then refresh or hide the popup for the new text.
	return m, nil, false
}

// completesBeforeRunning reports whether Enter should only insert a selected
// skill that takes arguments: a partially typed name has had no chance to
// receive them. An exactly typed name, or one followed by arguments, runs.
func completesBeforeRunning(selected Command, input string) bool {
	if selected.Kind != SlashEntrySkill || strings.TrimSpace(selected.ArgumentHint) == "" {
		return false
	}
	typed := strings.Fields(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(input), "/")))
	return len(typed) <= len(strings.Fields(selected.Name)) && strings.Join(typed, " ") != selected.Name
}
