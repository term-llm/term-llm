package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/restart"
)

// finishStatus is ordered so a successful finish wins within a batch, even
// when another tool failed. Ordinary tools never affect this decision.
type finishStatus uint8

const (
	notFinishing finishStatus = iota
	finishRejected
	finishAccepted
)

// toolCallOutcome is the provider-neutral result of one engine-owned tool
// execution. Both API providers and synchronous CLI bridges adapt this same
// value to their respective result protocols.
type toolCallOutcome struct {
	finish            finishStatus
	call              core.ToolCall
	output            core.ToolOutput
	err               error
	scriptObservation bool
}

func (o toolCallOutcome) message() core.Message {
	if o.err != nil {
		return toolErrorMessageWithGuardian(o.call.ID, o.call.Name, fmt.Sprintf("Error: %v", o.err), o.call.ThoughtSig, o.output.GuardianReviews)
	}
	message := core.ToolResultMessageFromOutput(o.call.ID, o.call.Name, o.output, o.call.ThoughtSig)
	if role, text, ok := core.ApprovalTurnForTool(o.call.Name, o.output); ok {
		message.ApprovalRole = role
		message.ApprovalText = text
	}
	return message
}

// executeToolCallOutcomes executes one model-authored batch. Outcomes retain
// dispatch order even when workers finish out of order. Cancellation returns
// promptly with a terminal outcome for every announced call.
func (e *Engine) executeToolCallOutcomes(ctx context.Context, calls []core.ToolCall, parallel bool, send corestream.Sender, debug bool, debugRaw bool, transcript []core.Message) ([]toolCallOutcome, error) {
	outcomes := make([]toolCallOutcome, len(calls))
	if err := ctx.Err(); err != nil {
		for i, call := range calls {
			outcomes[i] = toolCallOutcome{call: call, err: err}
		}
		return outcomes, nil
	}
	if len(calls) == 0 {
		return outcomes, nil
	}

	toolCtx := core.ContextWithApprovalTranscript(ctx, transcript)
	if len(calls) == 1 || !parallel {
		for i, call := range calls {
			if err := ctx.Err(); err != nil {
				for j := i; j < len(calls); j++ {
					outcomes[j] = toolCallOutcome{call: calls[j], err: err}
				}
				break
			}
			outcomes[i] = e.executeSingleToolCallOutcomeSafe(toolCtx, call, send, debug, debugRaw)
		}
		return outcomes, nil
	}

	return e.executeParallelToolCalls(toolCtx, calls, send, debug, debugRaw, outcomes)
}

// executeToolCalls executes multiple tool calls, potentially in parallel.
func (e *Engine) executeToolCalls(ctx context.Context, calls []core.ToolCall, parallel bool, send corestream.Sender, debug bool, debugRaw bool, transcriptOpt ...[]core.Message) ([]core.Message, finishStatus, error) {
	var transcript []core.Message
	if len(transcriptOpt) > 0 {
		transcript = transcriptOpt[0]
	}
	outcomes, err := e.executeToolCallOutcomes(ctx, calls, parallel, send, debug, debugRaw, transcript)
	if err != nil {
		return nil, notFinishing, err
	}
	var finish finishStatus
	messages := make([]core.Message, len(outcomes))
	for i, outcome := range outcomes {
		messages[i] = outcome.message()
		finish = max(finish, outcome.finish)
	}
	return messages, finish, nil
}

