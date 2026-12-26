package input

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestParseFileSpec(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantPath   string
		wantStart  int
		wantEnd    int
		wantRegion bool
		wantErr    bool
	}{
		{name: "no region", input: "main.go", wantPath: "main.go"},
		{name: "colon in path", input: "report-09:30.log", wantPath: "report-09:30.log"},
		{name: "range on colon path", input: "report-09:30.log:2-3", wantPath: "report-09:30.log", wantStart: 2, wantEnd: 3, wantRegion: true},
		{name: "unbounded range", input: "main.go:-", wantPath: "main.go", wantRegion: true},
		{name: "start overflow", input: "main.go:99999999999999999999-", wantErr: true},
		{name: "end overflow", input: "main.go:-99999999999999999999", wantErr: true},
		{name: "range", input: "main.go:11-22", wantPath: "main.go", wantStart: 11, wantEnd: 22, wantRegion: true},
		{name: "start only", input: "main.go:11-", wantPath: "main.go", wantStart: 11, wantEnd: 0, wantRegion: true},
		{name: "end only", input: "main.go:-22", wantPath: "main.go", wantStart: 0, wantEnd: 22, wantRegion: true},
		{name: "invalid", input: "", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := ParseFileSpec(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			must.NoErr(t, err)
			if spec.Path != tc.wantPath {
				t.Fatalf("path=%q, want %q", spec.Path, tc.wantPath)
			}
			if spec.StartLine != tc.wantStart || spec.EndLine != tc.wantEnd || spec.HasRegion != tc.wantRegion {
				t.Fatalf("got start=%d end=%d region=%v, want start=%d end=%d region=%v",
					spec.StartLine, spec.EndLine, spec.HasRegion, tc.wantStart, tc.wantEnd, tc.wantRegion)
			}
		})
	}
}

func TestExtractLines(t *testing.T) {
	content := "line1\nline2\nline3\nline4\nline5"

	tests := []struct {
		name  string
		start int
		end   int
		want  string
	}{
		{name: "full content", start: 0, end: 0, want: "line1\nline2\nline3\nline4\nline5"},
		{name: "lines 2-4", start: 2, end: 4, want: "line2\nline3\nline4"},
		{name: "from line 3", start: 3, end: 0, want: "line3\nline4\nline5"},
		{name: "to line 2", start: 0, end: 2, want: "line1\nline2"},
		{name: "single line", start: 3, end: 3, want: "line3"},
		{name: "start beyond end", start: 10, end: 0, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractLines(content, tc.start, tc.end)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
