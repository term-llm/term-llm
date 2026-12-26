package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

const (
	transcriptBodiesMaxAnchors     = session.TranscriptMaterializationMaxRanges / 2 // Hidden copies can split a turn in two.
	transcriptBodiesMaxQueryBytes  = 4096
	transcriptStartupViewportTurns = 9
)

type transcriptResponse struct {
	Rev              int64                       `json:"rev"`
	CompactionSeq    int                         `json:"compaction_seq"`
	CompactionCount  int                         `json:"compaction_count"`
	ActiveResponseID string                      `json:"active_response_id,omitempty"`
	RunEpoch         int64                       `json:"run_epoch,omitempty"`
	StartedRev       int64                       `json:"started_rev,omitempty"`
	ClientMessageID  string                      `json:"client_message_id,omitempty"`
	AnchorRowID      int64                       `json:"anchor_row_id,omitempty"`
	Rows             wire.TranscriptRowsResponse `json:"rows"`
}

type transcriptBodiesResponse struct {
	Rev      int64                 `json:"rev"`
	Messages []sessionMessageEntry `json:"messages"`
}

type transcriptStartupSideload struct {
	Index     transcriptResponse       `json:"index"`
	IndexETag string                   `json:"index_etag"`
	Bodies    transcriptBodiesResponse `json:"bodies"`
}

func (s *serveServer) transcriptIndexerForWeb() (session.TranscriptIndexer, bool) {
	if s == nil || s.store == nil {
		return nil, false
	}
	s.transcriptIndexerOnce.Do(func() {
		if reporter, ok := s.store.(session.TranscriptVersionReporter); ok && !reporter.TranscriptVersioned() {
			s.transcriptIndexer = session.NewFallbackTranscriptIndexer(s.store)
			return
		}
		if loggingStore, ok := s.store.(*session.LoggingStore); ok {
			if _, native := loggingStore.Store.(session.TranscriptIndexer); !native {
				s.transcriptIndexer = session.NewFallbackTranscriptIndexer(s.store)
				return
			}
		}
		if indexer, ok := s.store.(session.TranscriptIndexer); ok {
			s.transcriptIndexer = indexer
		} else {
			s.transcriptIndexer = session.NewFallbackTranscriptIndexer(s.store)
		}
	})
	return s.transcriptIndexer, s.transcriptIndexer != nil
}

func (s *serveServer) activeTranscriptRun(sessionID string) (string, int64, int64, string, int64) {
	if s.responseRuns == nil {
		return "", 0, 0, "", 0
	}
	id := s.responseRuns.activeRunID(sessionID)
	if id == "" {
		return "", 0, 0, "", 0
	}
	run, ok := s.responseRuns.get(id)
	if !ok || run == nil {
		return id, 0, 0, "", 0
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	anchorRowID := int64(0)
	if run.anchorAvailable {
		anchorRowID = run.anchorRowID
	}
	return id, run.startedRev, run.runEpoch, run.clientMessageID, anchorRowID
}

func transcriptJSON(payload any) ([]byte, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	return body, jsonPayloadETag(body), nil
}

func writeTranscriptJSON(w http.ResponseWriter, r *http.Request, rev int64, payload any) {
	body, etag, err := transcriptJSON(payload)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Transcript-Rev", strconv.FormatInt(rev, 10))
	if wire.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("Content-Type", "application/json")
		wire.AddVary(w.Header(), "Accept-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSONGzipBody(w, r, http.StatusOK, body)
}

func (s *serveServer) transcriptResponseFromSnapshot(sessionID string, snapshot session.TranscriptSnapshot) transcriptResponse {
	activeResponseID, startedRev, runEpoch, clientMessageID, anchorRowID := s.activeTranscriptRun(sessionID)
	return transcriptResponse{
		Rev:              snapshot.Rev,
		CompactionSeq:    snapshot.CompactionSeq,
		CompactionCount:  snapshot.CompactionCount,
		ActiveResponseID: activeResponseID,
		RunEpoch:         runEpoch,
		StartedRev:       startedRev,
		ClientMessageID:  clientMessageID,
		AnchorRowID:      anchorRowID,
		Rows:             wire.TranscriptRowsFromSnapshot(snapshot),
	}
}

func (s *serveServer) handleSessionTranscript(w http.ResponseWriter, r *http.Request, sessionID string) {
	indexer, ok := s.transcriptIndexerForWeb()
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "revisioned transcript is unavailable")
		return
	}
	snapshot, err := indexer.GetTranscriptSnapshot(r.Context(), sessionID)
	if errors.Is(err, session.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to get transcript")
		return
	}
	payload := s.transcriptResponseFromSnapshot(sessionID, snapshot)
	writeTranscriptJSON(w, r, snapshot.Rev, payload)
}

func parseTranscriptBodyAnchors(raw string) ([]int64, error) {
	return wire.ParseTranscriptBodyAnchors(raw, transcriptBodiesMaxQueryBytes, transcriptBodiesMaxAnchors)
}

