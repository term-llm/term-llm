package proxy

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/adminauth"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/passkeyauth"
)

// proxyPasskeys is a standalone HTTP adapter, not a serve/Hub runtime. Protocol,
// credential validation, grants, ceremonies and sessions belong to passkeyauth.
// Like Hub, browser sessions use the shared durable passkeyauth store.
type proxyPasskeys struct {
	mu                  sync.Mutex
	endpoint            passkeyauth.Endpoint
	store               *passkeyauth.Store
	rp                  *passkeyauth.RelyingParty
	sessions            *passkeyauth.Sessions
	ceremonies          *passkeyauth.Ceremonies
	logins              *passkeyauth.Ceremonies // isolated, replaceable unauthenticated capacity
	bootstrap, recovery *passkeyauth.Grants
	generatedBootstrap  string
	unlock              func() error
}

func prepareAuthOptions(opts *Options) (string, error) {
	if opts.StateDir == "" {
		return "", fmt.Errorf("--state-dir is required")
	}
	if opts.Auth == "" {
		opts.Auth = "passkey"
	}
	if opts.Auth == "token" {
		opts.Auth = "bearer" // legacy name; serve web and Hub call this bearer
	}
	switch opts.Auth {
	case "passkey":
		// Like Hub's passkey mode, an explicit operator secret may also
		// authenticate admin requests as a bearer header (never the login form).
		var adminHash string
		if opts.AdminTokenFile != "" {
			var err error
			if adminHash, err = readAdminToken(opts.AdminTokenFile); err != nil {
				return "", err
			}
		}
		u, err := url.Parse(opts.PublicURL)
		if err != nil || u == nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
			return "", fmt.Errorf("--public-url must be an exact origin, without a mount path")
		}
		// ParseEndpoint accepts a cookie mount, but proxy forwarding owns the root.
		// Pin WebAuthn to the origin and scope all browser cookies to /_proxy/.
		raw := strings.TrimSuffix(opts.PublicURL, "/") + "/_proxy/"
		endpoint, err := passkeyauth.ParseEndpoint(passkeyauth.EndpointOptions{PublicURL: raw})
		if err != nil {
			return "", fmt.Errorf("invalid --public-url: %w; use http://localhost:8082 for local setup or your HTTPS browser origin", err)
		}
		opts.PublicURL = endpoint.Origin
		return adminHash, nil
	case "bearer":
		if opts.PasskeyBootstrapTokenFile != "" || opts.PasskeyRecoveryTokenFile != "" {
			return "", fmt.Errorf("passkey enrollment/recovery files require --auth passkey")
		}
		if opts.AdminTokenFile == "" {
			return "", fmt.Errorf("--admin-token-file is required with --auth bearer")
		}
		adminHash, err := readAdminToken(opts.AdminTokenFile)
		if err != nil {
			return "", err
		}
		if opts.PublicURL != "" {
			if opts.PublicURL, err = adminauth.HTTPSOrigin(opts.PublicURL); err != nil {
				return "", err
			}
		}
		return adminHash, nil
	default:
		return "", fmt.Errorf("--auth must be passkey or bearer")
	}
}

func readAdminToken(path string) (string, error) {
	b, err := privateFile(path, 4096)
	if err != nil {
		return "", err
	}
	return adminauth.ParseSecret(b, adminKeyPrefix)
}

