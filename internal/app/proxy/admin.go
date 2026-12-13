package proxy

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/adminauth"
	"github.com/term-llm/term-llm/internal/serveui"
	"gopkg.in/yaml.v3"
)

func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, message string) {
	jsonReply(w, status, map[string]string{"error": message})
}
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		fail(w, 415, "Use application/json")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConfig))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "Invalid JSON fields or body size")
		return false
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		fail(w, 400, "Expected one JSON value")
		return false
	}
	return true
}
func (s *Service) browserOrigin(r *http.Request) (string, bool) {
	if s.opts.PublicURL != "" {
		u, _ := url.Parse(s.opts.PublicURL)
		return s.opts.PublicURL, strings.EqualFold(r.Host, u.Host)
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	allowed := strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host, allowed
}
func (s *Service) admin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	// Bound slow admin bodies without imposing a short upstream stream deadline.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(15 * time.Second))
	defer http.NewResponseController(w).SetReadDeadline(time.Time{})
	origin, allowed := s.browserOrigin(r)
	if !allowed {
		fail(w, 403, "Admin Host is not allowed; use loopback or --public-url")
		return
	}
	if r.Header.Get("Origin") != "" && r.Header.Get("Origin") != origin {
		fail(w, 403, "Cross-origin administration is not allowed")
		return
	}
	mutation := r.Method != "GET" && r.Method != "HEAD"
	// A non-browser caller presenting the operator header defers its Origin
	// check until the header is authenticated (and throttled) below.
	apiPath, isAPI := strings.CutPrefix(r.URL.Path, "/_proxy/api/")
	originless := mutation && isAPI && adminauth.NonBrowserCandidate(apiPath, r.Header) && adminauth.Bearer(r.Header, s.adminHash, adminKeyPrefix) != adminauth.Absent
	if mutation && !originless && r.Header.Get("Origin") != origin {
		fail(w, 403, "A matching Origin is required")
		return
	}
	if r.URL.Path == "/" {
		http.Redirect(w, r, "/_proxy/", http.StatusSeeOther)
		return
	}
	if r.URL.Path == "/_proxy/" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		v := url.QueryEscape(serveui.ProxyAssetVersion())
		_, _ = fmt.Fprintf(w, adminShell, v, v)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_proxy/assets/") && r.Method == "GET" {
		name := strings.TrimPrefix(r.URL.Path, "/_proxy/assets/")
		if name == "favicon.svg" {
			w.Header().Set("Content-Type", "image/svg+xml")
			io.WriteString(w, proxyFavicon)
			return
		}
		if name != "proxy.js" && name != "proxy.css" {
			http.NotFound(w, r)
			return
		}
		data, err := serveui.StaticAsset("dist/" + name)
		if err != nil {
			fail(w, 503, "Proxy assets missing: run make frontend")
			return
		}
		if name == "proxy.js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		cacheControl := "no-cache"
		if r.URL.Query().Get("v") == serveui.ProxyAssetVersion() {
			cacheControl = "public, max-age=31536000, immutable"
		}
		w.Header().Set("Cache-Control", cacheControl)
		w.Write(data)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/_proxy/api/")
	if path == "auth/status" && r.Method == "GET" {
		s.authStatus(w, r)
		return
	}
	if s.passkey != nil && strings.HasPrefix(path, "auth/") {
		s.passkeyAPI(w, r, strings.TrimPrefix(path, "auth/"))
		return
	}
	if s.passkey == nil && path == "login" && r.Method == "POST" {
		s.login(w, r)
		return
	}
	sess, ok := s.getSession(r)
	if !ok {
		var handled bool
		if sess, ok, handled = s.bearerSession(w, r, true); handled {
			return
		}
	}
	if !ok {
		fail(w, 401, "Sign in to administer this proxy")
		return
	}
	if originless && !sess.bearer {
		fail(w, 403, "A matching Origin is required")
		return
	}
	if mutation {
		allowed := subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sess.csrf)) == 1
		if sess.bearer {
			allowed = adminauth.MutationAllowed(r.Header, sess.csrf)
		}
		if !allowed {
			fail(w, 403, "Session changed; refresh and try again")
			return
		}
	}
	s.adminAPI(w, r, path, sess)
}

