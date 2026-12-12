package extensions

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/publicsuffix"
	"gopkg.in/yaml.v3"
)

// MaxPermissionSources bounds the hosts one extension may declare per directive.
const MaxPermissionSources = 16

// Permissions are the network origins an extension declares in extension.yaml.
// Enabled extensions' origins are added to the web UI Content-Security-Policy,
// which is page-wide: every extension (and the app) can reach them.
type Permissions struct {
	Connect []string `yaml:"connect" json:"connect,omitempty"`
	Img     []string `yaml:"img" json:"img,omitempty"`
	Font    []string `yaml:"font" json:"font,omitempty"`
	Style   []string `yaml:"style" json:"style,omitempty"`
}

// UnmarshalYAML rejects unknown permission kinds so a typo such as "image"
// fails loudly instead of silently granting nothing.
func (p *Permissions) UnmarshalYAML(node *yaml.Node) error {
	var raw map[string][]string
	if err := node.Decode(&raw); err != nil {
		return fmt.Errorf("permissions must map connect, img, font or style to lists of origins")
	}
	for key, values := range raw {
		switch key {
		case "connect":
			p.Connect = values
		case "img":
			p.Img = values
		case "font":
			p.Font = values
		case "style":
			p.Style = values
		default:
			return fmt.Errorf("unknown permission %q (supported: connect, img, font, style)", key)
		}
	}
	return nil
}

// Empty reports whether no origins are declared.
func (p Permissions) Empty() bool { return len(p.Connect)+len(p.Img)+len(p.Font)+len(p.Style) == 0 }

// normalize validates every origin and lower-cases and de-duplicates the lists.
func (p *Permissions) normalize() error {
	for _, list := range []struct {
		name   string
		values *[]string
		ws     bool
	}{{"connect", &p.Connect, true}, {"img", &p.Img, false}, {"font", &p.Font, false}, {"style", &p.Style, false}} {
		if len(*list.values) > MaxPermissionSources {
			return fmt.Errorf("permissions.%s: at most %d origins", list.name, MaxPermissionSources)
		}
		out := []string{}
		seen := map[string]bool{}
		for _, value := range *list.values {
			origin, err := ValidatePermissionOrigin(value, list.ws)
			if err != nil {
				return fmt.Errorf("permissions.%s: %w", list.name, err)
			}
			if !seen[origin] {
				seen[origin] = true
				out = append(out, origin)
			}
		}
		if len(out) == 0 {
			out = nil
		}
		*list.values = out
	}
	return nil
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidatePermissionOrigin returns the canonical form of a declared origin.
// Accepted: https://host[:port] (including IPv4 literals),
// https://*.domain[:port] where domain is registrable, not a public suffix
// (the wildcard covers subdomains only), http://localhost[:port] and http://127.0.0.1[:port] for
// development, and wss:// equivalents when ws is true. Paths, queries,
// credentials, bare "*" and other schemes are rejected.
func ValidatePermissionOrigin(value string, ws bool) (string, error) {
	origin := strings.ToLower(strings.TrimSpace(value))
	scheme, hostport, ok := strings.Cut(origin, "://")
	if !ok || hostport == "" {
		return "", fmt.Errorf("%q must be an origin such as https://api.example.com", value)
	}
	if strings.ContainsAny(hostport, "/?#@\\ \t;,'\"[]") {
		return "", fmt.Errorf("%q must be a bare origin without a path, query or credentials", value)
	}
	host, port := hostport, ""
	if h, p, found := strings.Cut(hostport, ":"); found {
		host, port = h, p
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", fmt.Errorf("%q has an invalid port", value)
		}
	}
	local := host == "localhost" || host == "127.0.0.1"
	switch scheme {
	case "https":
	case "wss":
		if !ws {
			return "", fmt.Errorf("%q: wss: origins are only allowed for connect", value)
		}
	case "http", "ws":
		if !local || (scheme == "ws" && !ws) {
			return "", fmt.Errorf("%q must use https (http is only allowed for localhost)", value)
		}
	default:
		return "", fmt.Errorf("%q must use https", value)
	}
	if err := validatePermissionHost(host); err != nil {
		return "", fmt.Errorf("%q: %w", value, err)
	}
	return origin, nil
}

func validatePermissionHost(host string) error {
	name := strings.TrimPrefix(host, "*.")
	if strings.Contains(name, "*") {
		return fmt.Errorf("wildcards are only allowed as a leading *. label")
	}
	if net.ParseIP(name) != nil {
		if name != host {
			return fmt.Errorf("an IP address cannot have a wildcard")
		}
		return nil
	}
	labels := strings.Split(name, ".")
	if len(name) > 253 || (len(labels) < 2 && name != "localhost") || (name != host && len(labels) < 2) {
		return fmt.Errorf("host must be a full domain name")
	}
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return fmt.Errorf("host has an invalid label %q", label)
		}
	}
	if name != host {
		// *.workers.dev or *.co.uk would cover every tenant of a shared suffix.
		if suffix, _ := publicsuffix.PublicSuffix(name); suffix == name {
			return fmt.Errorf("a wildcard cannot cover the public suffix %q; name the registrable domain", name)
		}
		if _, err := publicsuffix.EffectiveTLDPlusOne(name); err != nil {
			return fmt.Errorf("a wildcard needs a registrable domain: %w", err)
		}
	}
	return nil
}

// EnabledPermissions merges the origins of enabled, error-free extensions in
// enablement order. Disabled extensions never widen the policy.
func (m *Manager) EnabledPermissions() Permissions {
	s := m.Status()
	var merged Permissions
	if s.Disabled {
		return merged
	}
	seen := map[string]bool{}
	add := func(dst *[]string, kind string, values []string) {
		for _, v := range values {
			if key := kind + " " + v; !seen[key] {
				seen[key] = true
				*dst = append(*dst, v)
			}
		}
	}
	for _, id := range s.Enabled {
		for _, e := range s.Entries {
			if e.ID != id || e.Error != "" {
				continue
			}
			add(&merged.Connect, "connect", e.Permissions.Connect)
			add(&merged.Img, "img", e.Permissions.Img)
			add(&merged.Font, "font", e.Permissions.Font)
			add(&merged.Style, "style", e.Permissions.Style)
		}
	}
	return merged
}
