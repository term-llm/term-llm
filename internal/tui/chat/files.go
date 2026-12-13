package chat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/sahilm/fuzzy"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

type FileAttachment = uploadstore.LocalAttachment

const maxAttachmentSize = uploadstore.MaxAttachmentBytes

// ExpandUserPath expands a leading home directory before approval checks.
func ExpandUserPath(path string) (string, error) { return uploadstore.ExpandUserPath(path) }

// AttachFile reads a local attachment after the caller's approval checks.
func AttachFile(path string) (*FileAttachment, error) {
	path, err := ExpandUserPath(path)
	if err != nil {
		return nil, err
	}
	return uploadstore.ReadApprovedLocalAttachment(context.Background(), path)
}

func (m *Model) explicitAttachmentParts() (parts []core.Part, text, display string, fileNames []string) {
	var embedded, labels strings.Builder
	for _, f := range m.files {
		fileNames = append(fileNames, f.Name)
		if f.Video != nil {
			parts = append(parts, *f.Video)
			fmt.Fprintf(&labels, "\n\n[Video attachment: %q]", f.Name)
			continue
		}
		if f.Audio != nil {
			parts = append(parts, *f.Audio)
			fmt.Fprintf(&labels, "\n\n[Audio attachment: %q]", f.Name)
			continue
		}
		if embedded.Len() == 0 {
			embedded.WriteString("\n\n" + llm.EmbeddedFileIntro + "\n\n")
		}
		embedded.WriteString(llm.FormatEmbeddedFileText(f.Name, "text/plain", f.Content))
	}
	text = embedded.String()
	return parts, text, text + labels.String(), fileNames
}

// FileCompletion represents a file path completion item
type FileCompletion struct {
	Path    string
	Name    string
	IsDir   bool
	RelPath string
}

// FileCompletionSource implements fuzzy.Source for file completions
type FileCompletionSource []FileCompletion

func (f FileCompletionSource) String(i int) string {
	return f[i].Name
}

func (f FileCompletionSource) Len() int {
	return len(f)
}

// ListFiles returns files in a directory for completion
func ListFiles(dir string, query string) []FileCompletion {
	if dir == "" {
		dir = "."
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil
	}

	var files []FileCompletion
	for _, entry := range entries {
		// Skip hidden files unless query starts with .
		if strings.HasPrefix(entry.Name(), ".") && !strings.HasPrefix(query, ".") {
			continue
		}

		relPath := filepath.Join(dir, entry.Name())
		if dir == "." {
			relPath = entry.Name()
		}

		files = append(files, FileCompletion{
			Path:    filepath.Join(absDir, entry.Name()),
			Name:    entry.Name(),
			IsDir:   entry.IsDir(),
			RelPath: relPath,
		})
	}

	// Filter by query if provided
	if query != "" {
		source := FileCompletionSource(files)
		matches := fuzzy.FindFrom(query, source)

		var filtered []FileCompletion
		for _, match := range matches {
			filtered = append(filtered, files[match.Index])
		}

		// Also include prefix matches
		queryLower := strings.ToLower(query)
		for _, f := range files {
			if strings.HasPrefix(strings.ToLower(f.Name), queryLower) {
				// Check if already included
				found := false
				for _, existing := range filtered {
					if existing.Path == f.Path {
						found = true
						break
					}
				}
				if !found {
					filtered = append(filtered, f)
				}
			}
		}

		return filtered
	}

	return files
}

// ExpandGlob returns the local files matched by an attachment pattern.
func ExpandGlob(pattern string) ([]string, error) { return uploadstore.ExpandGlob(pattern) }

// FormatFileSize returns a human-readable file size
func FormatFileSize(bytes int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)

	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.1fGB", float64(bytes)/GB)
	case bytes >= MB:
		return fmt.Sprintf("%.1fMB", float64(bytes)/MB)
	case bytes >= KB:
		return fmt.Sprintf("%.1fKB", float64(bytes)/KB)
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// attachFile attempts to attach a file, prompting for directory approval if needed
func (m *Model) attachFile(path string) (tea.Model, tea.Cmd) {
	var err error
	path, err = ExpandUserPath(path)
	if err != nil {
		return m.showSystemMessage(fmt.Sprintf("Failed to expand path: %v", err))
	}
	// Check if the path is approved
	if !m.approvedDirs.IsPathApproved(path) {
		// Need approval - show dialog
		options := GetParentOptions(path)
		m.pendingFilePath = path
		m.dialog.ShowDirApproval(path, options)
		return m, nil
	}

	return m.loadApprovedAttachments([]string{path})
}

