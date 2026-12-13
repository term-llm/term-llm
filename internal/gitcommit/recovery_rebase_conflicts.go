package gitcommit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxRecoveryFiles = 16
	maxRecoveryBlob  = 128 << 10
	maxRecoveryHunks = 24 // per stopped commit
	maxRecoveryPatch = 144 << 10
	maxRecoveryEdit  = 32 << 10
	recoveryMarkers  = 32
)

type recoveryIndexEntry struct{ mode, oid string }

type recoveryConflict struct {
	path   string
	stages [3]recoveryIndexEntry
}

type recoveryFile struct {
	path, mode string
	parts      []string // unchanged text between the hunks, plus leading/trailing text
	hunks      []RecoveryHunk
}

func (wt *recoveryWorktree) resolveCommit(ctx context.Context, commit string, res *recoveryResolution, pickErr error) error {
	conflicts, err := wt.conflicts(ctx)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return classifyGitError("replay local commit", pickErr)
	}
	files := make([]recoveryFile, 0, len(conflicts))
	var hunks []RecoveryHunk
	for _, conflict := range conflicts {
		file, err := wt.conflictFile(ctx, commit, conflict)
		if err != nil {
			return err
		}
		files = append(files, file)
		hunks = append(hunks, file.hunks...)
		if len(hunks) > maxRecoveryHunks || recoveryHunkBytes(hunks) > maxRecoveryPatch {
			return recoveryBlocked("The conflicting changes in one commit are too large for assisted recovery.")
		}
	}
	if err := res.resolve(ctx, wt, commit, hunks); err != nil || res.result.State != "" {
		return err
	}
	offset := 0
	for _, file := range files {
		file.hunks = hunks[offset : offset+len(file.hunks)]
		offset += len(file.hunks)
		if err := wt.stageResolution(ctx, file); err != nil {
			return err
		}
	}
	return nil
}

func (wt *recoveryWorktree) conflicts(ctx context.Context) ([]recoveryConflict, error) {
	out, err := wt.git(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil, fmt.Errorf("read replay conflict index: %w", err)
	}
	return parseRecoveryConflicts(out)
}

func parseRecoveryConflicts(out []byte) ([]recoveryConflict, error) {
	var files []recoveryConflict
	for _, entry := range bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		metadata, path, ok := strings.Cut(string(entry), "\t")
		if !ok || !validRecoveryPath(path) {
			return nil, recoveryBlocked("Recovery found an unsupported conflict path.")
		}
		if len(files) == 0 || files[len(files)-1].path != path {
			files = append(files, recoveryConflict{path: path})
			if len(files) > maxRecoveryFiles {
				return nil, recoveryBlocked("Too many conflicted files in one commit for assisted recovery.")
			}
		}
		if !files[len(files)-1].addStage(metadata) {
			return nil, recoveryBlocked("Recovery found a non-regular file or an unsupported conflict index entry.")
		}
	}
	return files, nil
}

func (c *recoveryConflict) addStage(metadata string) bool {
	fields := strings.Fields(metadata)
	if len(fields) != 3 || !validRecoveryObjectID(fields[1]) {
		return false
	}
	stage, err := strconv.Atoi(fields[2])
	if err != nil || stage < 1 || stage > 3 || c.stages[stage-1].oid != "" {
		return false
	}
	if fields[0] != "100644" && fields[0] != "100755" {
		return false
	}
	c.stages[stage-1] = recoveryIndexEntry{mode: fields[0], oid: fields[1]}
	return true
}

func validRecoveryPath(path string) bool {
	if !safePath(path) || !filepath.IsLocal(filepath.FromSlash(path)) || !recoveryText(path) || strings.ContainsAny(path, "\\:\r\n\t") {
		return false
	}
	for _, component := range strings.Split(path, "/") {
		if strings.EqualFold(strings.TrimRight(component, ". "), ".git") {
			return false
		}
	}
	return true
}

func (wt *recoveryWorktree) conflictFile(ctx context.Context, commit string, conflict recoveryConflict) (recoveryFile, error) {
	mode := conflict.stages[1].mode
	baseMode := conflict.stages[0].mode
	// An add/add conflict contributes an empty base, as in Git’s merge.
	// A missing side or differing modes still require structural decisions.
	if mode == "" || conflict.stages[2].mode != mode || baseMode != "" && baseMode != mode {
		return recoveryFile{}, recoveryBlocked("Recovery cannot safely resolve deletions or mode changes in a conflict.")
	}
	if err := wt.checkTextAttrs(ctx, conflict.path); err != nil {
		return recoveryFile{}, err
	}
	blobs, err := wt.conflictBlobs(ctx, conflict.stages)
	if err != nil {
		return recoveryFile{}, err
	}
	return wt.mergeRecoveryFile(ctx, commit, conflict.path, mode, blobs)
}