func openProxyPasskeys(opts Options, adminHash string) (_ *proxyPasskeys, err error) {
	endpoint, err := passkeyauth.ParseEndpoint(passkeyauth.EndpointOptions{PublicURL: opts.PublicURL + "/_proxy/"})
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(opts.StateDir, "admin-auth")
	if err = fileprivacy.MkdirAll(dir); err != nil {
		return nil, fmt.Errorf("create proxy passkey directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect proxy passkey directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("passkey directory must be a non-symlink directory")
	}
	if err = fileprivacy.CheckDir(info); err != nil {
		return nil, fmt.Errorf("passkey directory must be private (0700): %w", err)
	}
	lockPath := filepath.Join(dir, "auth.lock")
	if st, statErr := os.Lstat(lockPath); statErr == nil {
		if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 || fileprivacy.CheckFile(st) != nil {
			return nil, fmt.Errorf("passkey lock must be a private regular non-symlink file")
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("inspect passkey lock: %w", statErr)
	}
	unlock, err := filelock.TryLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("lock proxy passkey state: %w", err)
	}
	defer func() {
		if err != nil {
			_ = unlock()
		}
	}()
	store, err := passkeyauth.OpenStore(passkeyauth.StoreOptions{Path: filepath.Join(dir, "credentials.json"), RPID: endpoint.RPID, UserName: "proxy-admin"})
	if err != nil {
		return nil, err
	}
	first := store.CredentialCount() == 0
	var generated string
	defer func() {
		if err != nil && generated != "" {
			_ = os.Remove(generated)
		}
	}()
	if first && opts.PasskeyBootstrapTokenFile == "" && opts.PasskeyRecoveryTokenFile == "" {
		if !opts.autoBootstrap {
			return nil, fmt.Errorf("first passkey requires --passkey-bootstrap-token-file (private random secret); for automatic local setup, use a loopback listener and http://localhost browser origin")
		}
		generated, err = adminauth.CreateBootstrapFile(dir)
		if err != nil {
			return nil, err
		}
		opts.PasskeyBootstrapTokenFile = generated
	}
	if first && opts.PasskeyRecoveryTokenFile != "" {
		return nil, fmt.Errorf("recovery requires an enrolled passkey; use bootstrap for first enrollment")
	}
	bootstrap, err := adminauth.HostGrant(passkeyauth.GrantBootstrap, opts.PasskeyBootstrapTokenFile, first, adminHash)
	if err != nil {
		return nil, err
	}
	recovery, err := adminauth.HostGrant(passkeyauth.GrantRecovery, opts.PasskeyRecoveryTokenFile, !first, adminHash)
	if err != nil {
		return nil, err
	}
	rp, err := passkeyauth.NewRelyingParty(passkeyauth.RelyingPartyOptions{Endpoint: endpoint, DisplayName: "Credential proxy"})
	if err != nil {
		return nil, err
	}
	sessions, err := passkeyauth.OpenSessions(passkeyauth.SessionsOptions{
		Path:            filepath.Join(dir, "sessions.json"),
		RPID:            endpoint.RPID,
		UserID:          store.User().ID,
		ValidCredential: store.HasCredential,
		Warnf:           func(format string, args ...any) { log.Printf("SECURITY: "+format, args...) },
	})
	if err != nil {
		return nil, fmt.Errorf("open proxy passkey sessions: %w", err)
	}
	closeState := func() error { return errors.Join(sessions.Close(), unlock()) }
	return &proxyPasskeys{generatedBootstrap: generated, endpoint: endpoint, store: store, rp: rp, bootstrap: bootstrap, recovery: recovery, sessions: sessions, ceremonies: passkeyauth.NewCeremonies(nil, nil), logins: passkeyauth.NewCeremonies(nil, nil), unlock: closeState}, nil
}

func (s *Service) authCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/_proxy/", HttpOnly: true, Secure: s.passkey.endpoint.Secure, SameSite: http.SameSiteStrictMode, MaxAge: age})
}
func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}
func sessionCSRF(token string) string { return hashToken("proxy-session-csrf:" + token) }

// Caller holds passkey.mu so revocation/recovery cannot race authentication.
func (s *Service) passkeySession(r *http.Request) (session, bool) {
	p := s.passkey
	token := cookieValue(r, "tlp_admin")
	principal, err := p.sessions.Authenticate(token)
	if err != nil || !p.store.HasCredential(principal.CredentialRecordID) {
		return session{}, false
	}
	return session{csrf: sessionCSRF(token), principal: principal}, true
}
func (s *Service) passkeyLogout(w http.ResponseWriter, r *http.Request, sess session) {
	p := s.passkey
	p.mu.Lock()
	defer p.mu.Unlock()
	err := p.sessions.Logout(sess.principal)
	s.authCookie(w, "tlp_admin", "", -1)
	if err != nil {
		fail(w, 503, "Could not durably sign out browser session")
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}
func (s *Service) issuePasskeySession(w http.ResponseWriter, recordID string) {
	issued, err := s.passkey.sessions.Create(recordID)
	if err != nil {
		fail(w, 503, "Could not create browser session")
		return
	}
	s.authCookie(w, "tlp_admin", issued.Token, int(passkeyauth.SessionAbsoluteLifetime/time.Second))
	jsonReply(w, 200, map[string]string{"csrf": sessionCSRF(issued.Token)})
}
