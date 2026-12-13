package serve

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/sidequestion"
)

func TestSideActionAuthorization(t *testing.T) {
	s := newTestServeServer()
	defer s.sessionMgr.Close()
	req := httptest.NewRequest("POST", "/", nil)
	linked := linkeddevices.WithDevicePrincipal(req, linkeddevices.DevicePrincipal{DeviceID: "linked", Scope: linkeddevices.ScopeWebV1})
	for _, action := range []sidequestion.Action{"notify", "start"} {
		if err := s.prepareSideAction(linked, "s", &sideQuestionStart{Question: "Start a new session to build it", Action: action}); err == nil {
			t.Fatal("linked request accepted")
		}
	}
	for _, action := range []sidequestion.Action{"unknown", "notify"} {
		if err := s.prepareSideAction(req, "s", &sideQuestionStart{Question: "hello", Action: action}); err == nil {
			t.Fatalf("accepted %s on idle session", action)
		}
	}
	input := sideQuestionStart{Question: "Start a new session to build it"}
	if err := s.prepareSideAction(linked, "s", &input); err != nil || input.Action != "" || input.Execute != nil {
		t.Fatalf("linked request not private: %v", err)
	}
}

func TestSideNotifySteersOnlyOriginalRun(t *testing.T) {
	const id = "side-notify"
	s := newTestServeServer()
	defer s.sessionMgr.Close()
	f := startInFlightLiveDelegation(t, s, id)
	provider := mockprovider.NewMockProvider("mock").AddTextResponse(`{"message":"stop"}`).AddTextResponse(`{"message":"test CSV"}`)
	f.started.sideProviderFactory = func(_, _ string) (core.Provider, error) { return provider, nil }
	post := func(body string, want int) {
		t.Helper()
		rr := httptest.NewRecorder()
		s.handleSideQuestion(rr, httptest.NewRequest("POST", "/api/sessions/"+id+"/side-question", strings.NewReader(body)))
		if rr.Code != want || (want == 200 && (strings.Contains(rr.Body.String(), `"error"`) || !strings.Contains(rr.Body.String(), `"done"`))) {
			t.Fatalf("POST %d %s", rr.Code, rr.Body.String())
		}
	}
	runID := s.ensureResponseRuns().activeRunID(id)
	post(`{"question":"test","action":"notify","expected_response_id":"other"}`, 409)
	post(`{"question":"Tell main to do it"}`, 409)
	post(`{"question":"pass this on","action":"notify","expected_response_id":"`+runID+`"}`, 200)
	ctx := context.Background()
	check := func(i int, status string) *sidequestion.Receipt {
		t.Helper()
		view, err := s.sideQuestionViewForSession(ctx, id)
		if err != nil || len(view.History) <= i || view.History[i].Receipt == nil || view.History[i].Receipt.Status != status {
			t.Fatalf("expected receipt %d %s: %+v %v", i, status, view, err)
		}
		return view.History[i].Receipt
	}
	receipt := check(0, "queued")
	if pending := f.started.engine.ListPendingSteering(); len(pending) != 1 || pending[0].ID != receipt.SteeringID || pending[0].DisplayText != "Via /side: stop" {
		t.Fatalf("unexpected queue: %+v", pending)
	}
	if removed, err := f.started.cancelPendingSteering(ctx, id, receipt.SteeringID, false); !removed || err != nil {
		t.Fatalf("remove: %t %v", removed, err)
	}
	check(0, "removed")
	post(`{"question":"Tell main to add that test.","expected_response_id":"`+runID+`"}`, 200)
	check(1, "queued")
	late := sideQuestionStart{ExpectedResponseID: runID, Question: "Tell main to do it"}
	if err := s.prepareSideAction(httptest.NewRequest("POST", "/", nil), id, &late); err != nil {
		t.Fatal(err)
	}
	close(f.gate.release)
	if err := <-f.done; err != nil {
		t.Fatal(err)
	}
	check(0, "removed")
	check(1, "delivered")
	if got, err := late.Execute(ctx, &sidequestion.Proposal{Text: "late"}); err != nil || got.Status != "failed" {
		t.Fatalf("late delivery: %+v %v", got, err)
	}
	if len(provider.RecordedRequests()) != 2 {
		t.Fatal("expected one provider turn per action")
	}
}
