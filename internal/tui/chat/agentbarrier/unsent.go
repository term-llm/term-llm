package agentbarrier

import (
	"context"
	"slices"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

// No-store sessions use the same recovery UI but never put parked messages
// back into the runnable engine queue. The manager survives view changes.
type Unsent struct {
	mu   sync.Mutex
	rows map[string][]session.PendingSteering
}

func (s *Unsent) Keep(id string, entries []engine.QueuedSteering) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range entries {
		if !entry.Origin.EligibleForRush() || slices.ContainsFunc(s.rows[id], func(row session.PendingSteering) bool { return row.ID == entry.ID }) {
			continue
		}
		if s.rows == nil {
			s.rows = make(map[string][]session.PendingSteering)
		}
		s.rows[id] = append(s.rows[id], runpkg.PendingSteeringRow(id, entry))
	}
}

func (s *Unsent) List(id string) []session.PendingSteering {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rows[id])
}

func (s *Unsent) Delete(id, entryID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.rows[id]) != 0 {
		s.rows[id] = slices.DeleteFunc(s.rows[id], func(row session.PendingSteering) bool { return row.ID == entryID })
	}
}

// QueueSteering saves the input before exposing it to an engine boundary.
func QueueSteering(eng *engine.Engine, store session.Store, id string, entry engine.QueuedSteering) engine.SteeringQueueStatus {
	entry.Message.ClientMessageID = entry.ID
	pending, durable := session.AsPendingSteeringStore(store)
	if durable {
		ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
		defer cancel()
		if err := pending.SavePendingSteering(ctx, runpkg.PendingSteeringRow(id, entry)); err != nil {
			return engine.SteeringQueueRunFinished
		}
		_, status := eng.QueueSteeringWithStatus(entry)
		if status == engine.SteeringQueueRunFinished {
			_ = pending.DeletePendingSteering(ctx, id, entry.ID)
		}
		return status
	}
	_, status := eng.QueueSteeringWithStatus(entry)
	return status
}