// executeSingleToolCallOutcomeSafe wraps execution with panic recovery.
func (e *Engine) executeSingleToolCallOutcomeSafe(ctx context.Context, call core.ToolCall, send corestream.Sender, debug bool, debugRaw bool) (outcome toolCallOutcome) {
	var finishing bool
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("tool panicked: %v", r)
			sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolSuccess: false, ToolOutput: scriptToolErrorOutput(ctx, call.Name, fmt.Sprintf("Error: %v", err))})
			outcome = toolCallOutcome{call: call, err: err}
		}
		if finishing {
			outcome.finish = finishRejected
			if outcome.err == nil && !outcome.output.IsError && !outcome.output.TimedOut {
				outcome.finish = finishAccepted
			}
		}
	}()
	if clock, ok := persistentClockForCall(ctx, call.Name); ok {
		// This read-only control is scoped to the root provider loop and is
		// never registered, permissioned, or visible through nested execution.
		out, err := clock.Execute(ctx, call.Arguments)
		sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ToolCallID: call.ID, ToolName: call.Name, ToolSuccess: err == nil, ToolOutput: out.Content})
		return toolCallOutcome{call: call, output: out, err: err}
	}
	tool, ok := e.tools.Get(call.Name)
	if override, _ := ctx.Value(nestedToolOverrideKey{}).(core.Tool); override != nil {
		tool, ok = override, true
	}
	// Use the resolved execution binding, not a provider-supplied name or a
	// second registry lookup after the tool may have replaced itself.
	if ft, isFinisher := tool.(core.FinishingTool); isFinisher {
		finishing = ft.IsFinishingTool()
	}
	return e.executeScopedToolCall(ctx, call, send, debug, debugRaw, tool, ok)
}

type toolExecutionResult struct {
	output     core.ToolOutput
	err        error
	panicValue any
}

// executeToolWithCancellation isolates Tool.Execute so a tool that ignores its
// context cannot keep the engine blocked after the caller cancels. The buffered
// result channel lets an abandoned invocation finish without blocking later.
func (e *Engine) executeToolWithCancellation(ctx context.Context, tool core.Tool, args json.RawMessage) (core.ToolOutput, error, any) {
	ctx, release, err := restart.Child(ctx)
	if err != nil {
		return core.ToolOutput{}, err, nil
	}
	done, err := e.beginToolWork(ctx, false)
	if err != nil {
		release()
		return core.ToolOutput{}, err, nil
	}

	cooperative := cooperativeScriptControl(ctx, tool)
	if cooperative {
		delivery, _ := ctx.Value(scriptDeliveryKey{}).(*scriptDelivery)
		if err := startScriptDelivery(ctx, delivery); err != nil {
			done()
			release()
			return core.ToolOutput{}, err, nil
		}
	}

	lease, _ := ctx.Value(nestedContextKey{}).(*nestedLease)
	if lease != nil {
		lease.started = true
	}
	results := make(chan toolExecutionResult, 1)
	go func() {
		var result toolExecutionResult
		// Deliver the result only after cleanup (including lease.done) has
		// completed, so callers observe a settled tool lease as soon as
		// <-results returns.
		defer func() {
			results <- result
		}()
		defer done()
		defer release()
		if lease != nil {
			defer lease.done()
		}
		defer func() {
			if r := recover(); r != nil {
				result.panicValue = r
			}
		}()
		result.output, result.err = tool.Execute(ctx, args)
	}()

	select {
	case result := <-results:
		return result.output, result.err, result.panicValue
	case <-ctx.Done():
		if cooperative || tool.Spec().Name == codemode.LegacyToolName {
			result := <-results
			return result.output, result.err, result.panicValue
		}
		return core.ToolOutput{}, ctx.Err(), nil
	}
}

