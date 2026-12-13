package serve

import (
	"context"
	"errors"
	"net/http"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/notificationdb"
)

func (s *serveServer) streamResponseRun(ctx context.Context, w http.ResponseWriter, runtime *serveRuntime, stateful bool, replaceHistory bool, inputMessages []core.Message, llmReq core.Request, sessionID string, options startResponseRunOptions) bool {
	if options.runtimeSetup == nil {
		options.runtimeSetup = serveRuntimeSetupFromContext(ctx)
	}
	options.linkedToolClaim, _ = ctx.Value(linkedToolClaimKey{}).(*notificationdb.LinkedToolClaim)
	options.linkedDeviceID = linkedRuntimePrincipal(ctx).DeviceID
	options.effortChange, _ = ctx.Value(responseEffortChangeKey{}).(*responseEffortChange)
	run, err := s.startResponseRun(runtime, stateful, replaceHistory, inputMessages, llmReq, sessionID, options)
	if err != nil {
		if options.modelSwap != nil && options.modelSwap.plan.enabled {
			options.modelSwap.markRolledBack()
			s.restoreModelSwapRollback(ctx, sessionID, options.modelSwap, runtime, "failed", "naive")
		}
		if errors.Is(err, notificationdb.ErrLinkedToolClaimExists) {
			writeLinkedToolReceipt(w, "running")
			return false
		}
		status := http.StatusInternalServerError
		errType := "server_error"
		if errors.Is(err, errResponseRunKeyConflict) || errors.Is(err, errServeSessionBusy) {
			status = http.StatusConflict
			errType = "conflict_error"
		}
		writeOpenAIError(w, status, errType, err.Error())
		return false
	}
	if options.onAdmissionDone != nil {
		options.onAdmissionDone()
	}
	w.Header().Set("x-response-id", run.id)
	s.streamResponseRunEvents(ctx, w, run, 0)
	return true
}