func (wt *recoveryWorktree) checkTextAttrs(ctx context.Context, path string) error {
	out, err := wt.git(ctx, "check-attr", "-z", "diff", "merge", "text", "working-tree-encoding", "--", path)
	if err != nil {
		return fmt.Errorf("check conflict file attributes: %w", err)
	}
	fields := bytes.Split(out, []byte{0})
	if len(fields) != 13 {
		return fmt.Errorf("Git returned invalid conflict file attributes")
	}
	merge := string(fields[5])
	if string(fields[2]) == "unset" || string(fields[8]) == "unset" || string(fields[11]) != "unspecified" || !standardRecoveryMerge(merge) {
		return recoveryBlocked("Recovery cannot assist with a file marked binary or using special merge/encoding attributes.")
	}
	return nil
}

func standardRecoveryMerge(value string) bool {
	return value == "set" || value == "unspecified" || value == "text"
}

func (wt *recoveryWorktree) conflictBlobs(ctx context.Context, stages [3]recoveryIndexEntry) ([3][]byte, error) {
	var blobs [3][]byte
	for i, stage := range stages {
		if i == 0 && stage.oid == "" {
			continue // Empty ancestor of an add/add conflict.
		}
		size, err := wt.git(ctx, "cat-file", "-s", stage.oid)
		if err != nil {
			return blobs, fmt.Errorf("read conflict blob size: %w", err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(size)))
		if err != nil || n < 0 || n > maxRecoveryBlob {
			return blobs, recoveryBlocked("A conflicted file is too large for assisted recovery.")
		}
		blob, err := wt.git(ctx, "cat-file", "blob", stage.oid)
		if err != nil {
			return blobs, fmt.Errorf("read conflict blob: %w", err)
		}
		if !recoveryText(string(blob)) {
			return blobs, recoveryBlocked("Recovery does not support binary or non-UTF-8 text conflicts.")
		}
		if containsRecoveryDiff3Marker(blob) {
			return blobs, recoveryBlocked("The conflict contains ambiguous text markers and cannot be assisted safely.")
		}
		blobs[i] = blob
	}
	return blobs, nil
}

// merge-file pads a missing final newline in a conflict. Tag that padding
// so it can be removed after parsing. Conflict inputs cannot contain \x01.
const recoveryEOFPadding = "\x01term-llm-recovery-eof\x01\n"

func (wt *recoveryWorktree) mergeRecoveryFile(ctx context.Context, commit, path, mode string, blobs [3][]byte) (recoveryFile, error) {
	var tmp [3]string
	for i, blob := range blobs {
		if len(blob) > 0 && blob[len(blob)-1] != '\n' {
			blob = append(blob, recoveryEOFPadding...)
		}
		tmp[i] = filepath.Join(wt.dir, fmt.Sprintf("merge-%d", i))
		if err := os.WriteFile(tmp[i], blob, 0600); err != nil {
			return recoveryFile{}, fmt.Errorf("write private conflict input: %w", err)
		}
	}
	// Index stage 2 is the checkout (remote + earlier replayed commits),
	// whereas Local in the review UI means the user's original commit (3).
	_, err := wt.git(ctx, "merge-file", "-p", "--diff3", fmt.Sprintf("--marker-size=%d", recoveryMarkers),
		"-L", "local", "-L", "base", "-L", "incoming", "--", tmp[2], tmp[0], tmp[1])
	if ctx.Err() != nil {
		return recoveryFile{}, ctx.Err()
	}
	count, output := recoveryMergeOutput(err)
	if count < 1 || count > maxRecoveryHunks {
		return recoveryFile{}, recoveryBlocked("The conflict cannot be split into supported text hunks.")
	}
	return parseRecoveryDiff3(commit, path, mode, output, count)
}

func recoveryMergeOutput(err error) (int, string) {
	ce, ok := err.(*commandError)
	if !ok {
		return 0, ""
	}
	exit, ok := ce.err.(recoveryExitCoder)
	if !ok {
		return 0, ""
	}
	return exit.ExitCode(), ce.stdout
}

