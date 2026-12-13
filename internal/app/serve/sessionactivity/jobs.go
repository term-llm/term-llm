package sessionactivity

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
)

func activityRuns(ctx context.Context, source *servejobs.Reader, ref jobReference) ([]servejobs.Run, bool, error) {
	if ref.RunID != "" {
		run, err := source.ReadRun(ctx, ref.RunID, true)
		if err != nil {
			return nil, false, err
		}
		if run.ID != ref.RunID || run.JobID != ref.JobID {
			return nil, false, fmt.Errorf("activity run membership mismatch")
		}
		return []servejobs.Run{run}, false, nil
	}
	// Only provenance-established legacy results reach this branch with a job id
	// alone. Exact run references above MUST NOT use it or reveal sibling
	// executions, and a pruned job simply lists zero runs.
	runs, total, err := source.RunSummaries(ctx, ref.JobID, maxActivityRuns, 0)
	return runs, total > len(runs), err
}

func activityJobPlaceholder(ref jobReference) ActivityJobRun {
	title := "Queued job"
	if validActivityID(ref.Agent) {
		title = strings.ToUpper(ref.Agent[:1]) + ref.Agent[1:] + " task"
	}
	if ref.Title != "" {
		title = ref.Title
	}
	return ActivityJobRun{JobID: ref.JobID, RunID: ref.RunID, Title: title, Status: "unknown"}
}

func (s Handler) projectActivityJobRun(ctx context.Context, source *servejobs.Reader, ref jobReference, run servejobs.Run) ActivityJobRun {
	item := activityJobPlaceholder(ref)
	item.RunID = run.ID
	item.Status = string(run.Status)
	if run.StartedAt != nil {
		item.StartedAt = run.StartedAt.UnixMilli()
	}
	if run.FinishedAt != nil {
		item.EndedAt = run.FinishedAt.UnixMilli()
	}
	// A remote jobs server's session id is not a route on this server. Even local
	// ids must exist in our store before becoming a native navigation target.
	if source.Local() && run.SessionID != "" {
		if stored, err := s.Store.Get(ctx, run.SessionID); err == nil && stored != nil {
			item.SessionID = stored.ID
			item.Model = stored.Model
		}
	}
	return item
}

func (s Handler) collectActivityJobs(ctx context.Context, refs []jobReference, snapshot *SessionActivityResponse) {
	source := servejobs.NewReader(s.Jobs)
	if source != nil {
		snapshot.JobsAvailability = "available"
	}
	seen := make(map[string]bool)
	for _, ref := range refs {
		if len(snapshot.Jobs) >= maxActivityRuns {
			snapshot.JobsPartial = true
			break
		}
		if source == nil {
			snapshot.Jobs = append(snapshot.Jobs, activityJobPlaceholder(ref))
			snapshot.JobsPartial = true
			continue
		}
		runs, partial, err := activityRuns(ctx, source, ref)
		if err != nil {
			if errors.Is(err, servejobs.ErrReadNotFound) {
				// Retention removed this run, or the whole ephemeral job. Omit the
				// expired reference and keep the rest of the snapshot authoritative.
				continue
			}
			snapshot.JobsAvailability = "unavailable"
			snapshot.JobsPartial = true
			snapshot.Jobs = append(snapshot.Jobs, activityJobPlaceholder(ref))
			continue
		}
		snapshot.JobsPartial = snapshot.JobsPartial || partial
		if len(runs) == 0 {
			// A job-scope reference whose job and runs are both gone. Omit it
			// rather than inventing an unknown row or a partial snapshot.
			continue
		}
		matched := false
		for _, run := range runs {
			if run.JobID != ref.JobID || !validActivityID(run.ID) {
				snapshot.JobsPartial = true
				continue
			}
			matched = true
			if seen[run.ID] {
				continue
			}
			seen[run.ID] = true
			if len(snapshot.Jobs) >= maxActivityRuns {
				snapshot.JobsPartial = true
				break
			}
			snapshot.Jobs = append(snapshot.Jobs, s.projectActivityJobRun(ctx, source, ref, run))
		}
		if !matched && len(runs) > 0 && len(snapshot.Jobs) < maxActivityRuns {
			snapshot.Jobs = append(snapshot.Jobs, activityJobPlaceholder(ref))
		}
	}
	sort.SliceStable(snapshot.Jobs, func(i, j int) bool {
		a, b := snapshot.Jobs[i], snapshot.Jobs[j]
		if a.JobID == b.JobID {
			return a.RunID < b.RunID
		}
		return a.JobID < b.JobID
	})
}
