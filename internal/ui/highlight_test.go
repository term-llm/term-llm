package ui

import (
	"strings"
	"testing"
)

func TestNewHighlighterBloodFiles(t *testing.T) {
	for _, path := range []string{"src/app.blood", "package.blood", "workspace.blood"} {
		h := NewHighlighter(path)
		if h == nil {
			t.Fatalf("NewHighlighter(%q) = nil, want Blood highlighter", path)
		}
		line := `pub fn greet(name: str) -> str { "hi $name" }`
		styled := h.HighlightLine(line)
		if !strings.Contains(styled, "\x1b[") {
			t.Fatalf("HighlightLine(%q) produced no ANSI escapes: %q", path, styled)
		}
		if got := StripANSI(styled); got != line {
			t.Fatalf("StripANSI(HighlightLine(%q)) = %q, want %q", path, got, line)
		}
	}
}
