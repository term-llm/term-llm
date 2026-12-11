package proxy

import (
	"context"
	"net/http"
	"net/url"

	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
)

type requestPage = requesthistory.Page

func (s *store) recordsPage(ctx context.Context, q url.Values, page, size int64) (requestPage, error) {
	return requesthistory.ReadPage(ctx, s.db, q, page, size)
}

func (s *Service) numberedRequests(w http.ResponseWriter, r *http.Request, q url.Values) {
	page, size, err := requesthistory.ParsePage(q)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	result, err := s.store.recordsPage(r.Context(), q, page, size)
	if err != nil {
		fail(w, 400, "Could not read requests: check filters or store readiness")
		return
	}
	s.requestOutcomes(result.Requests)
	jsonReply(w, 200, struct {
		requestPage
		Requests []requestView `json:"requests"`
	}{result, requestViews(result.Requests)})
}
