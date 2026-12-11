package proxy

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/pathpolicy"
	"golang.org/x/net/http/httpguts"
)

// validatePolicy checks syntax only: account existence and origin scope are
// validated by the trusted account integration before activation/dispatch.
func validatePolicy(r *Route) error {
	if r.Account != "" && !slug.MatchString(r.Account) {
		return fmt.Errorf("invalid account name")
	}
	if r.Redirects != "" && r.Redirects != "passthrough" && r.Redirects != "refuse" {
		return fmt.Errorf("redirects must be passthrough or refuse")
	}
	if r.Usage != "" && r.Usage != "off" && r.Usage != "auto" {
		return fmt.Errorf("usage must be off or auto")
	}
	if len(r.Allow) > 128 {
		return fmt.Errorf("at most 128 allow rules")
	}
	seen := map[string]bool{}
	for _, rule := range r.Allow {
		method, p, ok := strings.Cut(rule, " ")
		if r.Account != "" && strings.HasSuffix(p, "/*") && !strings.HasPrefix(p, "=") {
			return fmt.Errorf("catch-all allow rules are not permitted on account routes")
		}
		if !ok || !httpguts.ValidHeaderFieldName(method) || method != strings.ToUpper(method) || method == "CONNECT" ||
			strings.ContainsRune(method, '*') || !validAllowPath(p) || seen[rule] {
			return fmt.Errorf("allow rules must be unique canonical METHOD /prefix, METHOD =/path or METHOD /prefix/* entries")
		}
		seen[rule] = true
	}
	// Rule order has no meaning and must not cause needless regrants.
	r.Allow = append([]string(nil), r.Allow...)
	sort.Strings(r.Allow)
	return nil
}

// Path checks live in pathpolicy; these names keep proxy call sites short.
var (
	safePath            = pathpolicy.Safe
	validAllowPath      = pathpolicy.ValidAllowPath
	canonicalPolicyPath = pathpolicy.Canonical
	allowEntryMatches   = pathpolicy.EntryMatches
)

func policyAllows(r Route, method, p string) bool { return pathpolicy.Allows(r.Allow, method, p) }

// ResponseBodyTap is an optional response-only observer seam. It must preserve
// bytes/backpressure and leave resp.Body with the same Close ownership. For 101 it
// must also preserve io.ReadWriteCloser and support concurrent Close/Read/Write.
// Installed before serving requests.
type ResponseBodyTap func(Route, *http.Response, *Record)
