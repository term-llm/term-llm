package modelswap

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

// Runtime is the immutable provider selection published by a running session.
// Model is the provider's default, which can include an effort suffix.
type Runtime struct {
	Provider   core.Provider
	Key, Model string
}

func (r Runtime) DisplayName(fallback string) string {
	if r.Provider != nil {
		if name := strings.TrimSpace(r.Provider.Name()); name != "" {
			return name
		}
	}
	return fallback
}

// SessionModel preserves an empty provider-managed default on new sessions.
func (r Runtime) SessionModel() string {
	if model := strings.TrimSpace(r.Model); model != "" || r.Provider != nil && r.Provider.Capabilities().ManagesOwnContext {
		return model
	}
	return "unknown"
}

// ParentModel resolves the effective provider/model identity from a runtime's
// selection, active turn model, and idle session metadata.
func (r Runtime) ParentModel(activeModel, metaProvider, metaModel string, hasHandover bool) runpkg.ParentModel {
	provider, model := strings.TrimSpace(r.Key), strings.TrimSpace(r.Model)
	if active := strings.TrimSpace(activeModel); active != "" {
		model = active
	} else if !hasHandover {
		model = cmp.Or(strings.TrimSpace(metaModel), model)
		provider = cmp.Or(provider, strings.TrimSpace(metaProvider))
	}
	return runpkg.ParentModel{Provider: provider, Model: model}
}

// RuntimeMarker applies the same model and effort split to the live and
// durable views of a web handover. Other hosts retain CLI-style model names.
func RuntimeMarker(marker core.ModelSwapMarker) core.ModelSwapMarker {
	if marker.Refusal != nil {
		marker.FromModel, marker.FromEffort = wire.NormalizeProviderModelEffort(marker.FromProvider, marker.FromModel, marker.FromEffort)
		marker.ToModel, marker.ToEffort = wire.NormalizeProviderModelEffort(marker.ToProvider, marker.ToModel, marker.ToEffort)
	}
	return marker
}

// SessionChange returns the metadata to save with the runtime boundary. A
// request-only effort change must not overwrite an unrelated session default.
func SessionChange(sess *session.Session, change engine.RuntimeSwitch, marker core.ModelSwapMarker) *session.Session {
	if sess == nil {
		return nil
	}
	if change.Refusal != nil {
		session.ApplyRefusalHandover(sess, change)
	} else {
		model, effort := wire.NormalizeProviderModelEffort(marker.FromProvider, sess.Model, sess.ReasoningEffort)
		if from, prev := wire.NormalizeProviderModelEffort(marker.FromProvider, marker.FromModel, marker.FromEffort); model != from || effort != prev {
			return nil
		}
	}
	sess.Model, sess.ReasoningEffort = wire.NormalizeProviderModelEffort(marker.ToProvider, marker.ToModel, marker.ToEffort)
	return sess
}

// RuntimeCommit prepares the metadata for an ordered in-run boundary. An
// ordinary effort change can wait for a manual switch to settle. A refusal
// commits before dispatch, so it must also settle the enclosing marker and
// open its staged context in the very same transcript transaction.
func (s *Switch) RuntimeCommit(ctx context.Context, store session.Store, id string, change engine.RuntimeSwitch, marker core.ModelSwapMarker) (*session.SwitchCommit, error) {
	pending := s != nil && !s.Committed()
	if pending && change.Refusal == nil {
		return nil, nil
	}
	sess, err := store.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load session for model switch: %w", err)
	}
	if sess == nil && change.Refusal != nil {
		return nil, session.ErrNotFound
	}
	sess = SessionChange(sess, change, marker)
	if sess == nil {
		return nil, nil
	}
	if !pending {
		return &session.SwitchCommit{Session: sess, WithContextEstimate: change.Refusal != nil, ModelOnly: true}, nil
	}
	outer := s.Marker()
	rows, at, err := findMarker(ctx, store, id, outer.BoundaryID)
	if err != nil {
		return nil, fmt.Errorf("find opening model switch: %w", err)
	}
	commit, err := s.commit(sess, true, rows, at)
	if err != nil {
		return nil, err
	}
	outer.Status, outer.Strategy, outer.DisplayText = core.ModelSwapSucceeded, cmp.Or(outer.Strategy, "naive"), ""
	commit.ModelOnly = true
	commit.Opening = session.NewMessage(id, core.ModelSwapEventMessage(outer), rows[at].Sequence)
	commit.Opening.ID = rows[at].ID
	return commit, nil
}

// Committed reports whether a nested handover has already put this switch
// into effect. A later stop or error cannot undo a dispatched handover.
func (s *Switch) Committed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.marker.Status == core.ModelSwapSucceeded
}
