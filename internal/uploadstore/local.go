package uploadstore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// LocalAttachment is an explicitly approved local text, audio or video attachment.
type LocalAttachment struct {
	Path    string
	Name    string
	Content string
	Size    int64
	Audio   *core.Part `json:",omitempty"`
	Video   *core.Part `json:",omitempty"`
}

// ReadApprovedLocalAttachment is for explicit local paths after app approval.
// It is not used to resolve provider replay or remote user-controlled paths.
func ReadApprovedLocalAttachment(ctx context.Context, path string) (*LocalAttachment, error) {
	// Resolve path
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot attach non-regular file: %s", path)
	}

	// Check file size before reading
	if info.Size() > MaxAttachmentBytes {
		return nil, fmt.Errorf("file too large: %s (%.1fMB, max %.1fMB)",
			path, float64(info.Size())/(1<<20), float64(MaxAttachmentBytes)/(1<<20))
	}

	// Read file content
	content, err := readAttachment(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	attachment := &LocalAttachment{Path: absPath, Name: filepath.Base(absPath), Size: int64(len(content))}
	mediaType := NormalizeAudioMediaType(attachment.Name, http.DetectContentType(content), content)
	if core.AudioMediaType(mediaType) != "" {
		part, err := StoreAudioPart(ctx, attachment.Name, mediaType, content)
		if err != nil {
			return nil, err
		}
		attachment.Audio = &part
		return attachment, nil
	}
	if mt := VideoMediaType(content); mt != "" {
		part, err := StoreVideoPart(ctx, attachment.Name, mt, content)
		if err != nil {
			return nil, err
		}
		attachment.Video = &part
		return attachment, nil
	}
	// Other binary attachments still require their dedicated UI path.
	if bytes.IndexByte(content[:min(8192, len(content))], 0) >= 0 {
		return nil, fmt.Errorf("cannot attach binary file: %s", path)
	}
	attachment.Content = string(content)
	return attachment, nil
}

func readAttachment(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxAttachmentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxAttachmentBytes {
		return nil, ErrUploadTooLarge
	}
	return data, nil
}

// ExpandUserPath expands a leading ~ or ~/ in user-provided file paths before
// globbing, approval checks, or file reads. Shells do not expand ~ inside the
// TUI command parser, so slash commands need to do it explicitly.
func ExpandUserPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand ~: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// ExpandGlob expands a glob pattern to matching files
func ExpandGlob(pattern string) ([]string, error) {
	originalPattern := pattern
	var err error
	pattern, err = ExpandUserPath(pattern)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid glob pattern: %w", err)
	}

	if len(matches) == 0 {
		// Try as a literal path
		if _, err := os.Stat(pattern); err == nil {
			return []string{pattern}, nil
		}
		return nil, fmt.Errorf("no files match pattern: %s", originalPattern)
	}

	// Filter out directories
	var files []string
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			files = append(files, match)
		}
	}

	// Sort for deterministic ordering across filesystems
	sort.Strings(files)

	return files, nil
}
