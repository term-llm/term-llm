package engine

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const maxCodeRecallCalls = 16

type codeRecallAdmissionKey struct{}

type codeRecallAdmission struct {
	engine     *Engine
	run        *recallRun
	identities map[string]nestedIdentity
}

// Snapshot the scoped schemas before admission takes the session/engine locks.
// At admission the registry generation and live run must still match.
func (e *Engine) prepareCodeRecallAdmission(ctx context.Context, call core.ToolCall, tool core.Tool) context.Context {
	lifecycle, ok := tool.(core.CodeModeLifecycleTool)
	if call.Name != codemode.ExecToolName || nestedExecution(ctx) || !directRecallCaller(call) || !ok ||
		!lifecycle.IsCodeModeLifecycleTool() || !e.IsToolAllowed(call.Name) {
		return ctx
	}
	run := recallRunFrom(ctx)
	if !run.allows(ctx, recallBoth) {
		return ctx
	}
	admission := codeRecallAdmission{engine: e, run: run, identities: make(map[string]nestedIdentity, 2)}
	for _, name := range []string{core.SessionSearchToolName, core.SessionReadToolName} {
		if !run.allows(ctx, recallToolBit(name)) {
			continue
		}
		tool, generation, ok := e.tools.codeModeExecutionBinding(name)
		if !ok || !e.codeModeExposure(name, tool).Allowed {
			continue
		}
		if id, err := scopedCodeRecallIdentity(ctx, tool, run, name, generation); err == nil {
			admission.identities[name] = id
		}
	}
	if len(admission.identities) == 0 {
		return ctx
	}
	return context.WithValue(ctx, codeRecallAdmissionKey{}, admission)
}

func codeRecallAdmissionFrom(ctx context.Context, e *Engine, required string, background bool) *recallRun {
	admission, _ := ctx.Value(codeRecallAdmissionKey{}).(codeRecallAdmission)
	if !background || required != codemode.ExecToolName || admission.engine != e || admission.run != recallRunFrom(ctx) {
		return nil
	}
	return admission.run
}

func admittedCodeRecall(ctx context.Context, run *recallRun, name string, bit recallTools, generation uint64) (nestedIdentity, bool) {
	if !run.allows(ctx, bit) {
		return nestedIdentity{}, false
	}
	admission, _ := ctx.Value(codeRecallAdmissionKey{}).(codeRecallAdmission)
	id, ok := admission.identities[name]
	return id, ok && id.generation == generation
}

func scopedCodeRecallIdentity(ctx context.Context, tool core.Tool, run *recallRun, name string, generation uint64) (nestedIdentity, error) {
	spec, ok := scopedRecallSpec(ctx, tool, run.sessionID, name)
	if !ok {
		return nestedIdentity{}, &codemode.Error{Code: "permission_denied", Message: "session recall is outside the current scope"}
	}
	spec.AllowedCallers = nil
	spec, hash, err := codeSpecIdentity(tool, spec)
	return nestedIdentity{spec: spec, hash: hash, generation: generation}, err
}

func (c *nestedCell) liveCodeRecallIdentity(ctx context.Context, name string, bit recallTools, tool core.Tool, generation uint64, frozen nestedIdentity) (nestedIdentity, error) {
	if !c.recall.allows(ctx, bit) {
		return nestedIdentity{}, c.recallDenied()
	}
	id, err := scopedCodeRecallIdentity(ctx, tool, c.recall, name, generation)
	// The live lookup may have waited on the store across the end of the run.
	if !c.recall.allows(ctx, bit) {
		return nestedIdentity{}, c.recallDenied()
	}
	if err != nil {
		return nestedIdentity{}, err
	}
	if id.hash != frozen.hash || id.generation != frozen.generation {
		return nestedIdentity{}, &codemode.Error{Code: "schema_changed", Message: "session recall scope or binding changed; start a new cell"}
	}
	return id, nil
}

func (c *nestedCell) recallExpired() bool { return c.recall != nil && c.recall.ended.Load() }

func (c *nestedCell) recallDenied() *codemode.Error {
	if c.recallExpired() {
		return &codemode.Error{Code: recallExpiredCode, Message: "session recall run ended", Outcome: "not_dispatched"}
	}
	return &codemode.Error{Code: "permission_denied", Message: "session recall is outside the current run", Outcome: "not_dispatched"}
}

func (c *nestedCell) beginCodeRecall(ctx context.Context, name string) error {
	bit := recallToolBit(name)
	c.mu.Lock()
	if !c.recall.allows(ctx, bit) {
		c.mu.Unlock()
		return c.recallDenied()
	}
	if c.recallCalls >= maxCodeRecallCalls {
		c.mu.Unlock()
		return &codemode.Error{Code: "call_limit", Message: "16 session recall calls per cell", Outcome: "not_dispatched"}
	}
	c.recallCalls++
	// The expiry sweep checks taint under this same lock. Either it sees
	// this cell, or the ended flag prevents the call from marking taint.
	c.recallTainted.Store(true)
	c.mu.Unlock()
	if !c.recall.allows(ctx, bit) {
		return c.recallDenied()
	}
	return nil
}

// A private execution wrapper pins the admitted tool, rather than taking any
// client or authority adapter's substitute for a context-bound recall tool.
// Revalidate once more in the actual tool worker, just before touching recall.
type nestedCodeRecallTool struct {
	core.Tool
	cell *nestedCell
	name string
}

func (t nestedCodeRecallTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	if _, err := t.cell.identity(ctx, t.name); err != nil {
		return core.ToolOutput{}, &codemode.Error{Code: errorCode(err), Message: err.Error(), Outcome: "not_dispatched"}
	}
	if !t.cell.recall.allows(ctx, recallToolBit(t.name)) {
		return core.ToolOutput{}, t.cell.recallDenied()
	}
	output, err := t.Tool.Execute(ctx, args)
	if t.cell.recallExpired() {
		return core.ToolOutput{}, &codemode.Error{Code: recallExpiredCode, Message: "session recall run ended", Outcome: "completed"}
	}
	return output, err
}

func (c *nestedCell) recallDispatchFailure(err error, started bool) *codemode.Error {
	var denial *codemode.Error
	if errors.As(err, &denial) && (denial.Code == recallExpiredCode || denial.Outcome == "not_dispatched") {
		return denial
	}
	if c.recallExpired() {
		if !started {
			return c.recallDenied()
		}
		outcome := "completed"
		if err != nil {
			outcome = "outcome_unknown"
		}
		return &codemode.Error{Code: recallExpiredCode, Message: "session recall run ended", Outcome: outcome}
	}
	return nil
}

func (e *Engine) endRecallRun(run *recallRun) {
	if run != nil {
		run.ended.Store(true)
		if e.codeModeSessions != nil {
			e.codeModeSessions.expireRecall(run)
		}
	}
}
