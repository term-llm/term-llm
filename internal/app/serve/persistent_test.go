package serve

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

func TestPersistentAdmissionAndProjection(t *testing.T) {
	s := &serveServer{}
	rt := &serveRuntime{engine: engine.NewEngine(mockprovider.NewMockProvider("mock"), nil), maxTurns: 3}
	req := responsesCreateRequest{Persistent: true, Model: "gpt-6.3-astra", MaxOutputTokens: 200}
	fingerprint, err := responseRequestFingerprint(req)
	if err != nil {
		t.Fatal(err)
	}
	req.ReasoningEffort = "high" // inherited during session resolution, after admission
	got := s.buildResponsesLLMRequest(req, rt, "s", true)
	if got.Persistent == nil || got.ReasoningEffort != "" || got.MaxTurns != 3 || got.MaxOutputTokens != 200 {
		t.Fatal("lost limits or inherited effort")
	}
	req.Persistent = false
	if normal := s.buildResponsesLLMRequest(req, rt, "s", true); normal.Persistent != nil || normal.ReasoningEffort != "high" {
		t.Fatal("sticky mode")
	}
	req.ReasoningEffort = ""
	if other, err := responseRequestFingerprint(req); err != nil || other == fingerprint {
		t.Fatal("mode missing from idempotency identity")
	}
	for _, raw := range []string{`{"reasoning_effort":"high"}`, `{"reasoning":{"mode":"pro"}}`, `{"truncation":"auto"}`, `{"multi_agent":{"enabled":true}}`, `{"branch":true}`} {
		req := responsesCreateRequest{Persistent: true}
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/v1/responses", nil)
		if _, _, stop := s.validateResponsesAdmissionRequest(w, r, r.Context(), &req, []core.Message{core.UserText("check")}, new(bool)); !stop || w.Code != 400 || !strings.Contains(w.Body.String(), "persistent") {
			t.Errorf("admitted %s: %d", raw, w.Code)
		}
	}
}

func TestPersistentRunnerRejectsUnattendedPasses(t *testing.T) {
	for _, req := range []runpkg.Request{
		{Platform: runpkg.PlatformJob}, {Platform: runpkg.PlatformChat, IsSubagent: true},
		{Platform: runpkg.PlatformConsole, Progressive: &runpkg.ProgressiveOptions{}},
		{Platform: runpkg.PlatformChat, Continuation: &core.Continuation{}},
	} {
		req.Persistent = core.NewPersistentTurn()
		if _, err := (&cmdRunner{}).Run(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("unexpected admission: %v", err)
		}
	}
	store := newGoalTestStore(t)
	createGoalTestSession(t, store, "active", session.NewGoal("task", 20, time.Now()))
	rt := &serveRuntime{goalStore: store}
	_, err := rt.runWithGoalPasses(context.Background(), true, false, nil, core.Request{SessionID: "active", Persistent: core.NewPersistentTurn()}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "/goal") {
		t.Fatalf("active goal: %v", err)
	}
}
