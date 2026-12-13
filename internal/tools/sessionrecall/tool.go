// Package sessionrecall provides the two turn-bound session recall tools.
package sessionrecall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/recall"
)

type recallKey struct{}
type recallBinding struct {
	store  recall.Store
	access recall.Access
}

// Bind binds one turn, not the engine or the registry. An
// unsupported store shadows any binding inherited from an enclosing runner.
func Bind(ctx context.Context, store any, sessionID, historyAgent string) context.Context {
	reader, _ := store.(recall.Store)
	return context.WithValue(ctx, recallKey{}, recallBinding{reader, recall.Access{SessionID: sessionID, HistoryAgent: historyAgent}})
}

func recallFor(ctx context.Context, id string) (recallBinding, bool) {
	b, ok := ctx.Value(recallKey{}).(recallBinding)
	return b, ok && b.store != nil && id != "" && id == b.access.SessionID
}

type Tool struct{ name string }

func New(name string) *Tool { return &Tool{name: name} }

func (t *Tool) ToolOrigin() core.ToolOrigin {
	return core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: t.name}
}

func (*Tool) CodeModeExposure() core.CodeModeExposure {
	return core.CodeModeExposure{Allowed: true}
}

func (t *Tool) Spec() core.ToolSpec {
	return t.schema(recall.Capabilities{Current: true, History: true})
}

// RecallSpec is requested again on each continuation, including immediately
// after the compaction callback commits the first live boundary.
func (t *Tool) RecallSpec(ctx context.Context, id string) (core.ToolSpec, bool) {
	if b, ok := recallFor(ctx, id); ok {
		if c, err := b.store.RecallCapabilities(ctx, b.access); err == nil && (c.Current || c.History) {
			return t.schema(c), true
		}
	}
	return core.ToolSpec{}, false
}

func (t *Tool) Preview(json.RawMessage) string {
	if t.name == recall.Search {
		return "Search saved conversation text"
	}
	return "Read saved conversation"
}

func (t *Tool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	b, ok := recallFor(ctx, core.SessionIDFromContext(ctx))
	if !ok {
		return core.ToolOutput{}, errors.New("session recall is not bound to this turn")
	}
	limit := core.RecallOutputLimit(ctx)
	reply := func(data string) (core.ToolOutput, error) {
		if limit > 0 && len(data) > limit {
			data = recall.BudgetError
		}
		return core.ToolOutput{Content: data, PreserveJSON: true}, nil
	}
	req, hint := t.parse(args)
	if hint != "" {
		data, _ := json.Marshal(map[string]string{"error": "invalid_args", "hint": hint})
		return reply(string(data))
	}
	req.MaxBytes = limit
	data, err := b.store.Recall(ctx, b.access, req)
	if err != nil {
		if ctx.Err() != nil {
			return core.ToolOutput{}, ctx.Err()
		}
		return reply(`{"error":"unavailable","hint":"Cannot read this conversation."}`)
	}
	return reply(string(data))
}

func (t *Tool) parse(args json.RawMessage) (recall.Request, string) {
	req := recall.Request{Tool: t.name}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return req, "Send an object."
	}
	if fields["cursor"] != nil && len(fields) != 1 {
		return req, "Send cursor alone."
	}
	allowed := map[string]*string{"session_id": &req.SessionID, "cursor": &req.Cursor}
	if t.name == recall.Search {
		allowed["query"], allowed["scope"], allowed["role"] = &req.Query, &req.Scope, &req.Role
	} else {
		allowed["at"], allowed["view"] = &req.At, &req.View
	}
	for k, v := range fields {
		if k == "limit" {
			if json.Unmarshal(v, &req.Limit) != nil || req.Limit < 1 {
				return req, "Use a positive integer limit."
			}
			continue
		}
		p := allowed[k]
		if p == nil || json.Unmarshal(v, p) != nil || strings.TrimSpace(*p) == "" {
			return req, "Use only listed fields and omit unused parameters."
		}
	}
	return req, ""
}
