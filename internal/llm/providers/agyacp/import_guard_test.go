package agyacp

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Guard the personal ACP implementation: only the injected launch route
// may configure interception trust, routing, or the shared worker identity.
func TestSafeImportGuard(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".go") || strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"cliwire", "proxyclient", "mitmca", "llm/providers/agyacp/agybound"} {
				prefix := "github.com/term-llm/term-llm/internal/" + forbidden
				if path == prefix || strings.HasPrefix(path, prefix+"/") {
					t.Fatalf("safe provider imports %s", path)
				}
			}
		}
	}
}
