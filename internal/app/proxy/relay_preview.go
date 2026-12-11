package proxy

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
)

func (s *Service) relayPreviewAPI(w http.ResponseWriter, r *http.Request, path string) bool {
	provider, ok := strings.CutPrefix(path, "providers/")
	if !ok || !strings.HasSuffix(provider, "/preview") {
		return false
	}
	provider = strings.TrimSuffix(provider, "/preview")
	if !slug.MatchString(provider) {
		fail(w, 404, "Relay provider not found")
	} else if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, 405, "Method not allowed")
	} else {
		s.previewRelay(w, r, provider)
	}
	return true
}

func (s *Service) previewRelay(w http.ResponseWriter, r *http.Request, provider string) {
	var in struct {
		ClientID string `json:"client_id"`
		Method   string `json:"method"`
		Path     string `json:"path"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	u, valid := forwardhttp.PreviewURL(in.Method, in.Path)
	if !valid || !slug.MatchString(in.ClientID) {
		fail(w, 400, "Enter a client ID, valid HTTP method and a slash-rooted path relative to the relay mount")
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ar := range s.snap.routes {
		if ar.relay && ar.Provider == provider {
			s.replyRelayPreview(w, r, ar, in.ClientID, in.Method, u)
			return
		}
	}
	fail(w, 404, "Relay provider not found")
}

func (s *Service) replyRelayPreview(w http.ResponseWriter, r *http.Request, ar activeRoute, client, method string, u *url.URL) {
	var raw sql.NullString
	var revoked bool
	err := s.store.db.QueryRowContext(r.Context(), `SELECT c.revoked,g.client_values FROM callers c
		LEFT JOIN grants g ON g.caller=c.id AND g.route=? AND g.authority=? WHERE c.id=?`, ar.Name, ar.authority, client).Scan(&revoked, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 404, "Client not found")
		return
	}
	if err != nil {
		fail(w, 503, "Could not read client approval")
		return
	}
	values, granted := grantscope.DecodeValues(ar.ClientValues, raw.String)
	mask := func(v string) string { return s.redactPath(url.PathEscape(v), "", s.snap) }
	out := ar.relayHeaders().Preview(ar.target, u, method, ar.Allow, ar.SetHeaders, values, ar.Enabled, granted, revoked, mask)
	jsonReply(w, 200, out)
}
