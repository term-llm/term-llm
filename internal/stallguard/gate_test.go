package stallguard

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/llm/engine"
	planpkg "github.com/term-llm/term-llm/internal/plan"
)

type fakeBackend func(context.Context, classify.Request) (*classify.Response, error)

func (f fakeBackend) Classify(ctx context.Context, r classify.Request) (*classify.Response, error) {
	return f(ctx, r)
}
func (f fakeBackend) ListModels(context.Context) (*classify.ModelsResponse, error) { return nil, nil }

func TestGateRequestAndStateCaps(t *testing.T) {
	steps := make([]string, planpkg.MaxSteps+1)
	for i := range steps {
		steps[i] = strings.Repeat("ö", planpkg.MaxStepRunes+1)
	}
	r := engine.StopReview{
		UserRequest: strings.Repeat("α", 1500) + "omit-user-tail", FinalText: "omit-assistant-prefix" + strings.Repeat("界", 1500),
		ToolsThisRun: 7, LastToolName: "shell", LastToolError: true, OpenPlanSteps: steps, Threshold: 0.2,
	}
	backend := fakeBackend(func(ctx context.Context, req classify.Request) (*classify.Response, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("classifier context has no deadline")
		}
		if err := req.Validate(); err != nil {
			t.Fatal(err)
		}
		q := req.Questions["turn_complete"]
		if req.Model != "test-classifier" || len(req.Questions) != 1 || q.Type != classify.TypeNoul || len(req.Images) != 0 {
			t.Fatalf("bad request: %+v", req)
		}
		var criteria map[string]string
		if err := json.Unmarshal(q.Criteria, &criteria); err != nil || len(criteria) != 2 || criteria["false"] == "" || criteria["true"] == "" {
			t.Fatalf("criteria = %+v, err = %v", criteria, err)
		}
		var s reviewState
		if err := json.Unmarshal(req.State, &s); err != nil {
			t.Fatal(err)
		}
		if s.UserRequest != strings.Repeat("α", 1500) || s.FinalText != strings.Repeat("界", 1500) || s.FinalTextChars != utf8.RuneCountInString(r.FinalText) ||
			s.ToolsThisRun != 7 || s.LastTool != (toolState{Name: "shell", Error: true}) || len(s.OpenPlanSteps) != planpkg.MaxSteps || s.OpenPlanSteps[0] != strings.Repeat("ö", planpkg.MaxStepRunes) {
			t.Fatalf("bad review state: %+v", s)
		}
		return answerResponse(0.1), nil
	})
	g := New(func() (classify.Backend, error) { return backend, nil }, "test-classifier", time.Second)
	if got, detail := g.ReviewStop(context.Background(), r); !got || !strings.Contains(detail, "0.1") {
		t.Fatalf("got %v (%s), wanted continue and probability", got, detail)
	}
}

func answerResponse(p float64) *classify.Response {
	return &classify.Response{Model: "test-classifier", Answers: map[string]classify.Answer{questionID: {Type: classify.TypeNoul, Noul: &p}}}
}

func TestGateThresholdAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold float64
		response  *classify.Response
		err       error
		continue_ bool
	}{
		{"zero includes zero", 0, answerResponse(0), nil, true},
		{"zero rejects positive", 0, answerResponse(0.01), nil, false},
		{"equal threshold", 0.2, answerResponse(0.2), nil, true},
		{"over threshold", 0.2, answerResponse(0.21), nil, false},
		{"one includes one", 1, answerResponse(1), nil, true},
		{"missing answer", 1, &classify.Response{Answers: map[string]classify.Answer{}}, nil, false},
		{"missing probability", 1, &classify.Response{Answers: map[string]classify.Answer{questionID: {Type: classify.TypeNoul}}}, nil, false},
		{"out of range", 1, answerResponse(-1), nil, false},
		{"NaN", 1, answerResponse(math.NaN()), nil, false},
		{"nil response", 1, nil, nil, false},
		{"error with answer", 1, answerResponse(0), errors.New("sensitive evidence"), false},
		{"classifier timeout", 1, nil, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New(func() (classify.Backend, error) {
				return fakeBackend(func(context.Context, classify.Request) (*classify.Response, error) { return tc.response, tc.err }), nil
			}, "test-classifier", time.Second)
			if got, detail := g.ReviewStop(context.Background(), engine.StopReview{Threshold: tc.threshold}); got != tc.continue_ || strings.Contains(detail, "sensitive evidence") {
				t.Fatalf("got continue=%v (%s), want %v", got, detail, tc.continue_)
			}
		})
	}
}

func TestGateTimeoutAndLazyOpening(t *testing.T) {
	finishOpen := make(chan struct{})
	defer close(finishOpen)
	opens := make(chan struct{}, 1)
	g := New(func() (classify.Backend, error) {
		opens <- struct{}{}
		<-finishOpen
		return nil, errors.New("opening failed")
	}, "test-classifier", time.Millisecond)
	select {
	case <-opens:
		t.Fatal("opener ran eagerly")
	default:
	}
	for range 2 {
		if got, detail := g.ReviewStop(context.Background(), engine.StopReview{Threshold: 1}); got || !strings.Contains(detail, "deadline") {
			t.Fatalf("blocking opener: got %v (%s), want deadline/stop", got, detail)
		}
	}
	select {
	case <-opens:
	case <-time.After(time.Second):
		t.Fatal("lazy opener never ran")
	}
	g = New(func() (classify.Backend, error) {
		return fakeBackend(func(ctx context.Context, _ classify.Request) (*classify.Response, error) {
			<-ctx.Done()
			return answerResponse(0), nil // A late response cannot cause a nudge.
		}), nil
	}, "test-classifier", time.Millisecond)
	if got, detail := g.ReviewStop(context.Background(), engine.StopReview{Threshold: 1}); got || !strings.Contains(detail, "deadline") {
		t.Fatalf("late response: got %v (%s), want deadline/stop", got, detail)
	}
}
