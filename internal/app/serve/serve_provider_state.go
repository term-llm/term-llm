package serve

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/branchtree"
)

type branchTipChecker interface {
	IsBranchParentAtForkTip(ctx context.Context, childSessionID string) (bool, error)
}

func (rt *serveRuntime) restoreProviderState(ctx context.Context, sessionID string) {
	if rt == nil || rt.store == nil || rt.provider == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	importer, ok := rt.provider.(core.ProviderStateImporter)
	if !ok {
		return
	}
	stateStore, ok := rt.store.(session.ProviderStateStore)
	if !ok {
		return
	}
	providerKey := rt.providerStateKey()
	if providerKey == "" {
		return
	}
	state, err := stateStore.LoadProviderState(ctx, sessionID, providerKey)
	if err != nil {
		log.Printf("[serve] load provider state failed for %s/%s: %v", sessionID, providerKey, err)
		return
	}
	if len(state) == 0 {
		return
	}
	deps := branchtree.TipForkValidationDeps{
		SessionRunActive:  rt.sessionRunActive,
		LoadProviderState: stateStore.LoadProviderState,
	}
	if checker, ok := rt.store.(branchTipChecker); ok {
		deps.ParentAtForkTip = checker.IsBranchParentAtForkTip
	}
	valid, purge, valErr := branchtree.ValidateInheritedForkProviderState(ctx, deps, sessionID, providerKey, state)
	if valErr != nil {
		log.Printf("[serve] validate inherited fork state failed for %s/%s: %v", sessionID, providerKey, valErr)
	}
	if !valid {
		if resetter, ok := rt.provider.(interface{ ResetConversation() }); ok {
			resetter.ResetConversation()
		}
		if purge {
			_ = stateStore.DeleteProviderState(ctx, sessionID, providerKey)
		}
		return
	}
	if err := importer.ImportProviderState(state); err != nil {
		log.Printf("[serve] import provider state failed for %s/%s: %v", sessionID, providerKey, err)
	}
}

func (rt *serveRuntime) persistProviderState(ctx context.Context, sessionID string) {
	// A tentative swap can share the source's provider key. Its checkpoint,
	// including any learned window, only belongs on disk after the swap commits.
	if rt == nil || rt.swapCandidate.Load() || rt.store == nil || rt.provider == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	stateStore, ok := rt.store.(session.ProviderStateStore)
	if !ok {
		return
	}
	providerKey := rt.providerStateKey()
	if providerKey == "" {
		return
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	exporter, ok := rt.provider.(core.ProviderStateExporter)
	if !ok {
		if err := stateStore.DeleteProviderState(dbCtx, sessionID, providerKey); err != nil {
			log.Printf("[serve] delete provider state failed for %s/%s: %v", sessionID, providerKey, err)
		}
		return
	}
	state, ok := exporter.ExportProviderState()
	if !ok || len(state) == 0 {
		if err := stateStore.DeleteProviderState(dbCtx, sessionID, providerKey); err != nil {
			log.Printf("[serve] delete provider state failed for %s/%s: %v", sessionID, providerKey, err)
		}
		return
	}
	if err := stateStore.SaveProviderState(dbCtx, sessionID, providerKey, state); err != nil {
		log.Printf("[serve] save provider state failed for %s/%s: %v", sessionID, providerKey, err)
	}
}