const adminShell = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark"><title>Credential proxy · term-llm</title><link rel="icon" type="image/svg+xml" href="/_proxy/assets/favicon.svg"><link rel="stylesheet" href="/_proxy/assets/proxy.css?v=%s"><script type="module" src="/_proxy/assets/proxy.js?v=%s"></script></head><body><div id="proxy-app"><p>Loading credential proxy…</p></div><noscript>This administration UI requires JavaScript. Forwarding does not.</noscript></body></html>`

func (s *Service) getSession(r *http.Request) (session, bool) {
	if s.passkey != nil {
		s.passkey.mu.Lock()
		defer s.passkey.mu.Unlock()
		return s.passkeySession(r)
	}
	cookie, err := r.Cookie("tlp_admin")
	if err != nil {
		return session{}, false
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	key := hashToken(cookie.Value)
	sess, ok := s.sessions[key]
	if !ok || time.Now().After(sess.expires) {
		delete(s.sessions, key)
		return session{}, false
	}
	return sess, true
}
func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	peer, _, _ := net.SplitHostPort(r.RemoteAddr)
	now := time.Now()
	// A strong, valid admin credential is never locked out by a bad-attempt
	// bucket shared by clients behind a reverse proxy. Hash/compare is bounded
	// and constant-time; throttling limits only invalid guesses and map growth.
	if subtle.ConstantTimeCompare([]byte(hashToken(in.Token)), []byte(s.adminHash)) != 1 {
		if s.badSecrets.Fail(peer, now) {
			w.Header().Set("Retry-After", "60")
			fail(w, 429, "Too many invalid sign-in attempts; wait one minute")
		} else {
			fail(w, 401, "Admin credential not recognized")
		}
		return
	}
	s.badSecrets.Clear(peer)
	token := randomToken("admin_")
	sess := session{csrf: randomToken("csrf_"), expires: now.Add(8 * time.Hour)}
	s.authMu.Lock()
	for key, v := range s.sessions {
		if now.After(v.expires) {
			delete(s.sessions, key)
		}
	}
	if len(s.sessions) >= 64 {
		s.authMu.Unlock()
		fail(w, 429, "Session limit reached; sign out another browser or restart")
		return
	}
	s.sessions[hashToken(token)] = sess
	s.authMu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "tlp_admin", Value: token, Path: "/_proxy/", HttpOnly: true, Secure: s.opts.PublicURL != "" || r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: 8 * 3600})
	jsonReply(w, 200, map[string]string{"csrf": sess.csrf})
}
func (s *Service) adminAPI(w http.ResponseWriter, r *http.Request, path string, sess session) {
	if s.payloadDebugAPI(w, r, path) {
		return
	}
	if s.moneyAPI(w, r, path) || s.nativeUsageAPI(w, r, path) || s.relayPreviewAPI(w, r, path) {
		return
	}
	switch {
	case (path == "chatgpt/setup" || path == "grok/setup" || path == "copilot/setup") && (r.Method == http.MethodPost || r.Method == http.MethodGet || r.Method == http.MethodDelete):
		s.deviceSetupAPI(w, r, sess, strings.TrimSuffix(path, "/setup"))
	case path == "claude/setup" && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
		s.nativeSetupAPI(w, r, claudeSetup)
	case path == "agy/setup" && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
		s.nativeSetupAPI(w, r, agySetup)
	case path == "accounts" && (r.Method == "GET" || r.Method == "POST" || r.Method == "PUT" || r.Method == "DELETE"):
		s.accountsAPI(w, r, sess)
	case path == "admin-keys" && r.Method == http.MethodPost:
		s.createAdminKey(w, r, sess)
	case path == "admin-keys" && r.Method == http.MethodDelete:
		s.revokeAdminKey(w, r, sess)
	case path == "provider-config" && r.Method == http.MethodPut:
		s.updateProviderConfig(w, r)
	case path == "provider-config/parse" && r.Method == http.MethodPost:
		s.parseProviderConfig(w, r)
	case path == "state" && r.Method == "GET":
		s.state(w, sess)
	case path == "providers" && r.Method == http.MethodPost:
		s.createProvider(w, r)
	case strings.HasPrefix(path, "providers/") && strings.HasSuffix(path, "/test") && r.Method == http.MethodPost:
		s.providerCheckAPI(w, r, strings.TrimSuffix(strings.TrimPrefix(path, "providers/"), "/test"))
	case strings.HasPrefix(path, "providers/") && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
		s.changeProvider(w, r, strings.TrimPrefix(path, "providers/"))
	case path == "defaults" && r.Method == http.MethodPut:
		s.updateDefaults(w, r)
	case path == "strip-request-headers" && r.Method == http.MethodPut:
		s.updateStripRequestHeaders(w, r)
	case path == "config" && r.Method == "PUT":
		var in struct {
			Revision           int64                `json:"revision"`
			Routes             []Route              `json:"routes"`
			Providers          map[string]Provider  `json:"providers"`
			Defaults           map[string]string    `json:"defaults"`
			Secrets            map[string]SecretRef `json:"secrets"`
			Money              *MoneySettings       `json:"money,omitempty"`
			ProviderConfigYAML map[string]string    `json:"provider_config_yaml,omitempty"`
		}
		if readJSON(w, r, &in) {
			money, err := s.currentMoneySettings(r.Context())
			if err != nil {
				fail(w, 503, "Money settings unavailable; configuration unchanged")
				return
			}
			if in.Money != nil {
				money = *in.Money
			}
			// Leave StripRequestHeaders nil to preserve the active list in commitConfig.
			s.commitConfig(w, Config{Routes: in.Routes, Providers: in.Providers, Defaults: in.Defaults, Secrets: in.Secrets, Money: money}, in.Revision, in.ProviderConfigYAML)
		}
	case path == "import" && r.Method == "POST":
		var in struct {
			Revision int64  `json:"revision"`
			YAML     string `json:"yaml"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		c, err := decodeCurrentConfig([]byte(in.YAML))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		s.updateConfig(w, c, in.Revision)
	case path == "export" && r.Method == "GET":
		s.mu.RLock()
		exported := s.snap.config
		money, err := s.currentMoneySettingsLocked(r.Context())
		if err != nil {
			s.mu.RUnlock()
			fail(w, 503, "Money settings unavailable; export unavailable")
			return
		}
		exported.Money = money
		exported.Accounts = nil // bootstrap paths/overrides are host-only, never portable UI configuration
		b, err := yaml.Marshal(exported)
		s.mu.RUnlock()
		if err != nil {
			fail(w, 500, "Export unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Content-Disposition", `attachment; filename="proxy.yaml"`)
		w.Write(b)
	case path == "reload" && r.Method == "POST":
		s.reload(w)
	case path == "secrets" && (r.Method == "PUT" || r.Method == "DELETE"):
		s.changeSecret(w, r)
	case path == "callers" && (r.Method == "POST" || r.Method == "PUT"):
		s.changeCaller(w, r)
	case path == "callers" && r.Method == "DELETE":
		s.deleteCaller(w, r)
	case (path == "requests" || path == "requests/export") && r.Method == "GET":
		s.requests(w, r, path == "requests/export")
	case path == "logout" && r.Method == "POST":
		if sess.bearer { // the gateway or caller owns the header; nothing to end here
			jsonReply(w, 200, map[string]bool{"ok": true})
			return
		}
		if s.passkey != nil {
			s.passkeyLogout(w, r, sess)
			return
		}
		if c, err := r.Cookie("tlp_admin"); err == nil {
			s.authMu.Lock()
			delete(s.sessions, hashToken(c.Value))
			s.authMu.Unlock()
		}
		http.SetCookie(w, &http.Cookie{Name: "tlp_admin", Path: "/_proxy/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		jsonReply(w, 200, map[string]bool{"ok": true})
	default:
		fail(w, 404, "Unknown administration endpoint or method")
	}
}
func (s *Service) state(w http.ResponseWriter, sess session) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hasRequests, err := s.store.hasRequests(context.Background())
	if err != nil {
		fail(w, 503, "Could not read request completion state")
		return
	}
	callers, err := listCallers(context.Background(), s.store.db, s.snap, "")
	if err != nil {
		fail(w, 503, "Could not read client state")
		return
	}
	adminKeys, err := s.store.adminKeys()
	if err != nil {
		fail(w, 503, "Could not read admin API key metadata")
		return
	}
	type secretInfo struct {
		Name   string   `json:"name"`
		Source string   `json:"source"`
		Routes []string `json:"routes"`
	}
	stored, err := s.store.materials()
	if err != nil {
		fail(w, 503, "Could not read secret metadata")
		return
	}
	maps.Copy(stored, s.snap.secrets)
	used := routeSecretReferences(s.snap.config.Routes)
	secrets := make([]secretInfo, 0, len(stored))
	for _, name := range slices.Sorted(maps.Keys(stored)) {
		source := "stored"
		if s.snap.config.Secrets[name].File != "" {
			source = "file"
		}
		secrets = append(secrets, secretInfo{name, source, used[name]})
	}
	mode := "ui"
	if s.opts.ConfigFile != "" {
		mode = "file"
	}
	accounts, err := s.store.accountInfos()
	if err != nil {
		fail(w, 503, "Could not read account metadata")
		return
	}
	money, err := s.currentMoneySettingsLocked(context.Background())
	if err != nil {
		fail(w, 503, "Money settings unavailable")
		return
	}
	providers, routes := s.snap.adminProviders(accounts)
	jsonReply(w, 200, map[string]any{"has_requests": hasRequests, "has_native_usage": s.nativeUsage.HasSources(), "accounts": accounts, "money": money, "mode": mode, "auth": s.opts.Auth, "bearer": sess.bearer, "revision": s.snap.revision, "routes": routes, "providers": providers, "defaults": s.snap.config.Defaults, "strip_request_headers": s.snap.config.StripRequestHeaders, "secrets": secrets, "callers": callers, "admin_keys": adminKeys, "csrf": sess.csrf, "retention_days": s.opts.RetentionDays, "presets": routePresets})
}
func (s *Service) updateConfig(w http.ResponseWriter, c Config, revision int64) {
	s.commitConfig(w, c, revision, nil)
}

// The caller holds s.mu while checking and committing a config mutation.
func (s *Service) checkConfigEdit(w http.ResponseWriter, revision int64) bool {
	switch {
	case s.opts.ConfigFile != "":
		fail(w, 409, "Configuration is operator-managed; edit the mounted file and Reload")
	case revision != s.snap.revision:
		fail(w, 409, "Configuration changed in another tab; refresh before saving")
	default:
		return true
	}
	return false
}

func (s *Service) commitConfig(w http.ResponseWriter, c Config, revision int64, providerUpdates map[string]string) {
	if len(c.Accounts) > 0 {
		fail(w, 400, "Account bootstrap references are operator-file-only")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checkConfigEdit(w, revision) {
		return
	}
	// Omission preserves the current policy; a present empty YAML list clears it.
	if c.StripRequestHeaders == nil {
		c.StripRequestHeaders = s.snap.config.StripRequestHeaders
	}
	pruneDeletedRoutes(&c, s.snap.config.Routes)
	if err := mergeProviderConfigUpdates(c.Providers, providerUpdates); err != nil {
		fail(w, 400, err.Error())
		return
	}
	stored, err := s.store.materials()
	if err != nil {
		fail(w, 503, "Could not read secret store")
		return
	}
	secrets, err := s.resolveSecrets(c, stored, false)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	next, err := compile(c, revision+1, secrets)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err = s.validateAccounts(next); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err = s.store.saveConfigAndMoney(next); err != nil {
		fail(w, 503, "Could not commit configuration; active routes unchanged")
		return
	}
	s.reconcileSockets(next)
	s.publishSnapshotLocked(next)
	jsonReply(w, 200, map[string]int64{"revision": next.revision})
}
func (s *Service) reload(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.ConfigFile == "" {
		fail(w, 409, "No operator file configured")
		return
	}
	c, err := fileConfig(s.opts.ConfigFile)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	stored, err := s.store.materials()
	if err != nil {
		fail(w, 503, "Could not read secret store")
		return
	}
	if err = s.bootstrapAccounts(context.Background(), c); err != nil {
		fail(w, 400, err.Error())
		return
	}
	secrets, err := s.resolveSecrets(c, stored, true)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	next, err := compile(c, s.snap.revision+1, secrets)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err = s.validateAccounts(next); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err = s.store.saveConfig(next, true); err != nil {
		fail(w, 503, "Could not commit reload; active routes unchanged")
		return
	}
	s.reconcileSockets(next)
	s.publishSnapshotLocked(next)
	jsonReply(w, 200, map[string]int64{"revision": next.revision})
}

// deleteCaller revokes a client, or deletes one (purge) or all (purge_revoked) revoked clients.
func (s *Service) deleteCaller(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID           string `json:"id"`
		Purge        bool   `json:"purge"`
		PurgeRevoked bool   `json:"purge_revoked"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.PurgeRevoked == (in.ID != "") || in.PurgeRevoked && in.Purge {
		fail(w, 400, "Send a client id, or purge_revoked without one")
		return
	}
	var err error
	s.mu.Lock()
	if in.Purge || in.PurgeRevoked {
		err = s.store.purgeRevokedCallers(r.Context(), in.ID)
	} else if err = s.store.revokeCaller(r.Context(), in.ID); err == nil {
		s.cancelCallerSockets(in.ID)
	}
	s.mu.Unlock()
	switch {
	case err == nil:
		jsonReply(w, 200, map[string]bool{"ok": true})
	case errors.Is(err, errCallerActive):
		fail(w, 409, err.Error())
	case errors.Is(err, errCallerMissing):
		fail(w, 404, err.Error())
	default:
		fail(w, 503, "Could not change client")
	}
}

func callerFailure(w http.ResponseWriter, err error) {
	if safe, ok := err.(inputError); ok {
		fail(w, 400, safe.Error())
		return
	}
	fail(w, 503, "Could not commit client grants; existing access is unchanged")
}
func (s *Service) requests(w http.ResponseWriter, r *http.Request, export bool) {
	limit := 50
	if export {
		limit = 1000
	}
	query := r.URL.Query()
	query.Del("_active")
	if query.Get("outcome") == "active" || query.Get("outcome") == "unknown" {
		s.active.Range(func(key, _ any) bool { query.Add("_active", key.(string)); return true })
	}
	if !export && query.Has("page") {
		s.numberedRequests(w, r, query)
		return
	}
	records, next, err := s.store.records(query, limit)
	if err != nil {
		fail(w, 400, "Could not read requests: check filters or store readiness")
		return
	}
	s.requestOutcomes(records)
	if export {
		w.Header().Set("Content-Disposition", `attachment; filename="proxy-requests.json"`)
	}
	jsonReply(w, 200, map[string]any{"requests": requestViews(records), "next": next})
}

func (s *Service) requestOutcomes(records []Record) {
	for i := range records {
		if records[i].Ended == 0 {
			if _, ok := s.active.Load(records[i].ID); ok {
				records[i].Outcome = "active"
			} else {
				records[i].Outcome = "unknown"
			}
		}
	}
}

type secretInput struct {
	Name    string `json:"name"`
	Value   string `json:"value,omitempty"`
	Replace bool   `json:"replace,omitempty"`
}

func (s *Service) changeSecret(w http.ResponseWriter, r *http.Request) {
	var in secretInput
	if !readJSON(w, r, &in) {
		return
	}
	if !slug.MatchString(in.Name) {
		fail(w, 400, "Secret name must be a slug (up to 64 characters)")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.store.materials()
	if err != nil {
		fail(w, 503, "Could not read secret store")
		return
	}
	if s.snap.config.Secrets[in.Name].File != "" {
		fail(w, 409, "File secrets can only be changed by the operator")
		return
	}
	if status, err := s.prepareSecretChange(in, r.Method == "DELETE", stored); err != nil {
		fail(w, status, err.Error())
		return
	}
	secrets, err := s.updatedSecretMaterials(stored)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	next, err := s.snap.recompile(s.snap.config, secrets)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	tx, err := s.store.db.Begin()
	if err != nil {
		fail(w, 503, "Could not begin secret update")
		return
	}
	defer tx.Rollback()
	if r.Method == "DELETE" {
		_, err = tx.Exec("DELETE FROM secrets WHERE name=?", in.Name)
	} else {
		m := stored[in.Name]
		if in.Replace {
			_, err = tx.Exec("UPDATE secrets SET value=? WHERE name=?", m.Value, in.Name)
		} else {
			_, err = tx.Exec("INSERT INTO secrets (name,value) VALUES(?,?)", in.Name, m.Value)
		}
	}
	if err == nil {
		_, err = tx.Exec("UPDATE configuration SET revision=? WHERE id=1", next.revision)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		fail(w, 503, "Could not commit secret update; active credentials unchanged")
		return
	}
	s.reconcileSockets(next)
	s.publishSnapshotLocked(next)
	jsonReply(w, 200, map[string]int64{"revision": next.revision})
}

func (s *Service) prepareSecretChange(in secretInput, deleting bool, stored map[string]material) (int, error) {
	if deleting {
		for _, parent := range s.snap.routes {
			for _, route := range parent.destinations() {
				for _, rule := range route.SetHeaders {
					ref := s.snap.config.Secrets[rule.Secret]
					if rule.Secret == in.Name || ref.Stored == in.Name {
						return 409, inputError("Secret is referenced by a route; remove its header rule first")
					}
				}
			}
		}
		delete(stored, in.Name)
	} else {
		_, exists := stored[in.Name]
		if exists && !in.Replace {
			return 409, inputError("Secret name already exists; use Replace to rotate its value explicitly")
		}
		if !exists && in.Replace {
			return 409, inputError("Secret no longer exists; refresh before replacing it")
		}
		if !validSecretValue(in.Value) {
			return 400, inputError("Enter a nonempty single-line secret (maximum 16 KiB)")
		}
		if len(stored) >= 256 && stored[in.Name].Value == "" {
			return 409, inputError("Secret limit reached")
		}
		stored[in.Name] = material{Value: in.Value}
	}
	return 0, nil
}

func validSecretValue(value string) bool {
	return value != "" && len(value) <= 16<<10 && !strings.ContainsAny(value, "\r\n\x00")
}

// Stored-secret edits do not implicitly reload operator-owned file credentials.
// Their already validated bytes remain active until explicit Reload.
func (s *Service) updatedSecretMaterials(stored map[string]material) (map[string]material, error) {
	c := s.snap.config
	if s.opts.ConfigFile == "" {
		return s.resolveSecrets(c, stored, false)
	}
	c.Secrets = make(map[string]SecretRef)
	for name, ref := range s.snap.config.Secrets {
		if ref.File == "" {
			c.Secrets[name] = ref
		}
	}
	materials, err := s.resolveSecrets(c, stored, true)
	if err != nil {
		return nil, err
	}
	for name, ref := range s.snap.config.Secrets {
		if ref.File != "" {
			materials[name] = s.snap.secrets[name]
		}
	}
	return materials, nil
}

// Keep the terminal family mark, with linked endpoints for the proxy uplink.
// Serve it from our own origin so the strict img-src policy needs no data URLs.
const proxyFavicon = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#16634e"/><path d="m16 20 12 12-12 12" fill="none" stroke="#ffffff" stroke-width="5" stroke-linecap="round" stroke-linejoin="round"/><circle cx="38.5" cy="44" r="4" fill="#ffffff"/><circle cx="51.5" cy="29" r="4" fill="#ffffff"/><path d="M38.5 44 51.5 29" fill="none" stroke="#ffffff" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"/></svg>`