// startToolHeartbeat emits heartbeat events only if a tool is still running
// after toolHeartbeatInterval. Most tools complete quickly, so using AfterFunc
// avoids starting a goroutine and ticker on every tool invocation.
func startToolHeartbeat(ctx context.Context, callID, toolName string, send corestream.Sender) func() {
	if send.Chan() == nil {
		return func() {}
	}

	var stopped atomic.Bool
	heartbeat := core.Event{ParentToolCallID: nestedParent(ctx), Type: core.EventHeartbeat, ToolCallID: callID, ToolName: toolName}

	timer := time.AfterFunc(toolHeartbeatInterval, func() {
		ticker := time.NewTicker(toolHeartbeatInterval)
		defer ticker.Stop()
		for {
			if stopped.Load() {
				return
			}
			send.TrySend(heartbeat)
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	})

	return func() {
		stopped.Store(true)
		timer.Stop()
	}
}

func toolErrorMessageWithGuardian(id, name, text string, thoughtSig []byte, reviews []core.GuardianReview) core.Message {
	message := core.ToolErrorMessage(id, name, text, thoughtSig)
	if len(message.Parts) > 0 && message.Parts[0].ToolResult != nil {
		message.Parts[0].ToolResult.GuardianReviews = append([]core.GuardianReview(nil), reviews...)
	}
	return message
}

const (
	reliableSpawnAgentTerminalName  = "spawn_agent"
	reliableWaitForJobsTerminalName = "wait_for_jobs"
)

// sendToolExecEnd keeps delegation completion lossless. A child session or
// queued run can become terminal before the parent tool result is durable, so
// dropping either event leaves Web clients with an in-flight placeholder and
// an unreleased response timer hold. Other tool ends remain best-effort to
// preserve the existing worker backpressure behavior.
func sendToolExecEndFor(ctx context.Context, send corestream.Sender, event core.Event) {
	if nestedBestEffort(ctx) {
		send.TrySend(event)
		return
	}
	sendToolExecEnd(send, event)
}

func sendToolExecEnd(send corestream.Sender, event core.Event) {
	if event.ParentToolCallID != "" {
		_ = send.Send(event)
		return
	}
	switch event.ToolName {
	case reliableSpawnAgentTerminalName, reliableWaitForJobsTerminalName:
		_ = send.Send(event)
	default:
		send.TrySend(event)
	}
}

// executeSingleToolCall is the historical message adapter used by focused
// tests and non-batch callers.
func (e *Engine) executeSingleToolCall(ctx context.Context, call core.ToolCall, send corestream.Sender, debug bool, debugRaw bool) ([]core.Message, error) {
	outcome := e.executeSingleToolCallOutcomeSafe(ctx, call, send, debug, debugRaw)
	return []core.Message{outcome.message()}, nil
}

// scriptToolErrorOutput exposes the durable error text only for top-level
// asynchronous script controls. Nested results and unrelated tools stay redacted.
func scriptToolErrorOutput(ctx context.Context, name, text string) string {
	if !nestedExecution(ctx) {
		switch name {
		case codemode.ExecToolName, codemode.WaitToolName, codemode.CancelToolName:
			return text
		}
	}
	return ""
}

// executeBoundToolCall executes a single tool call and retains its
// structured output for both transcript and bridge result adapters.
func (e *Engine) executeBoundToolCall(ctx context.Context, call core.ToolCall, send corestream.Sender, debug bool, debugRaw bool, tool core.Tool, ok bool) toolCallOutcome {
	if call.VideoUploadID != "" && (!ok || !tool.Spec().ClientVideo) {
		return toolCallOutcome{call: call, err: fmt.Errorf("native video requires the built-in attachment reader")}
	}
	if !ok && nestedExecution(ctx) {
		return toolCallOutcome{call: call, err: fmt.Errorf("nested tool not registered: %s", call.Name)}
	}
	if !ok {
		// suggest_commands is a structured-output passthrough used by exec mode;
		// observing the call arguments is the execution, so no registry tool runs.
		if call.Name == core.SuggestCommandsToolName {
			output := core.TextOutput("OK")
			env.debugToolResult(debug, call.ID, call.Name, output.Content)
			sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolInfo: e.getToolPreview(call), ToolSuccess: true})
			return toolCallOutcome{call: call, output: output}
		}
		// A declared client tool answered while an inline provider waits (see
		// ClientToolRunner) runs like a registered tool, minus the allow-list:
		// passthrough never applied it, as the client runs its own tools.
		if tool = core.ClientTool(ctx, call.Name); tool == nil {
			errMsg := fmt.Sprintf("Error: tool not registered: %s", call.Name)
			env.debugToolResult(debug, call.ID, call.Name, errMsg)
			sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolInfo: e.getToolPreview(call), ToolSuccess: false, ToolOutput: scriptToolErrorOutput(ctx, call.Name, errMsg)})
			return toolCallOutcome{call: call, err: fmt.Errorf("tool not registered: %s", call.Name)}
		}
	}

	if ok && !isCodeModeClientTool(tool) && ((!nestedExecution(ctx) && !e.toolCallAllowed(ctx, call.Name)) || (nestedExecution(ctx) && !e.IsToolAllowed(call.Name))) {
		errMsg := fmt.Sprintf("Error: tool '%s' is not in the active skill's allowed-tools list", call.Name)
		env.debugToolResult(debug, call.ID, call.Name, errMsg)
		sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolInfo: e.getToolPreview(call), ToolSuccess: false, ToolOutput: scriptToolErrorOutput(ctx, call.Name, errMsg)})
		return toolCallOutcome{call: call, err: fmt.Errorf("tool '%s' is not in the active skill's allowed-tools list", call.Name)}
	}

	// Add call ID to context for spawn_agent event bubbling
	toolCtx := core.ContextWithCallID(ctx, call.ID)
	if call.VideoUploadID != "" {
		toolCtx = core.ContextWithVideoUpload(toolCtx, call.VideoUploadID)
	}
	if !nestedExecution(ctx) {
		switch call.Name {
		case codemode.LegacyToolName:
			cell, err := e.admitCodeCell(ctx, call.ID, send)
			if err != nil {
				sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ToolCallID: call.ID, ToolName: call.Name, ToolSuccess: false})
				return toolCallOutcome{call: call, err: err}
			}
			// The tool owns normal closure; this fallback also closes on panic/error.
			defer cell.Close()
			toolCtx = core.ContextWithCodeModeCell(toolCtx, cell)
		case codemode.ExecToolName, codemode.WaitToolName, codemode.CancelToolName:
			toolCtx = core.ContextWithCodeModeController(toolCtx, &codeModeController{engine: e, send: send})
		}
	}
	toolCtx, guardianReviews := core.ContextWithGuardianReviewCapture(toolCtx)

	stopHeartbeat := startToolHeartbeat(ctx, call.ID, call.Name, send)
	defer stopHeartbeat()

	output, err, panicValue := e.executeToolWithCancellation(toolCtx, tool, call.Arguments)
	output.GuardianReviews = guardianReviews()
	if planner := e.currentToolPlanner(); planner != nil {
		planner.ToolExecuted(core.SessionIDFromContext(ctx), core.ToolRunIDFromContext(ctx), call.Name)
	}
	if panicValue != nil {
		panic(panicValue)
	}
	info := e.getToolPreview(call)

	if (call.Name == codemode.LegacyToolName || call.Name == codemode.ExecToolName || call.Name == codemode.WaitToolName || call.Name == codemode.CancelToolName) && err == nil {
		output = materializeCellImages(output)
	}
	// Truncate large tool outputs (global limit, then compaction limit).
	if err == nil && !nestedExecution(ctx) {
		output = e.applyToolOutputTruncation(output)
	}

	if err != nil {
		errMsg := fmt.Sprintf("Error: %v", err)
		env.debugToolResult(debug, call.ID, call.Name, errMsg)
		sendToolExecEndFor(ctx, send, core.Event{Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID, ToolName: call.Name, ToolInfo: info, ToolSuccess: false, ToolOutput: scriptToolErrorOutput(ctx, call.Name, errMsg)})
		return toolCallOutcome{call: call, output: output, err: err}
	}

	env.debugToolResult(debug, call.ID, call.Name, output.Content)
	env.debugRawToolResult(debugRaw, call.ID, call.Name, output.Content)
	eventOutput := output
	if nestedExecution(ctx) {
		eventOutput.Content = ""
		eventOutput.Images = nil
		eventOutput.Media = nil
		eventOutput.ContentParts = nil
	}
	// Spawn-agent completion is reliable because its durable parent result may be
	// delayed behind other parallel tools. Other tool ends remain best-effort.
	sendToolExecEndFor(ctx, send, core.Event{
		Type:                       core.EventToolExecEnd,
		ToolCallID:                 call.ID,
		ParentToolCallID:           nestedParent(ctx),
		ToolName:                   call.Name,
		ToolInfo:                   info,
		ToolSuccess:                !output.TimedOut && !output.IsError,
		ToolOutput:                 eventOutput.Content,
		SpawnAgentReceipt:          eventOutput.SpawnAgentReceipt,
		ToolContentParts:           core.DisplayToolContentParts(eventOutput.ContentParts),
		ToolDiffs:                  output.Diffs,
		ToolFileChanges:            output.FileChanges,
		ToolFilesystemObservations: output.FilesystemObservations,
		ToolOutputClaimDiagnostics: output.OutputClaimDiagnostics,
		ToolImages:                 eventOutput.Images,
		ToolMedia:                  append([]core.MediaArtifact(nil), eventOutput.Media...),
	})
	return toolCallOutcome{call: call, output: output, scriptObservation: cooperativeScriptControl(toolCtx, tool)}
}

