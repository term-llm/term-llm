package chat

import (
	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// ProviderInfo holds provider and model information
type ProviderInfo = llm.ProviderInfo

// providerHasLocalCredentials detects local login state for built-ins; tests
// replace it to avoid depending on the developer's machine.
var providerHasLocalCredentials func(string) bool

// GetAvailableProviders returns the same configured providers as the web picker.
func GetAvailableProviders(cfg *config.Config) []ProviderInfo {
	return llm.AvailableProviders(cfg, llm.LocalCredentialsCheck(cfg, providerHasLocalCredentials))
}

func cachedOAuthPickerModels(cfg *config.Config, provider string) ([]core.ModelInfo, bool, error) {
	if models, fresh, delegated := llm.DelegatedModelCatalog(cfg, provider); delegated {
		return models, fresh, nil
	}
	return responsesproviders.CachedChatGPTModels()
}

type geminiPickerRefreshedMsg struct {
	recent     []string
	generation uint64
}

func (m *Model) openModelPicker() tea.Cmd {
	m.dialog.pickerGeneration++
	history, _ := config.LoadModelHistory()
	recent := config.ModelHistoryOrder(history)
	m.dialog.ShowModelPicker(m.providerKey+":"+m.modelName, GetAvailableProviders(m.config), recent)
	refresh := llm.GeminiPickerRefresh(m.config)
	if refresh == nil {
		return nil
	}
	msg := geminiPickerRefreshedMsg{recent: recent, generation: m.dialog.pickerGeneration}
	parent := m.rootContext()
	return func() tea.Msg {
		refresh(parent)
		return msg
	}
}

func (m *Model) updateModelPicker(msg geminiPickerRefreshedMsg) {
	d := m.dialog
	if d.Type() != DialogModelPicker || msg.generation != d.pickerGeneration {
		return
	}
	query, selected := d.query, d.Selected()
	d.ShowModelPicker(m.providerKey+":"+m.modelName, GetAvailableProviders(m.config), msg.recent)
	d.SetQuery(query)
	for i, row := range d.filtered {
		if selected != nil && row.ID == selected.ID {
			d.cursor = i
			break
		}
	}
}
