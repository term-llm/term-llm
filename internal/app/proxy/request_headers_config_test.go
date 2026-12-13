package proxy

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStripRequestHeadersYAML(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       []string
		wantErr    string
	}{
		{name: "omitted", yaml: "routes: []"},
		{name: "empty", yaml: "strip_request_headers: []", want: []string{}},
		{name: "preserve spelling and order", yaml: "strip_request_headers: [x-Edge, 'X-Internal-*']", want: []string{"x-Edge", "X-Internal-*"}},
		{name: "explicit null", yaml: "strip_request_headers: null", wantErr: "strip_request_headers must be a list"},
		{name: "implicit null", yaml: "strip_request_headers:", wantErr: "strip_request_headers must be a list"},
		{name: "aliased null", yaml: "routes: &missing null\nstrip_request_headers: *missing", wantErr: "strip_request_headers must be a list"},
		{name: "merged null", yaml: "<<: {strip_request_headers: null}", wantErr: "strip_request_headers must be a list"},
		{name: "overridden merge", yaml: "<<: {strip_request_headers: null}\nstrip_request_headers: []", want: []string{}},
		{name: "null item", yaml: "strip_request_headers: [X-Edge, null]", wantErr: "strip_request_headers entry 2: expected a string"},
		{name: "non-string item", yaml: "strip_request_headers: [123]", wantErr: "strip_request_headers entry 1: expected a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := decodeConfig([]byte(tc.yaml))
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("decode error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || (c.StripRequestHeaders == nil) != (tc.want == nil) || !slices.Equal(c.StripRequestHeaders, tc.want) {
				t.Fatalf("decoded rules = %#v, want %#v, err = %v", c.StripRequestHeaders, tc.want, err)
			}
		})
	}
}

func TestStripRequestHeadersFileLifecycle(t *testing.T) {
	s := testService(t)
	opts := s.opts
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	opts.ConfigFile = filepath.Join(dir, "proxy.yaml")
	bootstrap := filepath.Join(dir, "account.json")
	if err := os.WriteFile(bootstrap, []byte(`{"mode":"shared_vault"}`), 0600); err != nil {
		t.Fatal(err)
	}
	refs := fmt.Sprintf("accounts:\n  fixture:\n    kind: claude-bin\n    file: %q\n", bootstrap)
	writeConfig := func(content string) {
		t.Helper()
		if err := os.WriteFile(opts.ConfigFile, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const invalid = "routes: []\nstrip_request_headers: ['V*']\n"
	writeConfig(invalid + refs)
	if unexpected, err := Open(opts); err == nil {
		unexpected.Close()
		t.Fatal("startup accepted invalid header rule")
	} else if !strings.Contains(err.Error(), "strip_request_headers entry 1") {
		t.Fatalf("startup error = %v", err)
	}

	writeConfig("routes: []\nstrip_request_headers: [X-Edge]\n")
	fileService, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer fileService.Close()
	assertAccounts := func(want int) {
		t.Helper()
		accounts, err := fileService.store.accountInfos()
		if err != nil || len(accounts) != want {
			t.Fatalf("stored accounts = %v, want %d, err = %v", accounts, want, err)
		}
	}
	assertAccounts(0)
	cookie, csrf := loginAdmin(t, fileService)
	want := []string{"X-Edge"}
	assertRequestHeaderRules(t, fileService, cookie, csrf, want)
	active := fileService.snap
	if w := adminRequest(fileService, "PUT", "strip-request-headers", map[string]any{"revision": active.revision, "strip_request_headers": []string{}}, cookie, csrf); w.Code != http.StatusConflict || fileService.snap != active {
		t.Fatalf("file-mode save: %d %s", w.Code, w.Body)
	}
	writeConfig(invalid + refs)
	if w := adminRequest(fileService, "POST", "reload", nil, cookie, csrf); w.Code != http.StatusBadRequest || fileService.snap != active {
		t.Fatalf("invalid reload: %d %s", w.Code, w.Body)
	}
	assertAccounts(0)
	assertRequestHeaderRules(t, fileService, cookie, csrf, want)
	writeConfig("routes: []\n" + refs)
	proxyResponse[map[string]int64](t, adminRequest(fileService, "POST", "reload", nil, cookie, csrf), http.StatusOK)
	assertAccounts(1)
	assertRequestHeaderRules(t, fileService, cookie, csrf, nil)
}