// toolCallAllowed applies ordinary execution policy. A planner may separately
// authorise only its exact control tool for this active run; this does not
// change the public IsToolAllowed result or grant authority to any
// self-asserted tool.
func (e *Engine) toolCallAllowed(ctx context.Context, name string) bool {
	if e.IsToolAllowed(name) {
		return true
	}
	planner := e.currentToolPlanner()
	return planner != nil && planner.AllowsPlannerTool(core.ToolRunIDFromContext(ctx), name)
}

func (e *Engine) withToolPreview(calls []core.ToolCall) []core.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	withPreview := make([]core.ToolCall, len(calls))
	for i := range calls {
		withPreview[i] = calls[i]
		withPreview[i].ToolInfo = e.getToolPreview(withPreview[i])
	}
	return withPreview
}

func ensureToolCallIDs(calls []core.ToolCall) []core.ToolCall {
	for i := range calls {
		if strings.TrimSpace(calls[i].ID) == "" {
			calls[i].ID = core.NewSyntheticToolCallID()
		}
	}
	return calls
}

func dedupeToolCalls(calls []core.ToolCall) []core.ToolCall {
	if len(calls) < 2 {
		return calls
	}
	seen := make(map[string]struct{}, len(calls))
	out := make([]core.ToolCall, 0, len(calls))
	for _, call := range calls {
		id := strings.TrimSpace(call.ID)
		if id == "" {
			out = append(out, call)
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, call)
	}
	return out
}

