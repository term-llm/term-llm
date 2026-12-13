package gitcommit

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	maxRecoveryTotalHunks = 64
	maxRecoveryTotalPatch = 480 << 10
	maxRecoverySummary    = 6 << 10
	maxRecoveryLosses     = 16
)

type recoveryResolution struct {
	src        Recovery
	result     *Recovery
	opts       RecoveryOptions
	previous   map[string]RecoveryHunk
	applied    map[string]bool
	manualOnly bool
	duplicates int
	resumeAt   string
}

func newRecoveryResolution(src Recovery, result *Recovery, opts RecoveryOptions) (*recoveryResolution, error) {
	res := &recoveryResolution{src: src, result: result, opts: opts,
		previous: make(map[string]RecoveryHunk, len(src.Hunks)), applied: make(map[string]bool, len(opts.Edits)),
		manualOnly: len(opts.Edits) > 0 && strings.TrimSpace(opts.Instruction) == "",
	}
	for _, hunk := range src.Hunks {
		res.previous[hunk.ID] = hunk
	}
	if err := res.validateEdits(); err != nil {
		return nil, err
	}
	if src.State == "question" && src.QuestionCommit != "" && opts.Instruction != "" {
		res.resumeAt = src.QuestionCommit
		res.keepPreviousNotes()
	} else if !res.manualOnly && opts.Resolve == nil {
		res.keepPreviousNotes()
	}
	return res, nil
}

func (res *recoveryResolution) validateEdits() error {
	if len(res.opts.Edits) > maxRecoveryTotalHunks {
		return recoveryBlocked("Too many edited conflict hunks.")
	}
	total := 0
	for id, text := range res.opts.Edits {
		if _, ok := res.previous[id]; !ok {
			return recoveryBlocked("An edited conflict does not match the previous proposal.")
		}
		total += len(text)
		if total > maxRecoveryTotalPatch || !res.previous[id].ValidReplacement(text) {
			return recoveryBlocked("An edited conflict is too large, is not valid text, or contains conflict markers.")
		}
	}
	return nil
}

func (res *recoveryResolution) resolve(ctx context.Context, wt *recoveryWorktree, commit string, hunks []RecoveryHunk) error {
	if err := res.applyPriorResults(hunks); err != nil {
		return err
	}
	// An answer applies to the commit that asked the question. Reuse only
	// exact matches for earlier commits and never silently reinterpret them.
	if res.resumeAt != "" && commit != res.resumeAt {
		if !allRecoveryHunksResolved(hunks) {
			return recoveryBlocked("The earlier resolutions no longer match. Retry Push to review the new changes.")
		}
		return res.appendHunks(hunks)
	}
	res.resumeAt = ""
	if !res.manualOnly && res.opts.Resolve != nil {
		if err := res.askResolver(ctx, wt, commit, hunks); err != nil {
			return err
		}
	}
	if res.result.State == "" && !allRecoveryHunksResolved(hunks) {
		res.pause("manual", "Some conflicts still need a resolution. Edit the remaining hunks or give instructions for another attempt.")
	}
	return res.appendHunks(hunks)
}

func (res *recoveryResolution) applyPriorResults(hunks []RecoveryHunk) error {
	for i := range hunks {
		h := &hunks[i]
		previous, known := res.previous[h.ID]
		matches := known && matchingRecoveryHunk(*h, previous)
		if edit, edited := res.opts.Edits[h.ID]; edited {
			if !matches {
				return recoveryBlocked("An edited conflict changed while replaying earlier commits. Retry without the stale edit.")
			}
			h.Result, res.applied[h.ID] = &edit, true
		} else if matches && previous.Result != nil && h.ValidReplacement(*previous.Result) {
			copy := *previous.Result
			h.Result = &copy
		}
	}
	return nil
}

func matchingRecoveryHunk(a, b RecoveryHunk) bool {
	// Earlier revisions may change nearby context without changing the actual
	// overlap. The source position (ID) and all three sides must still match.
	return a.Commit == b.Commit && a.Path == b.Path && a.Base == b.Base && a.Local == b.Local && a.Incoming == b.Incoming
}