// attachFiles attaches multiple files from a glob pattern
func (m *Model) attachFiles(pattern string) (tea.Model, tea.Cmd) {
	// Expand the glob pattern
	paths, err := ExpandGlob(pattern)
	if err != nil {
		return m.showSystemMessage(fmt.Sprintf("Failed to expand pattern: %v", err))
	}

	if len(paths) == 0 {
		return m.showSystemMessage(fmt.Sprintf("No files match pattern: %s", pattern))
	}

	// For multiple files, check approval first
	for _, path := range paths {
		if !m.approvedDirs.IsPathApproved(path) {
			// Need approval for this path - show dialog for first unapproved
			options := GetParentOptions(path)
			m.pendingFilePath = path
			m.dialog.ShowDirApproval(path, options)
			return m, nil
		}
	}

	return m.loadApprovedAttachments(paths)
}

type attachmentLoad struct{ cancel context.CancelFunc }
type attachmentsLoadedMsg struct {
	load  *attachmentLoad
	files []FileAttachment
	err   error
}

// Resolve and deduplicate before staging uploads. The command owns all file
// reads and any FFmpeg work; only Update may change the composer.
func (m *Model) loadApprovedAttachments(paths []string) (tea.Model, tea.Cmd) {
	if m.fileLoad != nil {
		return m.showFooterWarning(attachmentBusy)
	}
	seen := make(map[string]bool, len(m.files))
	for _, f := range m.files {
		seen[f.Path] = true
	}
	var pending []string
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return m.showFooterError(err.Error())
		}
		if !seen[abs] {
			pending = append(pending, abs)
			seen[abs] = true
		}
	}
	if len(pending) == 0 {
		return m.showFooterMuted("Files already attached.")
	}
	ctx, cancel := context.WithCancel(m.rootContext())
	load := &attachmentLoad{cancel: cancel}
	m.fileLoad = load
	m.showFooterPersistent("Preparing attachments… /file clear to cancel.", "muted")
	return m, func() tea.Msg {
		defer cancel()
		done := attachmentsLoadedMsg{load: load}
		for _, path := range pending {
			if ctx.Err() != nil {
				break
			}
			file, err := uploadstore.ReadApprovedLocalAttachment(ctx, path)
			if err != nil {
				done.err = err
				continue
			}
			done.files = append(done.files, *file)
		}
		return done
	}
}

const attachmentBusy = "Wait for attachments to finish or use /file clear."

func (m *Model) finishAttachmentLoad(done attachmentsLoadedMsg) (tea.Model, tea.Cmd) {
	if done.load == nil || done.load != m.fileLoad {
		return m, nil
	}
	m.fileLoad = nil
	if len(done.files) == 0 && done.err != nil {
		return m.showFooterError(fmt.Sprintf("Failed to attach file: %v", done.err))
	}
	var attached []string
	var totalSize int64
	for _, file := range done.files {
		m.files = append(m.files, file)
		attached = append(attached, file.Name)
		totalSize += file.Size
	}
	if len(attached) == 0 {
		return m.showFooterMuted("No new files attached.")
	}

	if len(attached) == 1 {
		return m.showFooterSuccess(fmt.Sprintf("Attached %s (%s).", attached[0], FormatFileSize(totalSize)))
	}
	return m.showSystemMessage(fmt.Sprintf("Attached %d files (%s):\n- %s",
		len(attached), FormatFileSize(totalSize), strings.Join(attached, "\n- ")))
}

// clearFiles removes all attached files
func (m *Model) clearFiles() {
	m.cancelAttachmentLoad()
	m.files = nil
}

func (m *Model) cancelAttachmentLoad() {
	if m.fileLoad != nil {
		m.fileLoad.cancel()
		m.fileLoad = nil
	}
}