// getToolPreview returns a preview string for a tool call.
func (e *Engine) getToolPreview(call core.ToolCall) string {
	if call.ToolInfo != "" {
		return call.ToolInfo
	}
	if tool, ok := e.tools.Get(call.Name); ok {
		if preview := tool.Preview(call.Arguments); preview != "" {
			if !strings.HasPrefix(preview, "(") {
				return "(" + preview + ")"
			}
			return preview
		}
	}
	return ExtractToolInfo(call)
}

func formatToolArgs(args map[string]any, maxLen, maxParams int) string {
	if len(args) == 0 {
		return ""
	}

	type argPair struct {
		key string
		val string
	}
	var pairs []argPair

	for k, v := range args {
		var valStr string
		switch val := v.(type) {
		case string:
			if val == "" {
				continue
			}
			valStr = val
		case float64:
			if val == float64(int(val)) {
				valStr = fmt.Sprintf("%d", int(val))
			} else {
				valStr = fmt.Sprintf("%g", val)
			}
		case bool:
			valStr = fmt.Sprintf("%v", val)
		default:
			continue
		}

		if len(valStr) > 200 {
			valStr = valStr[:197] + "..."
		}
		pairs = append(pairs, argPair{key: k, val: valStr})
	}

	if len(pairs) == 0 {
		return ""
	}

	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i].key < pairs[j].key
	})

	var result string
	if len(pairs) == 1 {
		result = "(" + pairs[0].val + ")"
	} else {
		var parts []string
		for i, p := range pairs {
			if i >= maxParams {
				parts = append(parts, "...")
				break
			}
			parts = append(parts, p.key+":"+p.val)
		}
		result = "(" + strings.Join(parts, ", ") + ")"
	}

	if len(result) > maxLen {
		result = result[:maxLen-4] + "...)"
	}

	return result
}

// ExtractToolInfo extracts a preview string from tool call arguments.
// Used for displaying tool calls in the UI (e.g., "(path:main.go)" for read_file).
func ExtractToolInfo(call core.ToolCall) string {
	if len(call.Arguments) == 0 {
		return ""
	}

	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ""
	}

	return formatToolArgs(args, 500, 5)
}
