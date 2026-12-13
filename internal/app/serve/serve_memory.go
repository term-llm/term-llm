package serve

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"time"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	memorydb "github.com/term-llm/term-llm/internal/memory"
)

// Room for JSON-escaping every byte of an 8 KiB body, plus request metadata.
const maxWebMemoryRequest = 64 << 10

func (s *serveServer) handleOwnerMemory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", "memory requires owner access")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request", "memory requires POST")
		return
	}
	if !extensionMutation(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWebMemoryRequest)
	defer r.Body.Close()
	var req appmemory.WebFragmentRequest
	if err := json.UnmarshalRead(r.Body, &req, json.RejectUnknownMembers(true)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request", "memory request is too large")
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "expected one valid memory request object")
		}
		return
	}
	var policy config.MemoryConfig
	if s.cfgRef != nil {
		policy = s.cfgRef.Memory
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result, err := req.Apply(ctx, s.memoryPaths, policy)
	if err != nil {
		writeWebMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeWebMemoryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, appmemory.ErrWebMemoryRequest):
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, appmemory.ErrWebMemoryMissing):
		writeOpenAIError(w, http.StatusNotFound, "not_found", "memory fragment not found")
	case errors.Is(err, appmemory.ErrWebMemoryReadonly):
		writeOpenAIError(w, http.StatusForbidden, "not_editable", "memory fragment is not editable")
	case errors.Is(err, memorydb.ErrFragmentConflict):
		writeOpenAIError(w, http.StatusConflict, "conflict", "memory fragment changed or already exists; reload before retrying")
	case errors.Is(err, memorydb.ErrStoreUnavailable):
		writeOpenAIError(w, http.StatusServiceUnavailable, "unavailable", "memory store is unavailable")
	default:
		// SQL, configuration and filesystem errors can include private paths,
		// policy rules or values; never include their details in the response.
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "memory operation failed")
	}
}
