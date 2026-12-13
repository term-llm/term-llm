package localmedia

import (
	"fmt"
	"os"
	"path/filepath"
)

// openApprovedFile binds a path to the same regular file observed before approval.
// The returned file, not the path, is passed to the decoder.
func openApprovedFile(path string, expected os.FileInfo) (*os.File, error) {
	f, err := openLocal(path)
	if err != nil {
		return nil, fmt.Errorf("open media: %w", err)
	}
	actual, statErr := f.Stat()
	resolved, resolveErr := filepath.EvalSymlinks(path)
	if statErr != nil || resolveErr != nil || resolved != path || !actual.Mode().IsRegular() || !os.SameFile(expected, actual) {
		f.Close()
		return nil, fmt.Errorf("media path changed during approval; retry with the current file")
	}
	return f, nil
}
