package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/restart"
)

type SuspendedError struct{ Continuation *core.Continuation }

func (*SuspendedError) Error() string { return "invocation suspended for process replacement" }

func (e *Engine) restoreStreamRequest(req core.Request) (core.Request, error) {
	if req.Persistent != nil && req.Resume != nil {
		return core.Request{}, core.ErrPersistentRestart
	}
	if resume := req.Resume; resume != nil {
		req = resume.Request
		req.Resume = resume
		// ToolSpec capabilities are intentionally absent from serialized schemas.
		// Rebind only to the current local implementation, not a client-supplied name.
		if name := resume.VideoReader; name != "" {
			if tool, ok := e.tools.Get(name); ok && tool.Spec().ClientVideo {
				req.Tools = slices.Clone(req.Tools)
				for i, spec := range req.Tools {
					if spec.Name == name {
						req.Tools[i].ClientVideo = true
					}
				}
			} else if len(resume.PendingVideoUploads) > 0 {
				return core.Request{}, errors.New("cannot resume pending video read without the original reader")
			}
		}
		if req.Persistent != nil {
			return core.Request{}, core.ErrPersistentRestart
		}
		if len(resume.ProviderState) > 0 {
			if importer, ok := e.provider.(core.ProviderStateImporter); ok {
				if err := importer.ImportProviderState(resume.ProviderState); err != nil {
					return core.Request{}, fmt.Errorf("restore provider continuation: %w", err)
				}
			}
		}
	}
	return req, nil
}

func (e *Engine) suspend(ctx context.Context, req core.Request, turn int, pending []core.ToolCall, interrupted bool, baseMessageCount int, metrics ...core.TurnMetrics) error {
	if req.Persistent != nil {
		return core.ErrPersistentRestart
	}
	req.Resume = nil
	state := &core.Continuation{BaseMessageCount: baseMessageCount, Request: req, Turn: turn, Pending: pending, Interrupted: interrupted, PendingRecallTools: offeredPendingRecall(ctx, pending, req.ToolMap)}
	for _, spec := range req.Tools {
		if spec.ClientVideo {
			state.VideoReader = spec.Name
			break
		}
	}
	for _, call := range pending {
		if call.VideoUploadID != "" {
			if state.PendingVideoUploads == nil {
				state.PendingVideoUploads = make(map[string]string)
			}
			state.PendingVideoUploads[call.ID] = call.VideoUploadID
		}
	}
	if len(metrics) > 0 {
		state.PendingMetrics = metrics[0]
	}
	if exporter, ok := e.provider.(core.ProviderStateExporter); ok {
		state.ProviderState, _ = exporter.ExportProviderState()
	}
	// Freeze a private, serializable copy before relinquishing the producer. A
	// serialization failure is an ordinary failure, never a usable checkpoint.
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("serialize engine continuation: %w", err)
	}
	var frozen core.Continuation
	if err := json.Unmarshal(raw, &frozen); err != nil {
		return err
	}
	return &SuspendedError{Continuation: &frozen}
}

func (e *Engine) waitActualTools() {
	e.callbackMu.RLock()
	done := e.toolWork.done
	e.callbackMu.RUnlock()
	if done != nil {
		<-done
	}
}

// resumePending executes only the still-undispatched suffix. The assistant that
// requested these calls is already in the checkpoint and must not be re-emitted
// or appended a second time.
func (e *Engine) resumePending(ctx context.Context, req *core.Request, resume *core.Continuation, send corestream.Sender, callback TurnCompletedCallback, stallGuard *stallGuardRunState) (finishStatus, error) {
	if len(resume.Pending) == 0 {
		return notFinishing, nil
	}
	calls := append([]core.ToolCall(nil), resume.Pending...)
	names := make(map[string]string)
	for i := range calls {
		if mapped := req.ToolMap[calls[i].Name]; mapped != "" {
			names[calls[i].ID] = calls[i].Name
			calls[i].Name = mapped
		}
		if id := resume.PendingVideoUploads[calls[i].ID]; id != "" {
			if calls[i].Name != resume.VideoReader || !hasVideoAttachment(req.Messages, id) {
				return notFinishing, errors.New("video attachment no longer available for pending read")
			}
			calls[i].VideoUploadID = id
		}
		if _, ok := e.tools.Get(calls[i].Name); !ok {
			return notFinishing, fmt.Errorf("continuation tool %q is no longer available", calls[i].Name)
		}
	}
	for _, call := range calls {
		if err := send.Send(core.Event{Type: core.EventToolExecStart, ToolCallID: call.ID, ToolName: call.Name, ToolInfo: e.getToolPreview(call), ToolArgs: call.Arguments}); err != nil {
			return notFinishing, err
		}
	}
	results, finish, err := e.executeToolCalls(ctx, calls, req.ParallelToolCalls, send, req.Debug, req.DebugRaw, buildApprovalTranscript(req.ApprovalTranscriptPrefix, req.Messages, core.Message{}))
	if err != nil {
		return notFinishing, err
	}
	stallGuard.observeToolResults(results...)
	for i := range results {
		for j := range results[i].Parts {
			result := results[i].Parts[j].ToolResult
			if result != nil && names[result.ID] != "" {
				result.Name = names[result.ID]
			}
		}
	}
	req.Messages = append(req.Messages, results...)
	if callback != nil {
		persistCtx, cancel := callbackContext(ctx)
		metrics := resume.PendingMetrics
		metrics.ToolCalls = len(calls)
		err = callback(persistCtx, resume.Turn, results, metrics)
		cancel()
		if err != nil {
			return notFinishing, err
		}
	}
	return finish, ctx.Err()
}

func hasVideoAttachment(messages []core.Message, id string) bool {
	for _, m := range messages {
		if m.Role != core.RoleUser {
			continue
		}
		for _, p := range m.Parts {
			if p.Type == core.PartFile && p.FileData != nil && p.FileData.UploadID == id && (p.FileData.MediaType == "video/mp4" || p.FileData.MediaType == "video/webm") {
				return true
			}
		}
	}
	return false
}

func interruptedForRestart(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), restart.ErrInterrupt)
}
