package forwardhttp

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// HeaderFilter removes inherited request fields by exact name or prefix.
// It is immutable after compilation; its zero value removes nothing.
type HeaderFilter struct {
	exact    map[string]struct{}
	prefixes []string
}

// CompileHeaderFilter validates and compiles strip_request_headers rules.
func CompileHeaderFilter(rules []string) (HeaderFilter, error) {
	if len(rules) == 0 {
		return HeaderFilter{}, nil
	}
	if len(rules) > 32 {
		return HeaderFilter{}, fmt.Errorf("strip_request_headers: at most 32 entries")
	}
	f := HeaderFilter{exact: make(map[string]struct{})}
	for i, rule := range rules {
		if len(rule) > 128 {
			return HeaderFilter{}, fmt.Errorf("strip_request_headers entry %d: at most 128 bytes", i+1)
		}
		name, prefix := strings.CutSuffix(rule, "*")
		if !httpguts.ValidHeaderFieldName(name) || strings.Contains(name, "*") {
			return HeaderFilter{}, fmt.Errorf("strip_request_headers entry %d: use a name or a single trailing *", i+1)
		}
		name = http.CanonicalHeaderKey(name)
		_, duplicateExact := f.exact[name]
		if (prefix && slices.Contains(f.prefixes, name)) || (!prefix && duplicateExact) {
			return HeaderFilter{}, fmt.Errorf("strip_request_headers entry %d: duplicate rule", i+1)
		}
		if prefix {
			f.prefixes = append(f.prefixes, name)
		} else {
			f.exact[name] = struct{}{}
		}
		if f.matches("Cdn-Loop") || f.matches("Via") {
			return HeaderFilter{}, fmt.Errorf("strip_request_headers entry %d: cannot remove CDN-Loop or Via", i+1)
		}
	}
	return f, nil
}

// Strip deletes matching entries from the outbound copy, including keys that
// were inserted without canonicalizing their spelling.
func (f HeaderFilter) Strip(h http.Header) {
	if len(f.exact) == 0 && len(f.prefixes) == 0 {
		return
	}
	for key := range h {
		if f.matches(http.CanonicalHeaderKey(key)) {
			delete(h, key)
		}
	}
}

func (f HeaderFilter) matches(name string) bool {
	if _, ok := f.exact[name]; ok {
		return true
	}
	for _, prefix := range f.prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
