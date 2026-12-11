package config

import (
	"fmt"
	"net/url"
	"strings"
)

// ResolveBaseURL resolves a lazy API root at point of use. Only an unset root
// selects fallback; an explicit root resolving empty is an error. API roots
// include any version/proxy prefix, but never a
// query, fragment or userinfo; request paths are appended, not URL-resolved.
func ResolveBaseURL(path, raw, fallback string) (string, error) {
	value, err := Cred(raw).Resolve()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if value == "" {
		if strings.TrimSpace(raw) != "" {
			return "", fmt.Errorf("%s resolved to an empty endpoint", path)
		}
		value = strings.TrimSpace(fallback)
	}
	if value == "" {
		return "", nil
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(value, "#") {
		return "", fmt.Errorf("%s must be an HTTP(S) API root without credentials, query or fragment", path)
	}
	return strings.TrimRight(value, "/"), nil
}
