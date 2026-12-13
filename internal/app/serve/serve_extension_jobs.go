package serve

import (
	"context"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/linkeddevices"
)

// Keep the owner-wide inspector separate from conversation-scoped Activity.
func (s *serveServer) handleOwnerJobs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", "jobs require owner access")
		return
	}
	s.jobsHTTP().Inspect(w, r, s.inspectorSessionID)
}

func (s *serveServer) inspectorSessionID(ctx context.Context, id string) string {
	if s.store == nil || id == "" || id != strings.TrimSpace(id) || !utf8.ValidString(id) ||
		id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return ""
	}
	// Native selection treats positive numeric selectors as session numbers.
	// Never turn a stored string ID into a link to a different conversation.
	if resolved, err := s.resolveSessionPathID(ctx, id); err != nil || resolved != id {
		return ""
	}
	if stored, err := s.store.Get(ctx, id); err == nil && stored != nil && stored.ID == id {
		return id
	}
	return ""
}