func (s *serveServer) selectedTranscriptStartupSideload(ctx context.Context, sessionID string) (*transcriptStartupSideload, error) {
	indexer, ok := s.transcriptIndexerForWeb()
	if !ok {
		return nil, nil
	}
	snapshot, messages, err := session.ReadTranscriptProjection(ctx, indexer, sessionID, func(snapshot session.TranscriptSnapshot) []session.TranscriptRange {
		return wire.ExpandTranscriptTurnRanges(snapshot.Items, wire.LatestTranscriptTurns(snapshot.Items, transcriptStartupViewportTurns))
	})
	if errors.Is(err, session.ErrNotFound) || errors.Is(err, session.ErrTranscriptProjectionChanged) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load startup transcript projection: %w", err)
	}
	wire.TrimCompactionCopies(messages)
	index := s.transcriptResponseFromSnapshot(sessionID, snapshot)
	_, etag, err := transcriptJSON(index)
	if err != nil {
		return nil, fmt.Errorf("serialize startup transcript index: %w", err)
	}
	return &transcriptStartupSideload{
		Index:     index,
		IndexETag: etag,
		Bodies: transcriptBodiesResponse{
			Rev:      snapshot.Rev,
			Messages: s.sessionMessageEntries(messages),
		},
	}, nil
}

func (s *serveServer) handleSessionTranscriptBodies(w http.ResponseWriter, r *http.Request, sessionID string) {
	indexer, ok := s.transcriptIndexerForWeb()
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "revisioned transcript is unavailable")
		return
	}
	requested, err := parseTranscriptBodyAnchors(r.URL.Query().Get("ids"))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	promptJump, err := wire.ParseTranscriptPromptJumpFlag(r.URL.Query().Get("prompt"))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if promptJump {
		s.handleSessionTranscriptPromptTurn(w, r, indexer, sessionID, requested)
		return
	}

	snapshot, messages, err := session.ReadTranscriptProjection(r.Context(), indexer, sessionID, func(snapshot session.TranscriptSnapshot) []session.TranscriptRange {
		return wire.ExpandTranscriptTurnRanges(snapshot.Items, requested)
	})
	if errors.Is(err, session.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
		return
	}
	if errors.Is(err, session.ErrTranscriptProjectionChanged) {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", "transcript changed while loading bodies; refresh the index")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to get transcript bodies")
		return
	}
	wire.TrimCompactionCopies(messages)
	writeTranscriptJSON(w, r, snapshot.Rev, transcriptBodiesResponse{
		Rev:      snapshot.Rev,
		Messages: s.sessionMessageEntries(messages),
	})
}

func (s *serveServer) handleSessionTranscriptPromptTurn(w http.ResponseWriter, r *http.Request, indexer session.TranscriptIndexer, sessionID string, requested []int64) {
	wire.ServeTranscriptPromptTurn(w, r, requested, func(id int64) (int64, any, error) {
		reader, ok := indexer.(session.TranscriptPromptTurnReader)
		if !ok {
			return 0, nil, session.ErrTranscriptRevisionUnsupported
		}
		rev, messages, err := reader.GetTranscriptPromptTurn(r.Context(), sessionID, id)
		if err != nil {
			return 0, nil, err
		}
		return rev, transcriptBodiesResponse{Rev: rev, Messages: s.sessionMessageEntries(messages)}, nil
	}, writeTranscriptJSON)
}

func (s *serveServer) handleSessionTranscriptPrompts(w http.ResponseWriter, r *http.Request, sessionID string) {
	indexer, ok := s.transcriptIndexerForWeb()
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "revisioned transcript is unavailable")
		return
	}
	reader, ok := indexer.(session.TranscriptPromptReader)
	if !ok {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented_error", "bounded transcript prompt index is unavailable for this store")
		return
	}
	wire.ServeTranscriptPrompts(w, r, func(query promptnav.Query) (promptnav.Page, error) {
		return reader.GetTranscriptPrompts(r.Context(), sessionID, query)
	}, writeTranscriptJSON)
}

func (s *serveServer) handleSessionTranscriptWindow(w http.ResponseWriter, r *http.Request, sessionID string) {
	indexer, ok := s.transcriptIndexerForWeb()
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found_error", "revisioned transcript is unavailable")
		return
	}
	wire.ServeTranscriptWindow(w, r, func(query promptnav.WindowQuery) (promptnav.WindowMeta, any, error) {
		reader, ok := indexer.(session.TranscriptWindowReader)
		if !ok {
			return promptnav.WindowMeta{}, nil, session.ErrTranscriptRevisionUnsupported
		}
		meta, messages, err := reader.GetTranscriptWindow(r.Context(), sessionID, query)
		if err != nil {
			return promptnav.WindowMeta{}, nil, err
		}
		return meta, wire.EncodeTranscriptWindowResponse(meta, s.sessionMessageEntries(messages)), nil
	}, writeTranscriptJSON)
}
