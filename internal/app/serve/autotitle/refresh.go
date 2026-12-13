package autotitle

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/sessiontitle"
)

// JSON.stringify turns NaN and Infinity into null. Reject an explicit null
// rather than silently dropping a caller's time bound.
type positiveInt int

func (v *positiveInt) UnmarshalJSON(raw []byte) error {
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 1 {
		return errors.New("expected a positive integer")
	}
	*v = positiveInt(n)
	return nil
}

type Request struct {
	ResponseID    string      `json:"response_id"`
	Agent         string      `json:"agent"`
	ProjectID     string      `json:"project_id"`
	LookbackHours positiveInt `json:"lookback_hours"`
	MaxTurns      positiveInt `json:"max_turns"`
	MinNewTurns   positiveInt `json:"min_new_turns"`
}

func DefaultRequest() Request {
	return Request{MaxTurns: 2, MinNewTurns: 2}
}

func (r Request) Valid() bool {
	return strings.TrimSpace(r.ResponseID) != "" && r.LookbackHours <= 168 &&
		r.MaxTurns >= 1 && r.MaxTurns <= 20 && r.MinNewTurns >= 1 && r.MinNewTurns <= 20
}

// No read/modify/Update fallback for stores without a conditional title write.
type refreshStore interface {
	TitleRefreshMessages(context.Context, *session.Session, string, int) ([]session.Message, error)
	RefreshGeneratedTitle(context.Context, *session.Session, string, string, string, int) (bool, error)
}

// Refresh never holds the session operation lock during provider work.
func (g *Group) Refresh(parent context.Context, store session.Store, id string, req Request,
	provider func(*session.Session) (core.Provider, error), lock func(string) (func(), error),
) (bool, error) {
	if logger, ok := store.(*session.LoggingStore); ok {
		store = logger.Store
	}
	titles, ok := store.(refreshStore)
	if !ok || !req.Valid() {
		return false, nil
	}
	ctx, done := g.begin(parent, id, req.ResponseID)
	if done == nil {
		return false, nil
	}
	defer done()
	sess, err := store.Get(ctx, id)
	if err != nil || sess == nil || sess.Name != "" || sess.TitleSource != session.TitleSourceGenerated ||
		strings.TrimSpace(sess.GeneratedShortTitle) == "" || sess.Agent != req.Agent || sess.ProjectID != req.ProjectID {
		return false, err
	}
	window := appruntime.TitleWindow{
		MaxTurns: int(req.MaxTurns), MinNewTurns: int(req.MinNewTurns),
		Lookback: time.Duration(req.LookbackHours) * time.Hour,
	}
	rows, err := titles.TitleRefreshMessages(ctx, sess, req.ResponseID, window.ScanLimit())
	if err != nil {
		return false, err
	}
	excerpt := window.Select(rows, sess.TitleBasisMsgSeq, time.Now())
	if len(excerpt) == 0 {
		return false, nil
	}
	basis := excerpt[len(excerpt)-1].Sequence
	release := g.Acquire(ctx, id, basis, req.ResponseID)
	if release == nil {
		return false, nil
	}
	defer release()
	model, err := provider(sess)
	if err != nil || model == nil {
		return false, err
	}
	candidate, err := sessiontitle.GenerateRecent(ctx, model, excerpt)
	if errors.Is(err, sessiontitle.ErrRejected) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	unlock, err := lock(id)
	if err != nil {
		return false, nil
	}
	defer unlock()
	return titles.RefreshGeneratedTitle(ctx, sess, req.ResponseID, candidate.ShortTitle, candidate.LongTitle, basis)
}
