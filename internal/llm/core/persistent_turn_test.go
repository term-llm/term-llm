package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestPersistentTurnCannotSurviveARequestCheckpoint(t *testing.T) {
	req := Request{Persistent: NewPersistentTurn(), Model: "fixture"}
	if err := ValidatePersistentRequest(req); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(Continuation{Request: req})
	if err != nil {
		t.Fatal(err)
	}
	var restored Continuation
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Request.Persistent != nil || restored.Request.Model != req.Model {
		t.Fatalf("checkpoint inherited persistent activation: %+v", restored.Request)
	}
	for _, bad := range []Request{
		{Persistent: &PersistentTurn{}},
		{Persistent: req.Persistent, Ephemeral: true},
		{Persistent: req.Persistent, Resume: &restored},
		{Persistent: req.Persistent, ReasoningEffort: " high "},
		{Persistent: req.Persistent, Tools: []ToolSpec{PersistentClockSpec()}},
		{Persistent: req.Persistent, ToolMap: map[string]string{"other": PersistentClockName}},
	} {
		if err := ValidatePersistentRequest(bad); err == nil {
			t.Fatalf("admitted incompatible request: %+v", bad)
		}
	}
}

func TestPersistentTurnRespectsShorterParentAndDoesNotRenew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		turn := NewPersistentTurn()
		deadline := turn.Deadline()
		parent, cancelParent := context.WithTimeout(context.Background(), time.Second)
		defer cancelParent()
		if deadline, _ := parent.Deadline(); !NewPersistentTurnForContext(parent).Deadline().Equal(deadline) {
			t.Fatal("model would be shown a longer deadline than the caller allows")
		}
		ctx, cancel := turn.WithDeadline(parent)
		defer cancel()
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) || !time.Now().Before(deadline) {
			t.Fatalf("shorter deadline overridden: %v at %s", context.Cause(ctx), time.Now())
		}
		time.Sleep(time.Until(deadline)) // virtual time
		if err := ValidatePersistentRequest(Request{Persistent: turn}); !errors.Is(err, ErrPersistentDeadlineExceeded) || !turn.Deadline().Equal(deadline) {
			t.Fatalf("expired state was renewed or admitted: deadline %s, error %v", turn.Deadline(), err)
		}
	})
}
