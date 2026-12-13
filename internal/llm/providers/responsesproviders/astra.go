package responsesproviders

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
)

// Astra63 is shared by the two Responses adapters. Their capabilities and
// limits differ; the public API catalog is not an OAuth entitlement.
const Astra63 = "gpt-6.3-astra"

// OpenAIAstra63 describes the public Responses API, not the Codex catalog.
// See https://developers.openai.com/api/docs/models/gpt-6.3-astra.
func OpenAIAstra63() ModelInfo {
	return ModelInfo{
		ID: Astra63, InputLimit: 922_000, OutputLimit: 128_000,
		InputModalities:         []string{"text", "image", "audio"},
		ReasoningModes:          []string{"persistent"},
		PersistentBudgetSeconds: 86400,
		ReasoningEfforts:        []string{"low", "medium", "high", "xhigh", "max"},
	}
}

func (cache *chatGPTModelsCache) normalize() {
	for i := range cache.Models {
		info := &cache.Models[i]
		if slices.Contains(info.ReasoningEfforts, "persistent") {
			// A pre-mode cache lost the modalities and budget. Keep the IDs
			// for offline discovery but refresh before admitting either feature.
			cache.FetchedAt = time.Time{}
		}
		if len(info.ReasoningEfforts) != 0 {
			info.ReasoningEfforts = chatGPTWireReasoningEfforts(info.ReasoningEfforts)
		}
		info.DefaultReasoningEffort = chatGPTWireReasoningEffort(info.DefaultReasoningEffort)
	}
}

// Keep only the current grant, scoped to the provider, account and root turn.
// No helper, replayed message or new invocation can extend an old grant.
type chatGPTPersistentGrant struct {
	turn    *core.PersistentTurn
	account string
	audio   bool
}

func (p *ChatGPTProvider) astraInputs(ctx context.Context, req Request, model string) (bool, error) {
	if model != Astra63 {
		if req.Persistent != nil {
			return false, fmt.Errorf("persistent reasoning requires %s on ChatGPT", Astra63)
		}
		return false, nil
	}
	media := responses.NeedsMediaCapabilities(req.Messages)
	if req.Persistent == nil && !media {
		return false, nil
	}
	if req.Persistent != nil && p.persistentGrant != nil {
		if grant := p.persistentGrant.Load(); grant != nil && grant.turn == req.Persistent && grant.account == p.creds.AccountID {
			return media && grant.audio, nil
		}
	}
	info, fresh := p.astraAccountFacts(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	audio := slices.Contains(info.InputModalities, "audio")
	if req.Persistent != nil {
		if !fresh {
			return false, fmt.Errorf("could not verify Persistent support: refresh the ChatGPT model catalog")
		}
		if info.PersistentBudgetSeconds < 86400 || !slices.Contains(info.ReasoningModes, "persistent") {
			return false, fmt.Errorf("persistent reasoning is not advertised for ChatGPT model %q on this route", model)
		}
		if p.persistentGrant != nil {
			p.persistentGrant.Store(&chatGPTPersistentGrant{turn: req.Persistent, account: p.creds.AccountID, audio: audio})
		}
	}
	if !fresh && !audio {
		return false, fmt.Errorf("could not verify audio support: refresh the ChatGPT model catalog")
	}
	return media && audio, nil
}

// On a refresh failure only previously advertised modalities from this exact
// account can be reused. Never treat the bundled catalog as an entitlement.
func (p *ChatGPTProvider) astraAccountFacts(ctx context.Context) (ModelInfo, bool) {
	catalog, fresh, _ := p.chatGPTModelFacts(ctx)
	if !fresh {
		if p.delegated() {
			catalog = p.cachedDelegatedModelFacts()
		} else {
			catalog = p.cachedDirectModelFacts()
		}
	}
	for _, info := range catalog {
		if info.ID == Astra63 {
			return info, fresh
		}
	}
	return ModelInfo{}, fresh
}
