package wire

import (
	"slices"

	"github.com/term-llm/term-llm/internal/session"
)

func hiddenCompactionCopy(item session.TranscriptIndexItem) bool {
	return item.Flags&session.TranscriptFlagCompactionTail != 0
}

// startsTranscriptTurn reports whether a row opens a turn the reader can see.
// A compaction saves hidden copies of the turns it keeps; counting those could
// fill the whole startup window with rows that never render.
func startsTranscriptTurn(item session.TranscriptIndexItem) bool {
	return item.Role == "user" && !hiddenCompactionCopy(item)
}

// LatestTranscriptTurns returns the first row of each of the last limit turns,
// oldest first. Rows before the first user message count as a turn.
func LatestTranscriptTurns(items []session.TranscriptIndexItem, limit int) []int64 {
	anchors := make([]int64, 0, limit)
	for ordinal := len(items) - 1; ordinal >= 0 && len(anchors) < limit; ordinal-- {
		if ordinal == 0 || startsTranscriptTurn(items[ordinal]) {
			anchors = append(anchors, items[ordinal].ID)
		}
	}
	slices.Reverse(anchors)
	return anchors
}

// ExpandTranscriptTurnRanges covers every turn holding a requested row. It
// keeps only one marker per hidden compaction run. At the transcript tip this
// must be the last non-developer copy, which can be the durable undo/redo head.
func ExpandTranscriptTurnRanges(items []session.TranscriptIndexItem, requested []int64) []session.TranscriptRange {
	requestedSet := make(map[int64]struct{}, len(requested))
	for _, id := range requested {
		requestedSet[id] = struct{}{}
	}
	ranges := make([]session.TranscriptRange, 0, len(requested))
	covered := -1 // Last ordinal in ranges, so neighbouring rows share one range.
	for start := 0; start < len(items); {
		end := start + 1
		for end < len(items) && !startsTranscriptTurn(items[end]) {
			end++
		}
		selected := slices.ContainsFunc(items[start:end], func(item session.TranscriptIndexItem) bool {
			_, ok := requestedSet[item.ID]
			return ok
		})
		for ordinal := start; selected && ordinal < end; {
			marker := ordinal
			ordinal++
			if hiddenCompactionCopy(items[marker]) {
				latest := marker
				for ordinal < end && hiddenCompactionCopy(items[ordinal]) {
					if items[ordinal].Role != "developer" {
						latest = ordinal
					}
					ordinal++
				}
				if ordinal == len(items) {
					marker = latest
				}
			}
			item := items[marker]
			if len(ranges) == 0 || covered != marker-1 {
				ranges = append(ranges, session.TranscriptRange{StartSeq: item.Seq, StartID: item.ID})
			}
			last := &ranges[len(ranges)-1]
			last.EndSeq, last.EndID = item.Seq, item.ID
			covered = marker
		}
		start = end
	}
	return ranges
}

// TrimCompactionCopies keeps only the marker for a hidden duplicate in a
// freshly loaded projection. Preserve provider-only rows for visibility filtering.
func TrimCompactionCopies(messages []session.Message) {
	for i := range messages {
		m := &messages[i]
		if m.CompactionTail && m.Role != "developer" && !m.IsHiddenHarnessPrompt() {
			m.Parts = nil
			m.TextContent = ""
		}
	}
}
