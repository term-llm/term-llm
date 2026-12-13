package localmedia

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInspectMediaCallAndOutputLimits(t *testing.T) {
	tool := &InspectTool{}
	now := time.Now()
	for range inspectMediaCallLimit {
		if !tool.takeCall(now) {
			t.Fatal("budget exhausted early")
		}
	}
	if tool.takeCall(now.Add(inspectMediaWindow-time.Second)) || !tool.takeCall(now.Add(inspectMediaWindow)) {
		t.Fatal("rolling call budget did not recover at the boundary")
	}
	b := &boundedOutput{limit: 1024}
	if n, err := b.Write(bytes.Repeat([]byte{1}, 1024)); n != 1024 || err != nil {
		t.Fatalf("failed to capture output within the cap: %d, %v", n, err)
	}
	if n, err := b.Write([]byte{2}); n != 0 || err == nil || len(b.data) != 1024 || !b.exceeded {
		t.Fatalf("accepted output beyond the cap: %d, %v", n, err)
	}
}

func TestInspectMediaFileIdentity(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "media.mp4")
	original := []byte("original file")
	writeInspectMediaFile(t, path, original)
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := openApprovedFile(path, expected)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Renaming the approved pathname cannot rebind an existing descriptor,
	// and a fresh open with the old approval identity must fail closed.
	if err := os.Rename(path, filepath.Join(dir, "old.mp4")); err != nil {
		t.Skipf("cannot rename an open file: %v", err)
	}
	writeInspectMediaFile(t, path, []byte("replacement file"))
	if file, err := openApprovedFile(path, expected); err == nil {
		file.Close()
		t.Fatal("replacement at the approved path was opened")
	}
	got := make([]byte, len(original))
	if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("approved descriptor was rebound: %q, %v", got, err)
	}
}
