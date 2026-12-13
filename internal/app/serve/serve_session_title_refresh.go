package serve

import (
	"context"
	"net/http"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/autotitle"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// Unlike explicit refinement this is a conditional, automatic operation. It
// never clears a name or generates the initial title.
func (s *serveServer) handleSessionTitleRefresh(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", "title refresh requires owner access")
		return
	}
	if err := requireJSONContentType(r); err != nil {
		writeOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	req := autotitle.DefaultRequest()
	if err := decodeSmallJSON(w, r, &req); err != nil || !req.Valid() {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "expected response_id and optional lookback_hours (1–168), max_turns and min_new_turns (1–20)")
		return
	}
	if s.cfgRef == nil || !s.cfgRef.Serve.AutoTitle || s.ensureResponseRuns().activeRunID(id) != "" {
		writeJSON(w, http.StatusOK, map[string]bool{"updated": false})
		return
	}
	provider := func(sess *session.Session) (core.Provider, error) {
		return s.autoTitleProvider(sess, appruntime.ResolveSessionProviderKey(s.cfgRef, sess))
	}
	updated, err := s.autoTitles.Refresh(r.Context(), s.store, id, req, provider, s.lockSessionInputMetadata)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "could not refresh session title")
		return
	}
	if updated {
		// A tab closing after commit must not leave runtime metadata stale.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		latest, _ := s.store.Get(ctx, id)
		s.publishGeneratedTitle(id, latest)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"updated": updated})
}
