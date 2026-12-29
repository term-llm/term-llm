package responsesproviders

import "github.com/term-llm/term-llm/internal/llm/core"

func modelIDs(models []core.ModelInfo) []string {
	var ids []string
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}
