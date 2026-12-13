package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"gopkg.in/yaml.v3"
)

const maxConfig = 1 << 20

var slug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type Auth struct {
	Header string `json:"header" yaml:"header"`
	Prefix string `json:"prefix" yaml:"prefix,omitempty"`
}
type HeaderRule = forwardhttp.HeaderRule

// RouteRule maps a canonical subpath of the parent mount to one fixed upstream.
// Caller authentication and allow policies apply only to the selected rule.
type RouteRule struct {
	PathPrefix string                `json:"path_prefix" yaml:"path_prefix"`
	Upstream   string                `json:"upstream" yaml:"upstream"`
	CallerAuth Auth                  `json:"caller_auth" yaml:"caller_auth"`
	SetHeaders map[string]HeaderRule `json:"set_headers" yaml:"set_headers"`
	Allow      []string              `json:"allow,omitempty" yaml:"allow,omitempty"`
}

type Route struct {
	ClientValues       []string `json:"client_values,omitempty" yaml:"client_values,omitempty"`
	RateLimitPerMinute *int     `json:"rate_limit_per_minute,omitempty" yaml:"rate_limit_per_minute,omitempty"`
	relay              bool
	Rules              []RouteRule           `json:"rules,omitempty" yaml:"rules,omitempty"`
	Billing            string                `json:"billing,omitempty" yaml:"billing,omitempty"`
	Account            string                `json:"account,omitempty" yaml:"account,omitempty"`
	WebSocket          bool                  `json:"websocket,omitempty" yaml:"websocket,omitempty"`
	Allow              []string              `json:"allow,omitempty" yaml:"allow,omitempty"`
	Redirects          string                `json:"redirects,omitempty" yaml:"redirects,omitempty"`
	Usage              string                `json:"usage,omitempty" yaml:"usage,omitempty"`
	Name               string                `json:"name" yaml:"name"`
	Provider           string                `json:"provider" yaml:"provider"`
	Profile            string                `json:"profile,omitempty" yaml:"profile,omitempty"`
	LocalPrefix        string                `json:"local_prefix" yaml:"local_prefix"`
	Upstream           string                `json:"upstream" yaml:"upstream"`
	Enabled            bool                  `json:"enabled" yaml:"enabled"`
	AllowHTTP          bool                  `json:"allow_insecure_http" yaml:"allow_insecure_http,omitempty"`
	CallerAuth         Auth                  `json:"caller_auth" yaml:"caller_auth"`
	SetHeaders         map[string]HeaderRule `json:"set_headers" yaml:"set_headers"`
	RequestIDHeader    string                `json:"request_id_header,omitempty" yaml:"request_id_header,omitempty"`
}
type Provider struct {
	Label  string                             `json:"label" yaml:"label"`
	Family string                             `json:"family,omitempty" yaml:"family,omitempty"`
	Client *proxyprofile.ClientProviderConfig `json:"client,omitempty" yaml:"client,omitempty"`
}
type SecretRef struct {
	File   string `json:"file,omitempty" yaml:"file,omitempty"`
	Stored string `json:"stored,omitempty" yaml:"stored,omitempty"`
}
type Config struct {
	Accounts            map[string]AccountRef `json:"accounts,omitempty" yaml:"accounts,omitempty"`
	Money               MoneySettings         `json:"money,omitempty" yaml:"money,omitempty"`
	Routes              []Route               `json:"routes" yaml:"routes"`
	Providers           map[string]Provider   `json:"providers" yaml:"providers"`
	Defaults            map[string]string     `json:"defaults,omitempty" yaml:"defaults,omitempty"`
	Secrets             map[string]SecretRef  `json:"secrets" yaml:"secrets,omitempty"`
	StripRequestHeaders []string              `json:"strip_request_headers,omitzero" yaml:"strip_request_headers"`
}
type material struct{ Value string }
type activeRoute struct {
	Route
	target             *url.URL
	origin             string
	authority          string
	legacySRVAuthority string
	headers            http.Header
	rules              []activeRoute // Private destinations; every copy shares the parent authority.
	pathPrefix         string
	credentialHeaders  []string
}
type snapshot struct {
	config              Config
	revision            int64
	routes              []activeRoute
	secrets             map[string]material
	upstreams           map[string]string // SRV references and their pinned HTTPS destinations.
	stripRequestHeaders forwardhttp.HeaderFilter
}

