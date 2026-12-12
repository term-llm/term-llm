package extensions

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestValidatePermissionOrigin(t *testing.T) {
	for _, tc := range []struct {
		in   string
		ws   bool
		want string
	}{
		{"https://api.example.com", false, "https://api.example.com"},
		{" HTTPS://API.Example.com:8443 ", false, "https://api.example.com:8443"},
		{"https://*.example.com", false, "https://*.example.com"},
		{"https://203.0.113.9", false, "https://203.0.113.9"},
		{"http://localhost:5173", false, "http://localhost:5173"},
		{"http://127.0.0.1", false, "http://127.0.0.1"},
		{"wss://stream.example.com", true, "wss://stream.example.com"},
		{"ws://localhost:9000", true, "ws://localhost:9000"},
		{"*", false, ""},
		{"https://*", false, ""},
		{"https://*.com", false, ""},
		{"https://api.*.example.com", false, ""},
		{"https://example", false, ""},
		{"http://api.example.com", false, ""},
		{"https://api.example.com/", false, ""},
		{"https://api.example.com/path", false, ""},
		{"https://api.example.com?x=1", false, ""},
		{"https://user@api.example.com", false, ""},
		{"https://api.example.com;script-src", false, ""},
		{"https://api.example.com 'unsafe-inline'", false, ""},
		{"https://api.example.com:0", false, ""},
		{"https://api.example.com:99999", false, ""},
		{"https://-bad.example.com", false, ""},
		{"https://[::1]", false, ""},
		{"wss://stream.example.com", false, ""},
		{"ws://localhost", false, ""},
		{"data:", false, ""},
		{"api.example.com", false, ""},
		{"ftp://example.com", false, ""},
		{"https://*.workers.dev", false, ""},
		{"https://*.vercel.app", false, ""},
		{"https://*.co.uk", false, ""},
		{"https://*.ngrok.io", false, ""},
		{"https://*.github.io", false, ""},
		{"https://*.example.co.uk", false, "https://*.example.co.uk"},
		{"https://*.my-app.workers.dev", false, "https://*.my-app.workers.dev"},
		{"https://*.cdn.example.com", false, "https://*.cdn.example.com"},
		{"https://my-app.vercel.app", false, "https://my-app.vercel.app"},
		{"https://fonts.googleapis.com", false, "https://fonts.googleapis.com"},
	} {
		got, err := ValidatePermissionOrigin(tc.in, tc.ws)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%q accepted as %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func permissionFixture(t *testing.T, dir, id, permissions string) {
	t.Helper()
	p := filepath.Join(dir, id)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "title: " + id + "\nformat_version: 1\njs: main.js\n" + permissions
	for n, b := range map[string]string{"extension.yaml": manifest, "main.js": "export function activate() {}"} {
		if err := os.WriteFile(filepath.Join(p, n), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManifestPermissionsValidation(t *testing.T) {
	dir := t.TempDir()
	permissionFixture(t, dir, "weather", "permissions:\n  connect: [https://API.example.com, https://api.example.com, wss://live.example.com]\n  img: [https://*.images.example.com]\n  font: [https://fonts.example.com]\n  style: [https://fonts.googleapis.com]\n")
	permissionFixture(t, dir, "typo", "permissions:\n  image: [https://images.example.com]\n")
	permissionFixture(t, dir, "path", "permissions:\n  connect: [https://api.example.com/v1]\n")
	permissionFixture(t, dir, "wsimg", "permissions:\n  img: [wss://live.example.com]\n")
	permissionFixture(t, dir, "suffix", "permissions:\n  connect: [https://*.workers.dev]\n")
	many := make([]string, MaxPermissionSources+1)
	for i := range many {
		many[i] = fmt.Sprintf("https://h%d.example.com", i)
	}
	permissionFixture(t, dir, "many", "permissions:\n  connect: ["+strings.Join(many, ", ")+"]\n")
	m := NewManager()
	if err := m.Reload(dir, []string{"weather"}, "config", false, "r", "config.yaml"); err != nil {
		t.Fatal(err)
	}
	entries := map[string]Entry{}
	for _, e := range m.Status().Entries {
		entries[e.ID] = e
	}
	want := Permissions{Connect: []string{"https://api.example.com", "wss://live.example.com"}, Img: []string{"https://*.images.example.com"}, Font: []string{"https://fonts.example.com"}, Style: []string{"https://fonts.googleapis.com"}}
	if e := entries["weather"]; e.Error != "" || !reflect.DeepEqual(e.Permissions, want) {
		t.Fatalf("weather = %+v", e)
	}
	for id, msg := range map[string]string{"typo": `unknown permission "image"`, "path": "without a path", "wsimg": "only allowed for connect", "suffix": "public suffix", "many": "at most 16 origins"} {
		if !strings.Contains(entries[id].Error, msg) {
			t.Errorf("%s error = %q, want %q", id, entries[id].Error, msg)
		}
	}
}

func TestEnabledPermissionsOnlyFromEnabledHealthyExtensions(t *testing.T) {
	dir := t.TempDir()
	permissionFixture(t, dir, "one", "permissions:\n  connect: [https://a.example.com, https://shared.example.com]\n")
	permissionFixture(t, dir, "two", "permissions:\n  connect: [https://shared.example.com]\n  img: [https://img.example.com]\n  style: [https://fonts.googleapis.com]\n")
	permissionFixture(t, dir, "off", "permissions:\n  connect: [https://disabled.example.com]\n")
	permissionFixture(t, dir, "broken", "permissions:\n  connect: [https://broken.example.com]\n  font: [http://bad.example.com]\n")
	m := NewManager()
	if err := m.Reload(dir, []string{"two", "one", "broken"}, "config", false, "r", "config.yaml"); err != nil {
		t.Fatal(err)
	}
	got := m.EnabledPermissions()
	want := Permissions{Connect: []string{"https://shared.example.com", "https://a.example.com"}, Img: []string{"https://img.example.com"}, Style: []string{"https://fonts.googleapis.com"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EnabledPermissions = %+v, want %+v", got, want)
	}
	if err := m.Reload(dir, []string{"one"}, "config", true, "r", "config.yaml"); err != nil {
		t.Fatal(err)
	}
	if got := m.EnabledPermissions(); !got.Empty() {
		t.Fatalf("disabled process widened policy: %+v", got)
	}
}

func TestPermissionEditsChangeGeneration(t *testing.T) {
	dir := t.TempDir()
	permissionFixture(t, dir, "one", "permissions:\n  connect: [https://a.example.com]\n")
	m := NewManager()
	if err := m.Reload(dir, []string{"one"}, "config", false, "r", "config.yaml"); err != nil {
		t.Fatal(err)
	}
	before := m.Status().Generation
	permissionFixture(t, dir, "one", "permissions:\n  connect: [https://b.example.com]\n")
	if err := m.Reload(dir, []string{"one"}, "config", false, "r", "config.yaml"); err != nil {
		t.Fatal(err)
	}
	if m.Status().Generation == before {
		t.Fatal("a permission edit must produce a new generation so pages reload with the new policy")
	}
}
