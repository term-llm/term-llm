package modelcatalog

import (
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// Rows applies discovery policy and formats the Web model list response.
func Rows(cfg *config.Config, provider string, models []core.ModelInfo) []map[string]any {
	models = llm.DiscoveryModelCatalog(cfg, provider, models)

	showNames := llm.ProviderSpec(cfg, provider).ShowListedModelNames
	items := make([]map[string]any, 0, len(models))
	for _, m := range models {
		id := m.ID
		item := map[string]any{
			"id":      m.ID,
			"object":  "model",
			"created": m.Created,
			"owned_by": func() string {
				if m.OwnedBy != "" {
					return m.OwnedBy
				}
				return "term-llm"
			}(),
		}
		if showNames && m.DisplayName != "" {
			item["display_name"] = m.DisplayName
		}
		if m.OtherVersion {
			item["other_version"] = true
		}
		if m.UnavailableReason != "" {
			item["unavailable_reason"] = m.UnavailableReason
		}
		if modelConfig, ok := config.ModelConfigForProviderModel(cfg, provider, m.ID); ok {
			if alias := strings.TrimSpace(modelConfig.Alias); alias != "" {
				item["display_name"] = alias
			}
		}
		if m.InputLimit > 0 {
			item["input_limit"] = m.InputLimit
		}
		if m.InputPrice > 0 || m.OutputPrice > 0 {
			item["input_price"] = m.InputPrice
			item["output_price"] = m.OutputPrice
		}
		if len(m.InputModalities) > 0 {
			item["input_modalities"] = m.InputModalities
		}
		if llm.SupportsNativeAudioInputForConfig(cfg, provider, id) &&
			(len(m.InputModalities) == 0 || slices.Contains(m.InputModalities, "audio")) {
			item["voice_handover"] = true
		}
		if m.PersistentBudgetSeconds > 0 {
			item["persistent_budget_seconds"] = m.PersistentBudgetSeconds
		}
		if len(m.ReasoningEfforts) > 0 {
			item["reasoning_efforts"] = m.ReasoningEfforts
		}
		if m.DefaultReasoningEffort != "" {
			item["default_reasoning_effort"] = m.DefaultReasoningEffort
		}
		item["alias"] = llm.IsMovingModelAlias(cfg, provider, id)
		if len(m.ServiceTiers) > 0 {
			item["service_tiers"] = append([]core.ModelServiceTier(nil), m.ServiceTiers...)
		}
		if len(m.AdditionalSpeedTiers) > 0 {
			item["additional_speed_tiers"] = append([]string(nil), m.AdditionalSpeedTiers...)
		}
		reasoningModes := m.ReasoningModes
		if len(reasoningModes) == 0 && llm.SupportsReasoningMode(provider, id) {
			reasoningModes = []string{"standard", "pro"}
		}
		if len(reasoningModes) > 0 {
			item["reasoning_modes"] = reasoningModes
		}
		items = append(items, item)
	}
	return items
}
