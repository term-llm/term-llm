package ask

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

func TestPendingAssistantCompaction(t *testing.T) {
	testutil.CheckStreamingCompaction(t, func(store session.Store, sess *session.Session) testutil.StreamingCompactionCallbacks {
		p := &AssistantPersistence{store: store, sess: sess}
		start := time.Now()
		return testutil.StreamingCompactionCallbacks{
			Snapshot: newAskAssistantSnapshotCallback(p, &start),
			Compact:  newAskCompactionCallback(p, store, &sess, CompactionHooks{}),
			Finish:   newAskResponseCompletedCallback(p, &start),
		}
	})
}
