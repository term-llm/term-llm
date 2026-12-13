package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

const recallCue = "Earlier messages are available. For exact requirements or corrections, use `session_read({view:\"prompts\"})`; for a known phrase, use `session_search` and read the match."

// recallSpecTool is implemented by host-bound recall tools. The returned schema
// reflects the current durable scope and must not be cached between requests.
type recallSpecTool interface {
	RecallSpec(ctx context.Context, sessionID string) (core.ToolSpec, bool)
}

type recallTools uint32

const (
	recallSearch recallTools = 1 << iota
	recallRead
	recallBoth = recallSearch | recallRead
)

func recallToolBit(name string) recallTools {
	switch name {
	case core.SessionSearchToolName:
		return recallSearch
	case core.SessionReadToolName:
		return recallRead
	default:
		return 0
	}
}

type recallRunKey struct{}

type recallRun struct {
	sessionID string
	requested recallTools
	offered   atomic.Uint32
	ended     atomic.Bool
}

func (r *recallRun) allows(ctx context.Context, bit recallTools) bool {
	return r != nil && !r.ended.Load() && ctx.Err() == nil && r == recallRunFrom(ctx) &&
		r.sessionID != "" && r.sessionID == core.SessionIDFromContext(ctx) &&
		r.requested&bit != 0 && recallTools(r.offered.Load())&bit != 0
}

func scopeRecallRun(ctx context.Context, req core.Request, caps core.Capabilities) context.Context {
	var requested recallTools
	for _, spec := range req.Tools {
		requested |= recallToolBit(spec.Name)
	}
	if requested == 0 && recallRunFrom(ctx) == nil {
		return ctx
	}
	// Shadow any parent admission; a separate run must earn its own scope.
	run := &recallRun{}
	if caps.ToolCalls && !req.Ephemeral {
		run.sessionID, run.requested = req.SessionID, requested
	}
	return context.WithValue(ctx, recallRunKey{}, run)
}

func recallRunFrom(ctx context.Context) *recallRun {
	run, _ := ctx.Value(recallRunKey{}).(*recallRun)
	return run
}

func withoutRecallAdmission(ctx context.Context) context.Context {
	if recallRunFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, recallRunKey{}, (*recallRun)(nil))
}

func (r *recallRun) resumePending(names []string) {
	if r == nil {
		return
	}
	var offered recallTools
	for _, name := range names {
		offered |= recallToolBit(name)
	}
	// The checkpoint only remembers visibility; current binding and policy
	// still have to authorize execution.
	r.offered.Store(uint32(offered & r.requested))
}

func offeredPendingRecall(ctx context.Context, pending []core.ToolCall, toolMap map[string]string) []string {
	r := recallRunFrom(ctx)
	if r == nil || len(pending) == 0 {
		return nil
	}
	offered := recallTools(r.offered.Load())
	var names []string
	for _, call := range pending {
		name := call.Name
		if mapped := toolMap[name]; mapped != "" {
			name = mapped
		}
		if bit := recallToolBit(name); offered&bit != 0 {
			names = append(names, name)
			offered &^= bit
		}
	}
	return names
}

func scopedRecallSpec(ctx context.Context, tool core.Tool, sessionID, name string) (core.ToolSpec, bool) {
	scoped, ok := tool.(recallSpecTool)
	if !ok || sessionID == "" || sessionID != core.SessionIDFromContext(ctx) {
		return core.ToolSpec{}, false
	}
	spec, ok := scoped.RecallSpec(ctx, sessionID)
	return spec, ok && spec.Name == name
}

// prepareRunProviderRequest projects recall only on a disposable provider
// request. The run retains its ordinary tool list (including placeholders) for
// planning, soft-compaction restoration, and checkpoint/resume.
func (e *Engine) prepareRunProviderRequest(ctx context.Context, req core.Request, run *recallRun, brief bool) core.Request {
	if run == nil && !req.EnableToolDiscovery && !brief {
		return e.prepareProviderRequest(req)
	}
	var offered recallTools
	var current bool
	req.Tools = projectRecallTools(req.Tools, func(name string, bit recallTools) (core.ToolSpec, bool) {
		if run == nil || run.ended.Load() || run.requested&bit == 0 || offered&bit != 0 || !e.IsToolAllowed(name) {
			return core.ToolSpec{}, false
		}
		tool, _ := e.tools.Get(name)
		spec, ok := scopedRecallSpec(ctx, tool, req.SessionID, name)
		if !ok {
			return core.ToolSpec{}, false
		}
		spec.AllowedCallers = nil // Never expose recall to provider-native programmatic calling.
		offered |= bit
		current = current || (bit == recallRead && recallReadHasToolsView(spec))
		return spec, true
	})
	// A brief shares the scoped tool prefix for caching, never authority.
	// In particular an inline hard brief must not un-offer a pending call.
	if run != nil && !brief {
		run.offered.Store(uint32(offered))
	}
	req = sanitizeRecallChoices(req, offered)
	cue := current && offered == recallBoth && req.ToolChoice.Mode != core.ToolChoiceNone
	if brief {
		return e.prepareRecallBrief(req, cue)
	}
	return e.prepareProviderRequestWithContext(req, cue)
}

