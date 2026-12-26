package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/embedding"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestEmbedOutputDestination(t *testing.T) {
	texts := []string{"king", "orthogonal", "queen"}
	vectors := []embedding.Embedding{{Vector: []float64{1, 0}}, {Vector: []float64{0, 1}}, {Vector: []float64{1, 0}}}
	for _, tc := range []struct {
		name string
		n    int
		want string
	}{
		{"pair", 2, "0.000000\n"}, {"ranked", 3, "1. 1.000000  queen\n2. 0.000000  orthogonal\n"}, {"vector", 1, "[1,0]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &embedding.EmbeddingResult{Model: "fixture", Dimensions: 2, Embeddings: vectors[:tc.n]}
			render := func(path string) string {
				var err error
				stdout := captureStdout(t, func() { err = writeEmbedOutput(result, texts[:tc.n], tc.n > 1, "array", path) })
				must.NoErr(t, err)
				return stdout
			}
			if out := render(""); out != tc.want {
				t.Fatalf("stdout = %q, want %q", out, tc.want)
			}
			path := filepath.Join(t.TempDir(), "out.txt")
			if out := render(path); out != "" {
				t.Fatalf("unexpected stdout with -o: %q", out)
			}
			data, err := os.ReadFile(path)
			must.NoErr(t, err)
			if string(data) != tc.want {
				t.Errorf("saved %q, want %q", data, tc.want)
			}
		})
	}
}

func TestEmbedReportsFailedStdout(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "closed")
	must.NoErr(t, err)
	must.NoErr(t, file.Close())
	old := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = old }()
	if err := writeEmbedOutput(&embedding.EmbeddingResult{}, nil, false, "json", ""); err == nil {
		t.Fatal("reported success on closed stdout")
	}
}
