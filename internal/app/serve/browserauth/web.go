package browserauth

import (
	"fmt"
	"io"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/csp"
)

func NewWebHandler(runtime *Runtime) *Handler {
	base := runtime.Endpoint.BasePath
	publicPath := func(p string) string { return base + p }
	return &Handler{passkey: runtime, basePath: base, web: true, publicPath: publicPath,
		writeHubShell: WriteShell,
		// OAuth callback authorization is its single-use SDK state, not a cookie.
		// Browsers send CSP violation reports without credentials the passkey
		// gate can rely on; the report sink is rate limited and write-only.
		bypass: func(r *http.Request) bool {
			return (r.Method == http.MethodGet && r.URL.Path == "/v1/mcp/oauth/callback") ||
				(r.Method == http.MethodPost && r.URL.Path == csp.ReportPath)
		},
	}
}

func (s *Handler) HandleSecurityPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.writeHubShell(w, r, http.StatusOK, "Security - term-llm", PageConfig{Page: "security", AuthMode: "passkey", BasePath: s.basePath, PasskeyAuth: true, FormAction: s.passkey.Endpoint.SafeReturnPath(r.URL.Query().Get("return"))})
}

func PrintWebStatus(out io.Writer, auth *Handler, display string) {
	fmt.Fprintln(out, "auth: passkey")
	fmt.Fprintf(out, "Web UI: %s\n", auth.passkey.Endpoint.URL.String())
	if auth.passkey.Store.CredentialCount() == 0 {
		fmt.Fprintf(out, "\nFirst-passkey setup: %s\n", auth.passkey.Endpoint.Origin+auth.publicPath("/auth/setup"))
		if display != "" {
			fmt.Fprintf(out, "Enter one-time setup code: %s\n", display)
		}
		fmt.Fprintln(out, "The setup code expires in 10 minutes and can create exactly one passkey.")
	}
}