// projectRecallTools preserves ordinary tools and order without mutating the
// original list or allocating unless a recall placeholder is present.
func projectRecallTools(specs []core.ToolSpec, project func(string, recallTools) (core.ToolSpec, bool)) []core.ToolSpec {
	var out []core.ToolSpec
	for i, spec := range specs {
		bit := recallToolBit(spec.Name)
		if bit == 0 && out == nil {
			continue
		}
		if out == nil {
			out = append(make([]core.ToolSpec, 0, len(specs)), specs[:i]...)
		}
		if bit == 0 {
			out = append(out, spec)
		} else if project != nil {
			if scoped, ok := project(spec.Name, bit); ok {
				out = append(out, scoped)
			}
		}
	}
	if out == nil {
		return specs
	}
	return out
}

func recallReadHasToolsView(spec core.ToolSpec) bool {
	properties, _ := spec.Schema["properties"].(map[string]any)
	view, _ := properties["view"].(map[string]any)
	switch values := view["enum"].(type) {
	case []string:
		return slices.Contains(values, "tools")
	case []any:
		return slices.Contains(values, any("tools"))
	}
	return false
}

func sanitizeRecallChoices(req core.Request, offered recallTools) core.Request {
	if unavailableRecallChoice(req.ToolChoice, offered) {
		req.ToolChoice = core.ToolChoice{Mode: core.ToolChoiceAuto}
	}
	if req.LastTurnToolChoice != nil && unavailableRecallChoice(*req.LastTurnToolChoice, offered) {
		req.LastTurnToolChoice = nil
	}
	clearEmptyToolChoice(&req)
	req.Responses = directOnlyRecallOptions(req.Responses)
	return req
}

func unavailableRecallChoice(choice core.ToolChoice, offered recallTools) bool {
	bit := recallToolBit(choice.Name)
	return choice.Mode == core.ToolChoiceName && bit != 0 && offered&bit == 0
}

func directOnlyRecallOptions(options *core.ResponsesOptions) *core.ResponsesOptions {
	if options == nil {
		return nil
	}
	isRecall := func(name string) bool { return recallToolBit(strings.TrimSpace(name)) != 0 }
	names := options.ProgrammaticToolCalling.Tools
	if !slices.ContainsFunc(names, isRecall) {
		return options
	}
	copy := *options
	copy.ProgrammaticToolCalling.Tools = slices.DeleteFunc(slices.Clone(names), isRecall)
	if len(copy.ProgrammaticToolCalling.Tools) == 0 {
		copy.ProgrammaticToolCalling.Enabled = false
		copy.ProgrammaticToolCalling.EnabledSet = true
	}
	return &copy
}

func (e *Engine) executeScopedToolCall(ctx context.Context, call core.ToolCall, send corestream.Sender, debug, debugRaw bool, tool core.Tool, ok bool) toolCallOutcome {
	ctx, err := e.recallExecutionContext(ctx, call, tool)
	if err != nil {
		sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolSuccess: false})
		return toolCallOutcome{call: call, err: err}
	}
	ctx = e.prepareCodeRecallAdmission(ctx, call, tool)
	return e.executeBoundToolCall(ctx, call, send, debug, debugRaw, tool, ok)
}

func (e *Engine) executeBridgeTool(ctx context.Context, name string, tool core.Tool, args json.RawMessage) (core.ToolOutput, error) {
	ctx, err := e.recallExecutionContext(ctx, core.ToolCall{Name: name}, tool)
	if err != nil {
		return core.ToolOutput{}, err
	}
	return tool.Execute(ctx, args)
}