var recoveryDiff3Markers = [...]string{
	strings.Repeat("<", recoveryMarkers) + " local",
	strings.Repeat("|", recoveryMarkers) + " base",
	strings.Repeat("=", recoveryMarkers),
	strings.Repeat(">", recoveryMarkers) + " incoming",
}

// A literal marker from an input must never be interpreted as one synthesized
// by merge-file, even when the final parsed hunk count still matches Git’s.
func containsRecoveryDiff3Marker(blob []byte) bool {
	for line := range bytes.SplitSeq(blob, []byte{'\n'}) {
		for _, marker := range recoveryDiff3Markers {
			if string(bytes.TrimSuffix(line, []byte{'\r'})) == marker {
				return true
			}
		}
	}
	return false
}

func parseRecoveryDiff3(commit, path, mode, output string, count int) (recoveryFile, error) {
	file := recoveryFile{path: path, mode: mode}
	var block [4]string
	var text strings.Builder
	section := 0
	for output != "" {
		line, rest, hasNL := strings.Cut(output, "\n")
		output = rest
		if strings.TrimSuffix(line, "\r") == recoveryDiff3Markers[section] {
			block[section] = strings.ReplaceAll(text.String(), recoveryEOFPadding, "")
			text.Reset()
			section++
			if section == len(block) {
				file.parts = append(file.parts, block[0])
				file.hunks = append(file.hunks, RecoveryHunk{
					ID: recoveryHunkID(commit, path, len(file.hunks)), Commit: commit, Path: path,
					Local: block[1], Base: block[2], Incoming: block[3],
				})
				section = 0
			}
			continue
		}
		text.WriteString(line)
		if hasNL {
			text.WriteByte('\n')
		}
	}
	if section != 0 || len(file.hunks) != count {
		return recoveryFile{}, recoveryBlocked("The conflict contains ambiguous text markers and cannot be assisted safely.")
	}
	file.parts = append(file.parts, strings.ReplaceAll(text.String(), recoveryEOFPadding, ""))
	for i := range file.hunks {
		file.hunks[i].Before = recoveryContext(file.parts[i], true)
		file.hunks[i].After = recoveryContext(file.parts[i+1], false)
	}
	return file, nil
}

func recoveryHunkID(commit, path string, position int) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", commit, path, position))))
}

func recoveryContext(s string, tail bool) string {
	const maxContext = 384
	if len(s) > maxContext {
		if tail {
			s = s[len(s)-maxContext:]
			for !utf8.RuneStart(s[0]) {
				s = s[1:]
			}
		} else {
			s = truncateRecoveryText(s, maxContext)
		}
	}
	return s
}

func recoveryText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) && c != '\n' && c != '\r' && c != '\t' {
			return false
		}
	}
	return true
}

func (wt *recoveryWorktree) stageResolution(ctx context.Context, file recoveryFile) error {
	var resolved strings.Builder
	for i, hunk := range file.hunks {
		if hunk.Result == nil {
			return fmt.Errorf("recovery hunk disappeared before staging")
		}
		resolved.WriteString(file.parts[i])
		resolved.WriteString(*hunk.Result)
	}
	resolved.WriteString(file.parts[len(file.hunks)])
	if !validRecoveryFile(resolved.String()) {
		return recoveryBlocked("A proposed resolution would leave conflict markers or an oversized file.")
	}
	// Hash the assembled file outside the checkout, without any filters, and
	// stage precisely that blob at the original path and mode. Git owns the
	// checkout update and checks path components before writing.
	path := filepath.Join(wt.dir, "resolved")
	if err := os.WriteFile(path, []byte(resolved.String()), 0600); err != nil {
		return fmt.Errorf("write private recovery resolution: %w", err)
	}
	out, err := wt.git(ctx, "hash-object", "-w", "--no-filters", "--", path)
	if err != nil {
		return fmt.Errorf("hash recovery resolution: %w", err)
	}
	if _, err := wt.git(ctx, "update-index", "--cacheinfo", file.mode, strings.TrimSpace(string(out)), file.path); err != nil {
		return fmt.Errorf("stage recovery resolution: %w", err)
	}
	if _, err := wt.git(ctx, "checkout-index", "--force", "--index", "--", file.path); err != nil {
		return fmt.Errorf("materialize recovery resolution: %w", err)
	}
	return nil
}