// Origin normalizes an HTTP(S) upstream origin, including the effective port.
func Origin(raw string) (string, error) { return forwardhttp.Origin(raw) }

func decodeConfig(data []byte) (Config, error) {
	var c Config
	if len(data) > maxConfig {
		return c, fmt.Errorf("configuration exceeds 1 MiB")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid YAML configuration (check fields and types)")
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return c, fmt.Errorf("configuration must contain one document")
	}
	// Inspect the YAML nodes too: decoding into []string alone silently drops
	// null entries and coerces numbers and booleans to strings.
	var root yaml.Node
	var fields map[string]yaml.Node
	if yaml.Unmarshal(data, &root) != nil || len(root.Content) == 0 || root.Decode(&fields) != nil {
		return c, fmt.Errorf("invalid YAML configuration (check fields and types)")
	}
	if field, ok := fields["strip_request_headers"]; ok {
		var entries []yaml.Node
		if err := field.Decode(&entries); err != nil || entries == nil {
			return c, fmt.Errorf("strip_request_headers must be a list")
		}
		for i, entry := range entries {
			if entry.ShortTag() != "!!str" {
				return c, fmt.Errorf("strip_request_headers entry %d: expected a string", i+1)
			}
		}
	}
	// Omitted enabled means enabled in operator/import YAML; JSON updates are explicit.
	keys := root.Content[0].Content
	for i := 0; i+1 < len(keys); i += 2 {
		if keys[i].Value != "routes" {
			continue
		}
		for j, item := range keys[i+1].Content {
			found := false
			for k := 0; k+1 < len(item.Content); k += 2 {
				found = found || item.Content[k].Value == "enabled"
			}
			if !found && j < len(c.Routes) {
				c.Routes[j].Enabled = true
			}
		}
	}
	return c, nil
}
func privateFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open private credential file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || fileprivacy.CheckFile(st) != nil || st.Size() > limit {
		return nil, fmt.Errorf("credential file must be a private regular file within size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, fmt.Errorf("cannot read credential file")
	}
	return b, nil
}
func fileConfig(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("cannot open operator configuration")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if err != nil {
		return Config{}, fmt.Errorf("cannot read operator configuration")
	}
	c, err := decodeCurrentConfig(b)
	if err == nil {
		// File startup and reload must reject bad rules before bootstrapping accounts.
		_, err = forwardhttp.CompileHeaderFilter(c.StripRequestHeaders)
	}
	return c, err
}
func resolveSecrets(c Config, stored map[string]material, adminFile string, fileMode bool, protected ...string) (map[string]material, error) {
	out := make(map[string]material)
	protected = append(protected, adminFile)
	for name, ref := range c.Secrets {
		if !slug.MatchString(name) {
			return nil, fmt.Errorf("invalid secret name")
		}
		if (ref.File == "") == (ref.Stored == "") {
			return nil, fmt.Errorf("secret %s needs exactly one source", name)
		}
		if ref.Stored != "" && ref.Stored != name {
			return nil, fmt.Errorf("stored secret reference must match its declared name")
		}
		if ref.File != "" {
			if !fileMode {
				return nil, fmt.Errorf("file secret references are operator-only")
			}
			info, e := os.Stat(ref.File)
			if e != nil || forbiddenSecretFile(ref.File, info, protected) {
				return nil, fmt.Errorf("secret file unavailable or forbidden")
			}
			b, e := privateFile(ref.File, 16<<10)
			if e != nil {
				return nil, e
			}
			value := strings.TrimRight(string(b), "\r\n")
			if value == "" {
				return nil, fmt.Errorf("credential file must contain a nonempty secret")
			}
			out[name] = material{Value: value}
		} else {
			v, ok := stored[ref.Stored]
			if !ok {
				continue
			}
			out[name] = v
		}
	}
	// UI-managed stored secrets are implicitly declared and never exported as values.
	if !fileMode {
		for name, v := range stored {
			out[name] = v
		}
	}
	return out, nil
}
func compile(c Config, revision int64, secrets map[string]material) (*snapshot, error) {
	return compileWithDiscovery(c, revision, secrets, nil)
}

