package session

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/session/recall"
)

func TestRecallLegacyStoreKeepsCurrentChatOnly(t *testing.T) {
	db := authorV68Fixture(t)
	if _, err := db.Exec(`UPDATE sessions SET agent='operator', mode='chat', origin='tui', compaction_seq=1, compaction_count=1 WHERE id='legacy';
UPDATE messages SET parts='[{"type":"text","text":"preserve me"}]' WHERE session_id='legacy';
INSERT INTO messages(session_id,role,parts,text_content,sequence) VALUES('legacy','assistant','[{"type":"text","text":"after"}]','after',1);
PRAGMA query_only=ON`); err != nil {
		t.Fatal(err)
	}
	store := &SQLiteStore{db: db, cfg: Config{Path: ":memory:", ReadOnly: true}}
	store.probeSessionColumns()
	store.probeMessageColumns()
	a := recall.Access{SessionID: "legacy", HistoryAgent: "operator"}
	caps, err := store.RecallCapabilities(t.Context(), a)
	if err != nil || !caps.Current || caps.History {
		t.Fatalf("v68 capabilities: %+v, %v", caps, err)
	}
	data, err := store.Recall(t.Context(), a, recall.Request{Tool: recall.Read})
	if err != nil || !strings.Contains(string(data), "preserve me") {
		t.Fatalf("v68 current read: %s, %v", data, err)
	}
}
