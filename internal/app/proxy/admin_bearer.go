package proxy

import (
	"net"
	"net/http"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/adminauth"
)

func (s *Service) bearerSessionValue() session {
	return session{csrf: adminauth.CSRF(s.adminHash), bearer: true}
}

// bearerSession authenticates the operator admin header (see adminauth.Bearer).
// Every invalid header counts toward the throttle; handled=true means a 429 (or,
// when strict, a 401) was written. Status lookups are not strict so sign-in can
// still be offered while a gateway forwards an unrelated credential.
func (s *Service) bearerSession(w http.ResponseWriter, r *http.Request, strict bool) (sess session, ok, handled bool) {
	switch adminauth.Bearer(r.Header, s.adminHash, adminKeyPrefix) {
	case adminauth.Valid:
		return s.bearerSessionValue(), true, false
	case adminauth.Invalid:
		if s.limitBadSecret(w, r, "bearer", "Too many invalid admin credentials; wait one minute") {
			return session{}, false, true
		}
		if strict {
			fail(w, 401, "Admin credential not recognized")
		}
		return session{}, false, strict
	default:
		return session{}, false, false
	}
}

// Bound invalid secret attempts/maps without allowing another client sharing
// the TLS terminator's peer to lock out a valid, strong private secret.
func (s *Service) limitBadSecret(w http.ResponseWriter, r *http.Request, action, message string) bool {
	peer, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !s.badSecrets.Fail(action+":"+peer, time.Now()) {
		return false
	}
	w.Header().Set("Retry-After", "60")
	fail(w, 429, message)
	return true
}