func compileWithDiscovery(c Config, revision int64, secrets map[string]material, previous map[string]string) (*snapshot, error) {
	if err := validateConfigStructure(c); err != nil {
		return nil, err
	}
	if err := ValidateMoneySettings(c.Money); err != nil {
		return nil, err
	}
	for _, r := range c.Routes {
		switch r.Billing {
		case "", "unspecified", "pay_as_you_go", "plan", "local":
		default:
			return nil, fmt.Errorf("invalid route billing")
		}
	}
	if c.Routes == nil {
		c.Routes = []Route{}
	} else {
		c.Routes = slices.Clone(c.Routes)
	}
	filter, err := forwardhttp.CompileHeaderFilter(c.StripRequestHeaders)
	if err != nil {
		return nil, err
	}
	c.StripRequestHeaders = append([]string{}, c.StripRequestHeaders...)
	discovery := upstreamDiscovery{previous: previous}
	s := &snapshot{config: c, revision: revision, secrets: secrets, stripRequestHeaders: filter}
	for i := range s.config.Routes {
		r := &s.config.Routes[i]
		if err := validatePrefix(*r, s.routes); err != nil {
			return nil, err
		}
		r.relay = c.Providers[r.Provider].Family == relayFamily
		ar, err := compileRoute(r, secrets, &discovery)
		if err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Name, err)
		}
		client := c.Providers[r.Provider].Client // static provider headers; route substitutions win
		ar.headers = client.MergeUpstreamHeaders(ar.headers)
		for i := range ar.rules {
			ar.rules[i].headers = client.MergeUpstreamHeaders(ar.rules[i].headers)
		}
		s.routes = append(s.routes, ar)
	}
	s.upstreams = discovery.resolved
	return s, nil
}

func validatePrefix(r Route, routes []activeRoute) error {
	if !safePath(r.LocalPrefix) || r.LocalPrefix == "/" || !strings.HasSuffix(r.LocalPrefix, "/") || strings.Contains(r.LocalPrefix, "%") || strings.Contains(r.LocalPrefix, "//") {
		return fmt.Errorf("route %s needs a canonical non-root prefix ending in /", r.Name)
	}
	for _, reserved := range []string{"/_proxy/", "/healthz/", "/assets/"} {
		if strings.HasPrefix(r.LocalPrefix, reserved) || strings.HasPrefix(reserved, r.LocalPrefix) {
			return fmt.Errorf("route prefix is reserved")
		}
	}
	for _, other := range routes {
		if strings.HasPrefix(r.LocalPrefix, other.LocalPrefix) || strings.HasPrefix(other.LocalPrefix, r.LocalPrefix) {
			return fmt.Errorf("local route prefixes cannot overlap")
		}
	}
	return nil
}

func compileHeaders(r Route, secrets map[string]material) (http.Header, error) {
	return forwardhttp.CompileHeaders(r.SetHeaders, r.Enabled, slug.MatchString, func(name string) (string, bool) {
		m, ok := secrets[name]
		return m.Value, ok
	})
}

func routeAuthority(r Route, origin string, u *url.URL) string {
	return routeScope(r).Destination(r.Upstream, origin, u)
}

func routeScope(r Route) grantscope.Scope {
	scope := grantscope.Scope{Account: r.Account, WebSocket: r.WebSocket, Allow: r.Allow, Rules: make([]grantscope.HeaderRule, 0, len(r.SetHeaders))}
	for key, v := range r.SetHeaders {
		scope.Rules = append(scope.Rules, grantscope.HeaderRule{Header: strings.ToLower(key), Secret: v.Secret, Prefix: v.Prefix, Value: v.Value})
	}
	if r.relay {
		scope.CallerAuthHeader = strings.ToLower(r.CallerAuth.Header)
		scope.CallerAuthPrefix = r.CallerAuth.Prefix
		scope.Redirects = r.Redirects
		scope.ClientValues = grantscope.HeaderNames(r.ClientValues)
	}
	return scope
}
