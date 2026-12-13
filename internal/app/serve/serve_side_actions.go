package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/sideweb"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/sidequestion"
)

var (
	errSideLinked     = errors.New("side actions are unavailable on linked devices")
	errSideRunChanged = errors.New("main is not running or has changed; nothing was sent")
)

func (s *serveServer) prepareSideAction(r *http.Request, id string, input *sideQuestionStart) error {
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		if input.Action == "" {
			return nil
		}
		return errSideLinked
	}
	if input.Action == "" {
		input.Action = sideweb.Instruction(input.Question)
	}
	if input.Action == "" {
		return nil
	}
	input.Request = session.ContextWithNotificationOrigin(r.Context(), s.notifications.Origin(s, r, isFirstPartyUIResponseRequest(r)))
	switch input.Action {
	case sidequestion.ActionStart:
		if _, err := s.planSideSession(input.Request, id, ""); err != nil {
			return err
		}
		input.Execute = func(ctx context.Context, p *sidequestion.Proposal) (*sidequestion.Receipt, error) {
			newID, err := s.startSideNewSession(ctx, id, p.Title, p.Text)
			if err != nil {
				return nil, fmt.Errorf("start new session: %w", err)
			}
			return &sidequestion.Receipt{Action: sidequestion.ActionStart, Status: "started", Text: p.Title, SessionID: newID}, nil
		}
	case sidequestion.ActionNotify:
		run := s.ensureResponseRuns().activeRun(id)
		if run == nil || input.ExpectedResponseID != run.id {
			return errSideRunChanged
		}
		input.Execute = func(ctx context.Context, p *sidequestion.Proposal) (*sidequestion.Receipt, error) {
			return s.notifySideMain(ctx, id, run, p.Text)
		}
	default:
		return errors.New("unknown side action")
	}
	return nil
}

func (s *serveServer) notifySideMain(ctx context.Context, id string, run *responseRun, text string) (*sidequestion.Receipt, error) {
	receipt := &sidequestion.Receipt{Action: sidequestion.ActionNotify, Status: "failed", Text: text}
	rt, ok := s.sessionMgr.Get(id)
	if !ok {
		return receipt, nil
	}
	message := core.UserText("Via /side: " + text)
	s.authors.Stamp(ctx, s.store, &message)
	steeringID := session.NewID()
	var err error
	owned := s.responseRuns.withExpectedActiveRun(id, run.id, run.runEpoch, func() {
		rt.interruptMu.Lock()
		ready := rt.activeInterrupt != nil && rt.activeInterrupt.responseRun == run
		rt.interruptMu.Unlock()
		if !ready {
			err = errSteeringRunFinished
			return
		}
		child := s.ensureChildRuns().lookup(id)
		if child != nil {
			child.recordIntervention(steeringID, core.MessageText(message))
		}
		_, _, err = rt.InterruptMessage(ctx, message, core.MessageText(message), steeringID, nil, interruptDeliverySteer)
		if err != nil && child != nil {
			child.rejectIntervention(steeringID)
		}
	})
	if !owned || errors.Is(err, errSteeringRunFinished) {
		return receipt, nil
	}
	if err != nil {
		return nil, fmt.Errorf("notify main: %w", err)
	}
	receipt.SteeringID, receipt.Status = steeringID, "queued"
	s.publishEvent(serveEventInput{Type: serveEventSessionRuntimeChanged, SessionID: id})
	return receipt, nil
}
