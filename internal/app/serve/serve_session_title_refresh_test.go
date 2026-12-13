package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

const refreshID = "web-ongoing"
const refreshResult = `{"short_title":"Coastal train times","long_title":"Finding an evening coastal train home","confidence":0.9}`

func titleRefreshFixture(t *testing.T, outcome session.ResponseRunState, turns int) (*serveServer, *session.SQLiteStore) {
	t.Helper()
	ctx := context.Background()
	store := newServeAutoTitleTestStore(t, refreshID)
	msgs, err := store.GetMessages(ctx, refreshID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateGeneratedTitle(ctx, refreshID, "Old cache", "Original question about a stale cache", time.Now(), msgs[len(msgs)-1].Sequence); err != nil {
		t.Fatal(err)
	}
	return completeTitleFixture(t, store, outcome, func() {
		add := func(m core.Message) { addTitleRefineMessage(t, store, refreshID, m) }
		if turns > 1 {
			add(core.UserText("Find a coastal train"))
			add(core.AssistantText("Where to?"))
		}
		add(core.UserText("[Context Compaction]\nEarlier request"))
		add(core.StallGuardNudgeText("internal nudge"))
		add(core.UserText("Back home this evening"))
		for i := 0; i < 85; i++ {
			add(core.ToolResultMessage(fmt.Sprint(i), "lookup", "private tool payload", nil))
		}
		add(core.AssistantText("The last train leaves at 21:00."))
	}), store
}

func completeTitleFixture(t *testing.T, store *session.SQLiteStore, outcome session.ResponseRunState, write func()) *serveServer {
	t.Helper()
	ctx := context.Background()
	lease, err := store.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: "resp_title", SessionID: refreshID, RunEpoch: 1, OwnerInstanceID: "web", StartedAt: time.Now(), LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	write()
	rev, err := store.TranscriptRev(ctx, refreshID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinalizeResponseRun(ctx, session.ResponseRunTerminal{ResponseID: "resp_title", OwnerInstanceID: "web", FencingToken: lease.FencingToken, Outcome: outcome, FinalRev: rev, DurableOutputCount: 1}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Serve: config.ServeConfig{AutoTitle: true}, Providers: map[string]config.ProviderConfig{"mock": {}}}
	return &serveServer{store: session.NewLoggingStore(store, nil), cfgRef: cfg, autoTitleProviderFactory: func(key string) (core.Provider, error) { t.Fatal("unexpected provider call"); return nil, nil }}
}

func postRefresh(s *serveServer, body string, linked bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+refreshID+"/title/refresh", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if linked {
		req = linkeddevices.WithDevicePrincipal(req, linkeddevices.DevicePrincipal{DeviceID: "peer", Scope: linkeddevices.ScopeWebV1})
	}
	w := httptest.NewRecorder()
	s.handleSessionByID(w, req)
	return w
}

const completedTitle = `{"response_id":"resp_title"}`

func TestSessionTitleRefresh(t *testing.T) {
	s, store := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	ctx := context.Background()
	before, _ := store.Get(ctx, refreshID)
	provider := mockprovider.NewMockProvider("title").AddTextResponse(refreshResult)
	s.autoTitleProviderFactory = func(key string) (core.Provider, error) {
		if key != "mock" {
			t.Fatalf("provider %q", key)
		}
		return provider, nil
	}
	if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":true`) {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	// A different Web process has no memory of the previous request.
	s = &serveServer{store: store, cfgRef: s.cfgRef, autoTitleProviderFactory: s.autoTitleProviderFactory}
	if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
		t.Fatalf("duplicate: %d %s", w.Code, w.Body.String())
	}
	if provider.CurrentTurn() != 1 {
		t.Fatalf("provider turns: %d", provider.CurrentTurn())
	}
	prompt := core.MessageText(provider.RecordedRequests()[0].Messages[1])
	for _, text := range []string{"coastal train", "Back home", "21:00"} {
		if !strings.Contains(prompt, text) {
			t.Errorf("missing %q from %s", text, prompt)
		}
	}
	for _, text := range []string{"GitHub", "private tool", "Earlier request", "internal nudge"} {
		if strings.Contains(prompt, text) {
			t.Errorf("unexpected %q in %s", text, prompt)
		}
	}
	after, err := store.Get(ctx, refreshID)
	if err != nil || after.GeneratedShortTitle != "Coastal train times" || after.TitleBasisMsgSeq <= before.TitleBasisMsgSeq || !before.UpdatedAt.Equal(after.UpdatedAt) || !s.webSessionEntryFromSession(after).TitleGenerated {
		t.Fatalf("title metadata: %+v %v", after, err)
	}
}

func TestSessionTitleRefreshProvenance(t *testing.T) {
	s := &serveServer{}
	for _, source := range []session.SessionTitleSource{session.TitleSourceNone, session.TitleSourceUser, session.TitleSourceGenerated} {
		want := source == session.TitleSourceGenerated
		summary := session.SessionSummary{GeneratedShortTitle: "Trains", TitleSource: source}
		row := &session.Session{GeneratedShortTitle: "Trains", TitleSource: source}
		if s.webSessionEntryFromSummary(summary).TitleGenerated != want || s.webSessionEntryFromSession(row).TitleGenerated != want {
			t.Errorf("wrong projection for %q", source)
		}
	}
}

func TestSessionTitleRefreshConditions(t *testing.T) {
	s, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	for method, code := range map[string]int{http.MethodGet: 405, http.MethodPost: 415} {
		w := httptest.NewRecorder()
		s.handleSessionByID(w, httptest.NewRequest(method, "/v1/sessions/"+refreshID+"/title/refresh", nil))
		if w.Code != code || (code == 405 && w.Header().Get("Allow") != "POST") {
			t.Errorf("%s: %d %s", method, w.Code, w.Body.String())
		}
	}
	if w := postRefresh(s, completedTitle, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := postRefresh(s, `{}`, false); w.Code != 400 {
		t.Fatal(w.Code)
	}
	for _, body := range []string{`{"response_id":"old"}`, `{"response_id":"resp_title","agent":"other"}`, `{"response_id":"resp_title","project_id":"other"}`} {
		if w := postRefresh(s, body, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	s.cfgRef.Serve.AutoTitle = false
	one, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 1)
	failed, _ := titleRefreshFixture(t, session.ResponseRunFailed, 2)
	for _, server := range []*serveServer{s, one, failed} {
		if w := postRefresh(server, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestSessionTitleRefreshStaleResults(t *testing.T) {
	for _, change := range []string{"manual", "archived", "new message", "another title", "busy", "abstain"} {
		t.Run(change, func(t *testing.T) {
			s, store := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
			ctx := context.Background()
			provider := mockprovider.NewMockProvider("title")
			s.autoTitleProviderFactory = func(string) (core.Provider, error) {
				current, err := store.Get(ctx, refreshID)
				if err != nil {
					t.Fatal(err)
				}
				switch change {
				case "manual":
					current.Name = "My name"
				case "archived":
					current.Archived = true
				case "new message":
					addTitleRefineMessage(t, store, refreshID, core.UserText("new work"))
				case "another title":
					current.GeneratedShortTitle = "Concurrent refinement"
				case "busy":
					_, err = store.AdmitResponseRun(ctx, session.ResponseRunAdmission{SessionID: refreshID, ResponseID: "next", OwnerInstanceID: "web", RunEpoch: 2, StartedAt: time.Now(), LeaseDuration: time.Minute})
				case "abstain":
					return provider.AddTextResponse(`{"confidence":0}`), nil
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
				return provider.AddTextResponse(refreshResult), nil
			}
			for range 2 {
				if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
					t.Fatal(w.Code, w.Body.String())
				}
			}
			got, _ := store.Get(ctx, refreshID)
			if provider.CurrentTurn() != 1 || got.GeneratedShortTitle == "Coastal train times" || (change == "manual" && got.Name != "My name") {
				t.Fatalf("turns %d name %q title %q", provider.CurrentTurn(), got.Name, got.GeneratedShortTitle)
			}
		})
	}
}

func TestSessionTitleRefreshConcurrentClients(t *testing.T) {
	s, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	provider := newGatedFirstTurnProvider(mockprovider.NewMockProvider("title").AddTextResponse(refreshResult))
	s.autoTitleProviderFactory = func(string) (core.Provider, error) { return provider, nil }
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postRefresh(s, completedTitle, false) }()
	select {
	case <-provider.entered:
	case <-time.After(3 * time.Second):
		close(provider.release)
		t.Fatal("refresh did not reach the model")
	}
	second := postRefresh(s, completedTitle, false)
	close(provider.release)
	winner := <-first
	if provider.CurrentTurn() != 1 || !strings.Contains(winner.Body.String(), `"updated":true`) || !strings.Contains(second.Body.String(), `"updated":false`) {
		t.Fatalf("turns %d: %s / %s", provider.CurrentTurn(), winner.Body.String(), second.Body.String())
	}
}

func TestSessionTitleRefreshOptions(t *testing.T) {
	s, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 1)
	for _, field := range []string{`"lookback_hours":0`, `"lookback_hours":169`, `"lookback_hours":null`, `"max_turns":-1`, `"max_turns":21`, `"min_new_turns":0`, `"min_new_turns":1.5`, `"max_turns":"10"`, `"other":5`} {
		if w := postRefresh(s, `{"response_id":"resp_title",`+field+`}`, false); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", field, w.Code, w.Body.String())
		}
	}
	if w := postRefresh(s, `{"response_id":"resp_title","lookback_hours":168,"max_turns":1,"min_new_turns":20}`, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestSessionTitleRefreshWindow(t *testing.T) {
	const window = `"lookback_hours":5,"max_turns":10,"min_new_turns":2`
	for _, tc := range []struct {
		name, options string
		oldAge, age   time.Duration
		count         int
		wantFirst     string
	}{
		{"first turn after idle", window, 6 * time.Hour, time.Minute, 1, "question-01"},
		{"exact idle threshold", window, 5*time.Hour + time.Minute, time.Minute, 1, "question-01"},
		{"active single turn", window, time.Hour, time.Minute, 1, ""},
		{"stale tab", window, 24 * time.Hour, 7 * time.Hour, 2, ""},
		{"ten newest turns", window, 24 * time.Hour, time.Minute, 12, "question-03"},
		{"recent context before basis", window, time.Hour, time.Minute, 2, "previous topic"},
		{"cadence independent of context", `"max_turns":1,"min_new_turns":3`, time.Hour, time.Minute, 3, "question-03"},
		{"raise threshold", `"max_turns":1,"min_new_turns":3`, time.Hour, time.Minute, 2, ""},
		{"one prompt override", `"min_new_turns":1,"max_turns":1`, time.Hour, time.Minute, 1, "question-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTitleRefineTestStore(t, refreshID)
			ctx := context.Background()
			now := time.Now()
			add := func(msg core.Message, age time.Duration) int {
				m := session.NewMessage(refreshID, msg, -1)
				m.CreatedAt = now.Add(-age)
				if err := store.AddMessage(ctx, refreshID, m); err != nil {
					t.Fatal(err)
				}
				return m.Sequence
			}
			add(core.UserText("previous topic"), tc.oldAge)
			basis := add(core.AssistantText("previous answer"), tc.oldAge)
			// Deliberately generated just now: idleness is about activity, not title age.
			if err := store.UpdateGeneratedTitle(ctx, refreshID, "Old topic", "The original topic of discussion", now, basis); err != nil {
				t.Fatal(err)
			}
			s := completeTitleFixture(t, store, session.ResponseRunCompleted, func() {
				for i := 1; i <= tc.count; i++ {
					add(core.UserText(fmt.Sprintf("question-%02d", i)), tc.age)
					add(core.AssistantText("transient progress"), tc.age)
					add(core.AssistantText(fmt.Sprintf("answer-%02d", i)), tc.age)
				}
			})
			model := mockprovider.NewMockProvider("title").AddTextResponse(refreshResult)
			s.autoTitleProviderFactory = func(string) (core.Provider, error) { return model, nil }
			body := `{"response_id":"resp_title",` + tc.options + `}`
			w := postRefresh(s, body, false)
			if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprintf(`"updated":%t`, tc.wantFirst != "")) {
				t.Fatal(w.Code, w.Body.String())
			}
			if tc.wantFirst == "" {
				if model.CurrentTurn() != 0 {
					t.Fatal("ineligible turn reached model")
				}
				return
			}
			prompt := core.MessageText(model.RecordedRequests()[0].Messages[1])
			_, excerpt, _ := strings.Cut(prompt, "Conversation slice:\n")
			if !strings.HasPrefix(excerpt, "user: "+tc.wantFirst+"\n") || !strings.HasSuffix(excerpt, fmt.Sprintf("assistant: answer-%02d", tc.count)) || strings.Contains(excerpt, "transient progress") {
				t.Errorf("unexpected excerpt: %s", excerpt)
			}
			if tc.count == 12 && strings.Count(excerpt, "question-") != 10 {
				t.Error(excerpt)
			}
		})
	}
}

func TestSessionTitleRefreshVisibleText(t *testing.T) {
	for _, tc := range []string{"expanded", "embedded file", "hidden", "compaction", "non-text reply", "media only", "notifications"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			store := newServeAutoTitleTestStore(t, refreshID)
			rows, err := store.GetMessages(ctx, refreshID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateGeneratedTitle(ctx, refreshID, "Old title", "Original cache question", time.Now(), rows[len(rows)-1].Sequence); err != nil {
				t.Fatal(err)
			}
			s := completeTitleFixture(t, store, session.ResponseRunCompleted, func() {
				add := func(m core.Message) { addTitleRefineMessage(t, store, refreshID, m) }
				add(core.ExpandedUserText("Find trains", "private voice wrapper"))
				add(core.AssistantText("Where to?"))
				switch tc {
				case "hidden":
					for range 18 {
						add(core.StallGuardNudgeText("private nudge"))
						add(core.GoalSteeringText("private goal"))
					}
				case "notifications":
					add(core.JobNotificationText("private job", core.JobNotificationProvenance{}))
					for _, marker := range []core.PartType{core.PartPathNote, core.PartPlatformContext, core.PartConversationStart} {
						add(core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: marker}, {Type: core.PartText, Text: "private context"}}})
					}
					add(core.AssistantText("Noted"))
					return
				case "compaction":
					compacted := []session.Message{
						*session.NewMessage(refreshID, core.UserText("[Context Compaction]\nprivate summary"), -1),
						*session.NewMessage(refreshID, core.AssistantText(engine.CompactionAckText), -1),
					}
					if err := store.CompactMessages(ctx, refreshID, compacted); err != nil {
						t.Fatal(err)
					}
				case "media only":
					add(core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartFile, Text: "private file"}}})
					add(core.AssistantText("File received"))
					return
				}
				m := core.UserText("Go home")
				if tc == "embedded file" {
					m = core.UserText("Go home\n\n---\n**Attached files:** private file contents")
				}
				m.Parts = append(m.Parts, core.UserPromptPart("", "private eager file"))
				add(m)
				add(core.AssistantText("Catch the 8pm train"))
				if tc == "non-text reply" {
					add(core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartFile, Text: "private file"}}})
					add(core.AssistantText(" \n\t"))
				}
			})
			model := mockprovider.NewMockProvider("title").AddTextResponse(refreshResult)
			s.autoTitleProviderFactory = func(string) (core.Provider, error) { return model, nil }
			w := postRefresh(s, completedTitle, false)
			want := 1
			if tc == "media only" || tc == "notifications" {
				want = 0
			}
			if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprintf(`"updated":%t`, want == 1)) || model.CurrentTurn() != want {
				t.Fatalf("%d %s, turns %d", w.Code, w.Body.String(), model.CurrentTurn())
			}
			if want == 0 {
				return
			}
			prompt := core.MessageText(model.RecordedRequests()[0].Messages[1])
			_, excerpt, _ := strings.Cut(prompt, "Conversation slice:\n")
			if excerpt != "user: Find trains\nassistant: Where to?\nuser: Go home\nassistant: Catch the 8pm train" {
				t.Errorf("got %q", excerpt)
			}
		})
	}
}
