package proxy

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/term-llm/term-llm/internal/buildinfo"
)

type accountInput struct {
	Name        string             `json:"name"`
	Kind        string             `json:"kind,omitempty"`
	Region      string             `json:"region,omitempty"`
	Replace     bool               `json:"replace,omitempty"`
	Remove      bool               `json:"remove,omitempty"`
	Credentials accountCredentials `json:"credentials,omitempty"`
}

func (s *Service) accountsAPI(w http.ResponseWriter, r *http.Request, sess session) {
	if r.Method == http.MethodGet {
		infos, err := s.store.accountInfos()
		if err != nil {
			fail(w, 503, "Could not read account metadata")
			return
		}
		jsonReply(w, 200, map[string]any{"accounts": infos})
		return
	}
	var in accountInput
	if !readJSON(w, r, &in) {
		return
	}
	if !slug.MatchString(in.Name) {
		fail(w, 400, "Account name must be a slug")
		return
	}
	unlock, lockErr := s.accountLock(r.Context(), in.Name)
	if lockErr != nil {
		fail(w, 503, "Account operation canceled")
		return
	}
	// No issuer requests under the global configuration lock.
	s.mu.Lock()
	var changed bool
	defer func() {
		unlock()
		if changed {
			s.reconcileNativeUsageLocked()
		}
		s.mu.Unlock()
	}()
	old, err := s.store.account(in.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail(w, 503, "Could not read account")
		return
	}
	if r.Method == http.MethodDelete {
		if !exists {
			fail(w, 404, "Account not found")
			return
		}
		if in.Remove {
			s.removeAccountLocked(w, r, old)
			return
		}
		next := old
		if old.Kind == "chatgpt" || old.Kind == "grok" || old.Kind == "copilot" {
			next.identityHash = accountIdentityHash(old)
		}
		next.credentials = accountCredentials{}
		if nativeProviderForKind(old.Kind) != nil {
			next.credentials.Mode = old.credentials.Mode
		}
		next.claudeSharedCipher = nil
		next.identityVersion++
		next.State = "needs_login"
		next.Generation++
		next.ExpiresAt = 0
		next.Updated = time.Now().UnixMilli()
		next.endpoint = ""
		if err = s.store.replaceAccount(r.Context(), next, old.Generation); err != nil {
			fail(w, 503, "Could not durably sign out account")
			return
		}
		s.cancelAccountSockets(in.Name)
		changed = true
		jsonReply(w, 200, map[string]any{"account": next.publicInfo()})
		return
	}
	if exists && (r.Method == http.MethodPost || !in.Replace) {
		fail(w, 409, "Account exists; explicitly replace it")
		return
	}
	if !exists && r.Method == http.MethodPut {
		fail(w, 404, "Account not found")
		return
	}
	if exists && in.Kind == "" {
		in.Kind = old.Kind
	}
	if exists && old.Kind != in.Kind {
		fail(w, 409, "Account kind is immutable; use a new name")
		return
	}
	if exists && old.claudeShared() {
		fail(w, 409, "Use provider setup to reconnect a shared subscription")
		return
	}
	if err = validateAccountCredentials(in.Kind, in.Credentials); err != nil {
		fail(w, 400, err.Error())
		return
	}
	next := accountRecord{AccountInfo: AccountInfo{Name: in.Name, Kind: in.Kind, State: "ready", Generation: 1, ExpiresAt: in.Credentials.ExpiresAt, Updated: time.Now().UnixMilli()}, credentials: in.Credentials}
	if in.Kind == "aws-sigv4" && in.Region != "" {
		next.operator.Region = in.Region
	}
	expected := int64(0)
	if exists {
		region := next.operator.Region
		next.operator = old.operator
		if region != "" {
			next.operator.Region = region
		}
		next.Generation = old.Generation + 1
		next.identityVersion = old.identityVersion + 1
		expected = old.Generation
	}
	// AWS region is operator-selected, never taken from a worker signing header.
	if in.Kind == "aws-sigv4" && !validAWSRegion(next.operator.Region) {
		fail(w, 400, "AWS signing accounts require an explicit region")
		return
	}
	if nativeProviderForKind(next.Kind) != nil {
		next = newNativeAccount(in.Name, in.Kind)
	}
	if err = s.store.replaceAccount(r.Context(), next, expected); err != nil {
		fail(w, 503, "Could not durably store account")
		return
	}
	s.rememberAccount(next.Name, next.credentials)
	s.cancelAccountSockets(in.Name)
	changed = true
	status := 200
	if !exists {
		status = 201
	}
	jsonReply(w, status, map[string]any{"account": next.publicInfo()})
}

// whoami is caller-token-only and deliberately matched before the browser admin
// handler. Browser cookies, CSRF grants and token issuer operations play no role.
func (s *Service) whoami(w http.ResponseWriter, caller Caller) {
	type info struct {
		Name         string `json:"name"`
		LocalPrefix  string `json:"local_prefix"`
		WebSocket    bool   `json:"websocket"`
		AccountState string `json:"account_state,omitempty"`
	}
	routes := []info{}
	for _, route := range s.snap.routes {
		if !route.Enabled {
			continue
		}
		var authority, raw string
		if s.store.db.QueryRow("SELECT authority,client_values FROM grants WHERE caller=? AND route=?", caller.ID, route.Name).Scan(&authority, &raw) != nil || authority != route.authority || !projectRelayAccess(nil, &route, authority, raw) {
			continue
		}
		entry := info{Name: route.Name, LocalPrefix: route.LocalPrefix, WebSocket: route.WebSocket}
		if route.Account != "" {
			a, e := s.store.account(route.Account)
			entry.AccountState = "unavailable"
			if e == nil {
				entry.AccountState = a.State
			}
		}
		routes = append(routes, entry)
	}
	jsonReply(w, 200, map[string]any{"name": caller.Name, "routes": routes, "version": buildinfo.Version})
}