func (res *recoveryResolution) askResolver(ctx context.Context, wt *recoveryWorktree, commit string, hunks []RecoveryHunk) error {
	out, err := wt.git(ctx, "show", "-s", "--format=%s", commit, "--")
	if err != nil {
		return fmt.Errorf("read conflicting commit subject: %w", err)
	}
	answer, err := res.opts.Resolve(ctx, RecoveryPrompt{
		Subject: truncateRecoveryText(strings.ToValidUTF8(strings.TrimSpace(string(out)), "�"), 1024), Hunks: cloneRecoveryHunks(hunks),
		Instruction: res.resolverInstruction(), PreviousSummary: res.src.Summary, PreviousQuestion: res.src.Question,
	})
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	if err != nil {
		res.keepPreviousNotes()
		res.pause("manual", "AI couldn't resolve this commit. Edit the hunks or give instructions for another attempt.")
		return nil
	}
	if !validRecoveryAnswer(answer, hunks) {
		res.keepPreviousNotes()
		res.pause("manual", "AI returned an invalid resolution. Edit the hunks or give instructions for another attempt.")
		return nil
	}
	if answer.Question != "" {
		res.result.QuestionCommit = commit
	}
	res.applyAnswer(answer, hunks)
	if res.src.QuestionCommit == commit {
		res.opts.Instruction, res.src.Question = "", ""
	}
	return nil
}

// Preserve the user’s answer verbatim and frame it as an answer, so a resolver
// doesn't treat it as an unrelated request and repeat the same question.
func (res *recoveryResolution) resolverInstruction() string {
	const focus = "Where it applies, treat the following as the user's answer to the previous question:\n\n"
	instruction := res.opts.Instruction
	if res.src.Question != "" && strings.TrimSpace(instruction) != "" && len(instruction)+len(focus) <= 16<<10 {
		return focus + instruction
	}
	return instruction
}

func (res *recoveryResolution) applyAnswer(answer RecoveryAnswer, hunks []RecoveryHunk) {
	for i := range hunks {
		if res.applied[hunks[i].ID] {
			continue
		}
		if text, ok := answer.Results[hunks[i].ID]; ok {
			hunks[i].Result = &text
			// Do not rely solely on an empty model disclosure when the
			// replacement visibly chooses just one side or removes both.
			if len(answer.Losses) == 0 {
				res.discloseOneSidedResult(hunks[i])
			}
		}
	}
	if q := strings.TrimSpace(answer.Question); q != "" {
		// Keep only completed commits' notes in the resumable summary.
		res.result.Question, res.result.State = q, "question"
		return
	}
	res.addSummary(answer.Summary)
	res.addLosses(answer.Losses)
}

func validRecoveryAnswer(answer RecoveryAnswer, hunks []RecoveryHunk) bool {
	if len(answer.Results) > len(hunks) || len(answer.Losses) > maxRecoveryLosses ||
		!validRecoveryNote(answer.Question) || !validRecoveryNote(answer.Summary) {
		return false
	}
	for _, loss := range answer.Losses {
		if !validRecoveryNote(loss) {
			return false
		}
	}
	known := make(map[string]RecoveryHunk, len(hunks))
	for _, h := range hunks {
		known[h.ID] = h
	}
	total := 0
	for id, edit := range answer.Results {
		total += len(edit)
		if h, ok := known[id]; !ok || total > maxRecoveryPatch || !h.ValidReplacement(edit) {
			return false
		}
	}
	return true
}

func validRecoveryNote(note string) bool {
	return len(note) <= maxRecoverySummary && recoveryText(note)
}

// ValidReplacement rejects newly introduced conflict markers, not literal
// separator lines already present in this hunk (for example RST headings).
func (h RecoveryHunk) ValidReplacement(text string) bool {
	if len(text) > maxRecoveryEdit || !recoveryText(text) || containsRecoveryDiff3Marker([]byte(text)) {
		return false
	}
	var literals map[string]bool
	for line := range strings.SplitSeq(text, "\n") {
		if !isRecoveryMarker(line) {
			continue
		}
		if literals == nil {
			literals = make(map[string]bool)
			for _, original := range []string{h.Local, h.Incoming, h.Base, h.Before, h.After} {
				for old := range strings.SplitSeq(original, "\n") {
					if isRecoveryMarker(old) {
						literals[old] = true
					}
				}
			}
		}
		if !literals[line] {
			return false
		}
	}
	return true
}

func validRecoveryFile(text string) bool {
	return len(text) <= maxRecoveryBlob+maxRecoveryPatch && !containsRecoveryDiff3Marker([]byte(text))
}

func isRecoveryMarker(line string) bool {
	line = strings.TrimSpace(line)
	if len(line) < 7 || !strings.ContainsRune("<|=>", rune(line[0])) {
		return false
	}
	i := 1
	for i < len(line) && line[i] == line[0] {
		i++
	}
	return i >= 7 && (i == len(line) || line[i] == ' ' || line[i] == '\t')
}

func allRecoveryHunksResolved(hunks []RecoveryHunk) bool {
	for _, h := range hunks {
		if h.Result == nil {
			return false
		}
	}
	return true
}

