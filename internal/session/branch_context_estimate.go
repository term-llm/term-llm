package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session/branchtree"
	"github.com/term-llm/term-llm/internal/session/cacherouting"
	"github.com/term-llm/term-llm/internal/session/modelevidence"
)

func (s *SQLiteStore) IsBranchParentAtForkTip(ctx context.Context, childSessionID string) (bool, error) {
	if s == nil || !s.hasSessionBranches || strings.TrimSpace(childSessionID) == "" {
		return false, nil
	}
	return branchtree.IsBranchParentAtForkTip(ctx, s.queryDB(), strings.TrimSpace(childSessionID), s.hasMessageCompactionTail)
}

func (s *SQLiteStore) finalizeBranchTranscript(ctx context.Context, q branchtree.QueryExecer, sourceID, childID string, anchorSequence, parentCompactionSeq int, preserveCompactionTail bool) error {
	if s.hasCacheRoutingID && (parentCompactionSeq < 0 || preserveCompactionTail) {
		if _, err := q.ExecContext(ctx, cacherouting.InheritSQL, sourceID, childID); err != nil {
			return fmt.Errorf("inherit branch cache routing ID: %w", err)
		}
	}
	if err := s.recomputeTranscriptMetadata(ctx, q, childID, true); err != nil {
		return err
	}
	var cols []string
	if s.hasLastTotalTokens {
		cols = modelevidence.ContextEstimateColumns(s.hasLastTotalTokens, s.hasLastMessageCount, s.hasLastContextWindow)
	}
	return branchtree.InheritTipState(ctx, q, sourceID, childID, anchorSequence, parentCompactionSeq, preserveCompactionTail, s.hasMessageCompactionTail, cols, func(err error) {
		runtimeoutput.Warn("branch provider state inheritance skipped", "source", sourceID, "child", childID, "error", err)
	})
}
