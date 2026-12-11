package proxyclient

import (
	"strings"
	"testing"
)

func TestBoundWorkerSandboxProfile(t *testing.T) {
	for _, tc := range []struct{ endpoint, port string }{{"https://team:secret@example.test", "443"}, {"http://127.0.0.1", "80"}, {"https://team:secret@example.test:8443", "8443"}} {
		profile, err := (AgyNativeProxy{ProxyURL: tc.endpoint}).workerSandbox()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{`(deny network-outbound)`, `(allow network-outbound (literal "/private/var/run/mDNSResponder"))`, `(remote ip "localhost:*")`, `(remote ip "*:` + tc.port + `")`, `(deny process-exec (literal "/usr/bin/security"))`, `(deny file-read* file-write* (regex #"(^|/)Keychains(/|$)"))`, `(deny mach-lookup`, `com.apple.securityd`, `com.apple.securityd.xpc`, `com.apple.SecurityServer`, `com.apple.security.agent`} {
			if !strings.Contains(profile, s) {
				t.Fatalf("missing sandbox rule: %s", s)
			}
		}
		if strings.Contains(profile, "secret") || strings.Contains(profile, "example.test") || strings.Contains(profile, "*:*") {
			t.Fatal("sandbox contains credentials or an unrestricted outbound rule")
		}
	}
	if _, err := (AgyNativeProxy{ProxyURL: "https://team:secret@example.test:99999"}).workerSandbox(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("invalid proxy port not rejected safely")
	}
}
