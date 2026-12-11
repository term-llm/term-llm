package copybuf

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/term-llm/term-llm/internal/fileprivacy"
)

// Spool drains an already bounded reader. Small bodies stay in memory;
// larger bodies spill to a private, temporary file removed on Close.
func Spool(dir string, src io.Reader) (io.ReadCloser, error) {
	var head bytes.Buffer
	if _, err := io.CopyN(&head, src, 64<<10); err != nil {
		if err == io.EOF {
			return io.NopCloser(&head), nil
		}
		return nil, fmt.Errorf("read body for trailer validation: %w", err)
	}
	file, err := fileprivacy.CreateTemp(dir, ".relay-body-*")
	if err != nil {
		return nil, fmt.Errorf("create body spool: %w", err)
	}
	body := &spoolFile{File: file}
	if _, err := io.Copy(file, io.MultiReader(&head, src)); err != nil {
		body.Close()
		return nil, fmt.Errorf("buffer body for trailer validation: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		body.Close()
		return nil, fmt.Errorf("rewind body spool: %w", err)
	}
	return body, nil
}

type spoolFile struct {
	*os.File
	once sync.Once
}

func (f *spoolFile) Close() error {
	f.once.Do(func() {
		_ = f.File.Close()
		_ = os.Remove(f.Name())
	})
	return nil
}