func (e *Engine) recallExecutionContext(ctx context.Context, call core.ToolCall, tool core.Tool) (context.Context, error) {
	bit := recallToolBit(call.Name)
	if bit == 0 {
		return ctx, nil
	}
	if dispatch, ok := tool.(nestedCodeRecallTool); ok && nestedExecution(ctx) && dispatch.cell.engine == e && dispatch.name == call.Name {
		if !dispatch.cell.recall.allows(ctx, bit) || !e.IsToolAllowed(call.Name) || !directRecallCaller(call) {
			return ctx, dispatch.cell.recallDenied()
		}
	} else if !e.recallCallAllowed(ctx, call, tool, bit) {
		return ctx, fmt.Errorf("tool %q is unavailable", call.Name)
	}
	return core.ContextWithRecallOutputLimit(ctx, e.effectiveToolOutputLimit()), nil
}

func (e *Engine) recallCallAllowed(ctx context.Context, call core.ToolCall, tool core.Tool, bit recallTools) bool {
	run := recallRunFrom(ctx)
	if nestedExecution(ctx) || !run.allows(ctx, bit) || !e.IsToolAllowed(call.Name) || !directRecallCaller(call) {
		return false
	}
	_, ok := scopedRecallSpec(ctx, tool, run.sessionID, call.Name)
	return ok
}

func directRecallCaller(call core.ToolCall) bool {
	return call.Caller == "" || call.Caller == "direct"
}

// Recall is retrieved on demand. Keep the protocol pair in compacted history
// but don't send retrieved passages to the next summarizer or replay tail.
func projectCompactionMessage(message core.Message) (core.Message, bool) {
	var parts []core.Part
	for i, part := range message.Parts {
		result := part.ToolResult
		if result == nil || (!result.RecallOutput && recallToolBit(result.Name) == 0) {
			continue
		}
		if parts == nil {
			parts = slices.Clone(message.Parts)
		}
		parts[i].ToolResult = &core.ToolResult{ID: result.ID, Name: result.Name, IsError: result.IsError, ThoughtSig: result.ThoughtSig, Content: "Session recall output omitted during compaction."}
	}
	if parts != nil {
		message.Parts = parts
	}
	return message, parts != nil
}

func withoutRecallResultBodies(messages []core.Message) []core.Message {
	var out []core.Message
	for i, message := range messages {
		stripped, changed := projectCompactionMessage(message)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		out[i] = stripped
	}
	if out != nil {
		return out
	}
	return messages
}

// Keep the prefix up to the first retrieved passage. The brief is a control
// prompt, not a new user turn: do not move the cue past the last real prompt.
func (e *Engine) prepareRecallBrief(req core.Request, cue bool) core.Request {
	req.Messages = withoutRecallResultBodies(req.Messages)
	if !cue || len(req.Messages) == 0 {
		return e.prepareProviderRequest(req)
	}
	last := len(req.Messages) - 1
	control := req.Messages[last]
	req.Messages = req.Messages[:last:last]
	prepared := e.prepareProviderRequestWithContext(req, true)
	prepared.Messages = append(prepared.Messages, control)
	prepared.ProviderConversation.Messages = append(prepared.ProviderConversation.Messages, control)
	return prepared
}

func clearEmptyToolChoice(req *core.Request) {
	if len(req.Tools) == 0 && req.NativeToolDiscovery == nil {
		req.ToolChoice = core.ToolChoice{}
		req.LastTurnToolChoice = nil
	}
}

func stripRecallTools(req core.Request) core.Request {
	tools := projectRecallTools(req.Tools, nil)
	if len(tools) != len(req.Tools) {
		req.Tools = tools
		return sanitizeRecallChoices(req, 0)
	}
	return req
}

func canAppendPendingTool(specs []core.ToolSpec, name string) bool {
	return recallToolBit(name) == 0 && !hasToolNamed(specs, name)
}

func (e *Engine) canAppendContextTool(before, planned []core.ToolSpec, name string) bool {
	return canAppendPendingTool(planned, name) && !hasToolNamed(before, name) && e.IsToolAllowed(name)
}

func forcedToolChoiceOffered(choice core.ToolChoice, recall *recallRun) bool {
	if choice.Mode != core.ToolChoiceName {
		return false
	}
	bit := recallToolBit(choice.Name)
	return bit == 0 || (recall != nil && recallTools(recall.offered.Load())&bit != 0)
}
