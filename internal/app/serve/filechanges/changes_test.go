package filechanges

import "testing"

func TestIsMarkdownPath(t *testing.T) {
	for path, want := range map[string]bool{
		"README.md": true, "notes.MARKDOWN": true, "notes.mdx": false,
		"notes.md.bak": false, "markdown": false,
	} {
		if got := isMarkdownPath(path); got != want {
			t.Errorf("isMarkdownPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestFileChangeLanguage(t *testing.T) {
	tests := map[string]string{
		"src/main.tsx":      "typescript",
		"Dockerfile.dev":    "dockerfile",
		"Containerfile":     "dockerfile",
		"Makefile":          "makefile",
		"CMakeLists.txt":    "cmake",
		"Jenkinsfile":       "groovy",
		".env.production":   "ini",
		"config/nginx.conf": "nginx",
		"schema.proto":      "protobuf",
		"query.gql":         "graphql",
		"Cargo.toml":        "toml",
		"infra/main.tf":     "terraform",
		"src/app.blood":     "blood",
		"package.blood":     "blood",
		"component.vue":     "xml",
		"migration.sql":     "sql",
		"unknown.xyz":       "xyz",
	}
	for path, want := range tests {
		t.Run(path, func(t *testing.T) {
			if got := fileChangeLanguage(path); got != want {
				t.Fatalf("fileChangeLanguage(%q) = %q, want %q", path, got, want)
			}
		})
	}
}