// keepPending carries previously known later conflicts forward after a pause.
// Their results (including new manual edits) are only staged once their three
// sides match the next actual replay.
func (res *recoveryResolution) keepPending(commits []string) error {
	pending := make(map[string]bool, len(commits))
	for _, commit := range commits {
		pending[commit] = true
	}
	var hunks []RecoveryHunk
	for _, h := range res.src.Hunks {
		if pending[h.Commit] {
			if edit, edited := res.opts.Edits[h.ID]; edited {
				h.Result = &edit
			}
			hunks = append(hunks, h)
		}
	}
	return res.appendHunks(hunks)
}

func cloneRecoveryHunks(src []RecoveryHunk) []RecoveryHunk {
	copy := append([]RecoveryHunk(nil), src...)
	for i := range copy {
		if copy[i].Result != nil {
			text := *copy[i].Result
			copy[i].Result = &text
		}
	}
	return copy
}

func recoveryHunkBytes(hunks []RecoveryHunk) int {
	total := 0
	for _, h := range hunks {
		total += len(h.Base) + len(h.Local) + len(h.Incoming) + len(h.Before) + len(h.After) + len(h.Path) + len(h.ID) + len(h.Commit)
		if h.Result != nil {
			total += len(*h.Result)
		}
	}
	return total
}

func (res *recoveryResolution) appendHunks(hunks []RecoveryHunk) error {
	if len(res.result.Hunks)+len(hunks) > maxRecoveryTotalHunks || recoveryHunkBytes(res.result.Hunks)+recoveryHunkBytes(hunks) > maxRecoveryTotalPatch {
		return recoveryBlocked("Too many conflicting changes across the local commits for assisted recovery.")
	}
	res.result.Hunks = append(res.result.Hunks, hunks...)
	return nil
}

func (res *recoveryResolution) allEditsApplied() bool {
	return len(res.applied) == len(res.opts.Edits)
}

func (res *recoveryResolution) pause(state, summary string) {
	res.result.State = state
	res.addSummary(summary)
}

func (res *recoveryResolution) summarizeManualEdits() {
	if !res.manualOnly {
		return
	}
	edited, unchanged := 0, 0
	for _, h := range res.result.Hunks {
		if h.Result == nil {
			continue
		}
		if _, ok := res.opts.Edits[h.ID]; ok {
			edited++
		} else {
			unchanged++
		}
		res.discloseOneSidedResult(h)
	}
	if edited > 0 {
		res.addSummary(fmt.Sprintf("Updated %d conflict %s manually.", edited, hunkNoun(edited)))
	}
	if unchanged > 0 {
		res.addSummary(fmt.Sprintf("Kept %d other %s unchanged from the previous proposal. Review those choices before approving.", unchanged, hunkNoun(unchanged)))
		if len(res.src.Losses) > 0 {
			res.addLosses([]string{"The earlier proposal reported possible losses. Review the retained resolutions for any that still apply."})
		}
	}
}

func hunkNoun(n int) string {
	if n == 1 {
		return "hunk"
	}
	return "hunks"
}

func (res *recoveryResolution) discloseOneSidedResult(h RecoveryHunk) {
	var loss string
	switch *h.Result {
	case "":
		loss = "A conflict hunk in %q was removed entirely."
	case h.Local:
		loss = "A conflict hunk in %q uses only the local version."
	case h.Incoming:
		loss = "A conflict hunk in %q uses only the incoming version."
	}
	if loss != "" && h.Local != h.Incoming {
		res.addLosses([]string{fmt.Sprintf(loss, h.Path)})
	}
}

func (res *recoveryResolution) keepPreviousNotes() {
	res.addSummary(res.src.Summary)
	res.addLosses(res.src.Losses)
}

func (res *recoveryResolution) addSummary(summary string) {
	summary = strings.TrimSpace(summary)
	if summary == "" || strings.Contains(res.result.Summary, summary) {
		return
	}
	if res.result.Summary != "" {
		res.result.Summary += "\n\n"
	}
	res.result.Summary = truncateRecoveryText(res.result.Summary+summary, maxRecoverySummary)
}

func (res *recoveryResolution) addLosses(losses []string) {
	for _, loss := range losses {
		if len(res.result.Losses) >= maxRecoveryLosses {
			break
		}
		loss = truncateRecoveryText(strings.TrimSpace(loss), 512)
		if loss != "" && !hasRecoveryLoss(res.result.Losses, loss) {
			res.result.Losses = append(res.result.Losses, loss)
		}
	}
}

func hasRecoveryLoss(losses []string, loss string) bool {
	for _, existing := range losses {
		if existing == loss {
			return true
		}
	}
	return false
}

func truncateRecoveryText(s string, size int) string {
	if len(s) <= size {
		return s
	}
	for size > 0 && !utf8.RuneStart(s[size]) {
		size--
	}
	return s[:size]
}
