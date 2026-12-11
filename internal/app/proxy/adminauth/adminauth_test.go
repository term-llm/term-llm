package adminauth

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/passkeyauth"
)

func TestBearer(t *testing.T) {
	secret := strings.Repeat("s", 64)
	hash := Hash(secret)
	for _, test := range []struct {
		name   string
		hash   string
		header http.Header
		want   Result
	}{
		{"unconfigured ignores headers", "", http.Header{"Authorization": {"Bearer " + secret}}, Absent},
		{"absent", hash, http.Header{}, Absent},
		{"bearer", hash, http.Header{"Authorization": {"Bearer " + secret}}, Valid},
		{"case-insensitive scheme", hash, http.Header{"Authorization": {"bEaReR  " + secret + " "}}, Valid},
		{"x-api-key", hash, http.Header{"X-Api-Key": {secret}}, Valid},
		{"wrong secret", hash, http.Header{"X-Api-Key": {secret + "x"}}, Invalid},
		{"other scheme ignored", hash, http.Header{"Authorization": {"Basic " + secret}}, Absent},
		{"basic plus key", hash, http.Header{"Authorization": {"Basic Zm9vOmJhcg=="}, "X-Api-Key": {secret}}, Valid},
		{"empty bearer", hash, http.Header{"Authorization": {"Bearer "}}, Invalid},
		{"bare bearer", hash, http.Header{"Authorization": {"Bearer"}}, Invalid},
		{"duplicate", hash, http.Header{"X-Api-Key": {secret, secret}}, Invalid},
		{"both", hash, http.Header{"Authorization": {"Bearer " + secret}, "X-Api-Key": {secret}}, Invalid},
		{"rejected prefix", Hash("sk-x-" + secret), http.Header{"X-Api-Key": {"sk-x-" + secret}}, Invalid},
	} {
		if got := Bearer(test.header, test.hash, "sk-x-"); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

func TestMutationAndCandidatePolicy(t *testing.T) {
	csrf := CSRF(Hash("secret"))
	for _, test := range []struct {
		name   string
		header http.Header
		want   bool
	}{
		{"non-browser", http.Header{}, true},
		{"browser with CSRF", http.Header{"Origin": {"https://p.test"}, "X-Csrf-Token": {csrf}}, true},
		{"browser without CSRF", http.Header{"Origin": {"https://p.test"}}, false},
		{"fetch metadata without CSRF", http.Header{"Sec-Fetch-Site": {"same-origin"}}, false},
		{"empty origin header", http.Header{"Origin": {""}}, false},
	} {
		if got := MutationAllowed(test.header, csrf); got != test.want {
			t.Errorf("%s: got %v", test.name, got)
		}
	}
	if MutationAllowed(http.Header{"Origin": {"https://evil.test"}}, "") {
		t.Fatal("empty CSRF token allowed a browser mutation")
	}
	key := http.Header{"X-Api-Key": {"x"}}
	if !NonBrowserCandidate("state", key) || NonBrowserCandidate("state", http.Header{}) ||
		NonBrowserCandidate("login", key) || NonBrowserCandidate("auth/sessions/revoke", key) ||
		NonBrowserCandidate("state", http.Header{"X-Api-Key": {"x"}, "Sec-Fetch-Site": {"none"}}) ||
		NonBrowserCandidate("state", http.Header{"X-Api-Key": {"x"}, "Origin": {""}}) ||
		NonBrowserCandidate("state", http.Header{"X-Api-Key": {"x"}, "Origin": {"", "https://evil.test"}}) {
		t.Fatal("candidate policy changed")
	}
}

func TestThrottle(t *testing.T) {
	var th Throttle
	now := time.Now()
	for i := 0; i < 8; i++ {
		if th.Fail("peer", now) {
			t.Fatalf("attempt %d limited", i)
		}
	}
	if !th.Fail("peer", now) {
		t.Fatal("ninth attempt not limited")
	}
	if th.Fail("peer", now.Add(time.Minute+time.Second)) {
		t.Fatal("window did not expire")
	}
	th.Clear("peer")
	for i := 0; th.Len() < 1024; i++ {
		th.Fail(strconv.Itoa(i), now)
	}
	if !th.Fail("new", now) || th.Len() != 1024 {
		t.Fatal("full map admitted a new key")
	}
}

func TestHTTPSOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Proxy.Example.test/":     "https://proxy.example.test",
		"https://proxy.example.test:443":  "https://proxy.example.test",
		"https://proxy.example.test:8443": "https://proxy.example.test:8443",
		"https://Proxy.Example.test:8443": "https://proxy.example.test:8443",
		"https://[::1]:8443":              "https://[::1]:8443",
		"https://[::1]":                   "https://[::1]",
		"http://proxy.example.test":       "",
		"https://proxy.example.test/x":    "",
	} {
		got, err := HTTPSOrigin(raw)
		if want == "" && err == nil || want != "" && got != want {
			t.Errorf("%s: got %q, %v", raw, got, err)
		}
	}
}

func TestSecretProvisioning(t *testing.T) {
	secret := strings.Repeat("0123456789abcdef", 4)
	if _, err := ParseSecret([]byte("sk-x-"+secret), "sk-x-"); err == nil {
		t.Fatal("reserved admin API key prefix accepted as operator secret")
	}
	hash, err := ParseSecret([]byte(secret+"\n"), "sk-x-")
	if err != nil || hash != Hash(secret) {
		t.Fatalf("ParseSecret = %q, %v", hash, err)
	}
	path := filepath.Join(t.TempDir(), "bootstrap")
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := HostGrant(passkeyauth.GrantBootstrap, path, true, hash); err == nil {
		t.Fatal("one-use host secret may equal the persistent operator secret")
	}
	if _, err := HostGrant(passkeyauth.GrantBootstrap, path, true, Hash(secret+"x")); err != nil {
		t.Fatalf("distinct host secret rejected: %v", err)
	}
	if _, err := HostGrant(passkeyauth.GrantBootstrap, path, false, hash); err == nil {
		t.Fatal("configured bootstrap file reused after enrollment")
	}
	if _, err := HostGrant(passkeyauth.GrantRecovery, path+".gone", false, hash); err != nil {
		t.Fatalf("missing disabled file rejected: %v", err)
	}
	if _, err := HostGrant(passkeyauth.GrantRecovery, path+".gone", true, hash); err == nil {
		t.Fatal("missing enabled file accepted")
	}
}
