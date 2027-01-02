package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"

	videoapp "github.com/term-llm/term-llm/internal/app/video"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLoadVideoInputFromStdin(t *testing.T) {
	cmd := &cli.Command{}
	cmd.SetIn(bytes.NewReader([]byte("image-bytes")))

	data, err := loadVideoInput(cmd, "-")
	must.NoErr(t, err, "loadVideoInput stdin")
	if string(data) != "image-bytes" {
		t.Fatalf("data = %q, want image-bytes", string(data))
	}
}

func TestLoadVideoInputFromEmptyStdin(t *testing.T) {
	cmd := &cli.Command{}
	cmd.SetIn(bytes.NewReader(nil))

	_, err := loadVideoInput(cmd, "-")
	if err == nil {
		t.Fatal("expected empty stdin error")
	}
}

func TestRunVideoRequiresArgPromptWhenInputUsesStdin(t *testing.T) {
	oldInput := videoInput
	videoInput = "-"
	defer func() { videoInput = oldInput }()

	err := runVideo(&cli.Command{}, nil)
	if err == nil {
		t.Fatal("expected prompt-required error")
	}
	if !strings.Contains(err.Error(), "prompt required") {
		t.Fatalf("error = %v, want prompt required", err)
	}
}

func TestLoadVideoReferences(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.png")
	second := filepath.Join(dir, "second.jpg")
	must.NoErr(t, os.WriteFile(first, []byte("one"), 0o644), "write first")
	must.NoErr(t, os.WriteFile(second, []byte("two"), 0o644), "write second")

	references, err := loadVideoReferences(&cli.Command{}, []string{first, second})
	must.NoErr(t, err, "loadVideoReferences")
	if len(references) != 2 {
		t.Fatalf("len(references) = %d, want 2", len(references))
	}
	if references[0].Path != first || string(references[0].Data) != "one" {
		t.Fatalf("unexpected first reference: %+v", references[0])
	}
	if references[1].Path != second || string(references[1].Data) != "two" {
		t.Fatalf("unexpected second reference: %+v", references[1])
	}
}

func TestLoadVideoReferencesFromStdin(t *testing.T) {
	cmd := &cli.Command{}
	cmd.SetIn(bytes.NewReader([]byte("reference-bytes")))

	references, err := loadVideoReferences(cmd, []string{"-"})
	must.NoErr(t, err, "loadVideoReferences stdin")
	if len(references) != 1 {
		t.Fatalf("len(references) = %d, want 1", len(references))
	}
	if references[0].Path != "-" || string(references[0].Data) != "reference-bytes" {
		t.Fatalf("unexpected reference: %+v", references[0])
	}
}

func TestLoadVideoReferencesFromEmptyStdin(t *testing.T) {
	cmd := &cli.Command{}
	cmd.SetIn(bytes.NewReader(nil))

	_, err := loadVideoReferences(cmd, []string{"-"})
	if err == nil {
		t.Fatal("expected empty stdin error")
	}
}

func TestLoadVideoReferencesRejectsMultipleStdinReferences(t *testing.T) {
	cmd := &cli.Command{}
	cmd.SetIn(bytes.NewReader([]byte("reference-bytes")))

	_, err := loadVideoReferences(cmd, []string{"-", "-"})
	if err == nil {
		t.Fatal("expected multiple stdin references error")
	}
	if !strings.Contains(err.Error(), "only one --reference -") {
		t.Fatalf("error = %v, want only one --reference -", err)
	}
}

func TestRunVideoRequiresArgPromptWhenReferenceUsesStdin(t *testing.T) {
	oldReferences := videoReferences
	videoReferences = []string{"-"}
	defer func() { videoReferences = oldReferences }()

	err := runVideo(&cli.Command{}, nil)
	if err == nil {
		t.Fatal("expected prompt-required error")
	}
	if !strings.Contains(err.Error(), "prompt required") {
		t.Fatalf("error = %v, want prompt required", err)
	}
}

func TestRunVideoRejectsInputAndReferenceBothUsingStdin(t *testing.T) {
	oldInput := videoInput
	oldReferences := videoReferences
	videoInput = "-"
	videoReferences = []string{"-"}
	defer func() {
		videoInput = oldInput
		videoReferences = oldReferences
	}()

	err := runVideo(&cli.Command{}, []string{"animate"})
	if err == nil {
		t.Fatal("expected stdin conflict error")
	}
	if !strings.Contains(err.Error(), "stdin can only be used for one media input") {
		t.Fatalf("error = %v, want stdin conflict", err)
	}
}

func TestEmitVideoJSON(t *testing.T) {
	oldJSON := videoJSON
	oldAspectRatio := videoAspectRatio
	videoJSON = true
	videoAspectRatio = "9:16"
	defer func() {
		videoJSON = oldJSON
		videoAspectRatio = oldAspectRatio
	}()

	var out bytes.Buffer
	cmd := &cli.Command{}
	cmd.SetOut(&out)

	must.NoErr(t, emitVideoJSON(cmd, videoJSONResult{
		Provider:   "venice",
		Prompt:     "romeo is adorable",
		Model:      "kling-o3-pro-image-to-video",
		Duration:   "5s",
		Resolution: "720p",
		Status:     "queued",
		Quote:      &videoapp.Quote{Amount: 1.06},
		Job:        &videoapp.Job{QueueID: "queue-123"},
		References: []string{"a.png", "b.png"},
	}), "emitVideoJSON")

	var got map[string]any
	must.NoErr(t, json.Unmarshal(out.Bytes(), &got), "unmarshal json")
	if got["aspect_ratio"] != "9:16" {
		t.Fatalf("aspect_ratio = %v, want 9:16", got["aspect_ratio"])
	}
	if got["status"] != "queued" {
		t.Fatalf("status = %v, want queued", got["status"])
	}
	job, ok := got["job"].(map[string]any)
	if !ok || job["queue_id"] != "queue-123" {
		t.Fatalf("job = %#v", got["job"])
	}
	references, ok := got["references"].([]any)
	if !ok || len(references) != 2 {
		t.Fatalf("references = %#v", got["references"])
	}
}
