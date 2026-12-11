package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
)

type inputError string

func (e inputError) Error() string { return string(e) }

type routeClientValues map[string]grantscope.Values

func encodeGrantValues(r activeRoute, input grantscope.Values) (string, error) {
	if !r.relay && input != nil {
		return "", inputError("client_values are only supported on relay routes")
	}
	values, err := grantscope.ClientValues(r.ClientValues, input)
	if err != nil {
		return "", inputError(r.Name + ": " + err.Error())
	}
	if len(values) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func (s *snapshot) routeByName(name string) *activeRoute {
	for i := range s.routes {
		if s.routes[i].Name == name {
			return &s.routes[i]
		}
	}
	return nil
}

// writeGrants is shared by create and edit; it never reissues a caller token.
func writeGrants(tx *sql.Tx, id string, grants []string, snap *snapshot, values routeClientValues) error {
	if len(grants) > 128 {
		return inputError("at most 128 route grants per client")
	}
	seen := map[string]bool{}
	for _, name := range grants {
		if !slug.MatchString(name) || seen[name] {
			return inputError("route grants must contain unique valid route names")
		}
		seen[name] = true
		r := snap.routeByName(name)
		if r == nil {
			return inputError("route grant is not in the active configuration; refresh before saving")
		}
		raw, err := encodeGrantValues(*r, values[name])
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO grants(caller,route,authority,client_values) VALUES(?,?,?,?)", id, name, r.authority, raw); err != nil {
			return fmt.Errorf("insert route grant: %w", err)
		}
	}
	for name := range values {
		if !seen[name] {
			return inputError("client_values may only be supplied for approved routes")
		}
	}
	return nil
}

// rebindGrants keeps approvals across an administrator's own route edits: a
// grant follows its route name to the edited route's new authority instead of
// being dropped as stale. Grants for deleted routes are still removed by
// reconcileGrants, and pending native enrollments bound to the old authority
// are cleared so they cannot complete against the edited route. Relay grants
// are never rebound: changes in relay authority require explicit approval.
func rebindGrants(tx *sql.Tx, snap *snapshot) error {
	for _, r := range snap.routes {
		if !r.relay {
			if _, err := tx.Exec("UPDATE grants SET authority=? WHERE route=? AND authority!=? AND authority NOT LIKE ?", r.authority, r.Name, r.authority, grantscope.RelayPrefix+"%"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM claude_shared_enrollment WHERE route=? AND authority!=?", r.Name, r.authority); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) updateGrants(id string, grants []string, snap *snapshot, values routeClientValues) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := editableCaller(tx, id); err != nil {
		return err
	}
	if err := replaceGrants(tx, id, grants, snap, values); err != nil {
		return err
	}
	return tx.Commit()
}

func editableCaller(tx *sql.Tx, id string) error {
	var revoked bool
	if err := tx.QueryRow("SELECT revoked FROM callers WHERE id=?", id).Scan(&revoked); err == sql.ErrNoRows {
		return inputError("client no longer exists; refresh before editing grants")
	} else if err != nil {
		return err
	}
	if revoked {
		return inputError("revoked clients cannot receive new grants; create a new client")
	}
	return nil
}

func replaceGrants(tx *sql.Tx, id string, grants []string, snap *snapshot, values routeClientValues) error {
	if _, err := tx.Exec("DELETE FROM grants WHERE caller=?", id); err != nil {
		return err
	}
	if err := writeGrants(tx, id, grants, snap, values); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM claude_shared_enrollment WHERE caller=? AND NOT EXISTS (SELECT 1 FROM grants g WHERE g.caller=claude_shared_enrollment.caller AND g.route=claude_shared_enrollment.route AND g.authority=claude_shared_enrollment.authority)", id)
	return err
}

// revokeCaller clears the caller's outstanding enrollment in the same durable commit as
// revocation. A late token exchange cannot re-create it after this fence.
func (s *store) revokeCaller(ctx context.Context, id string) error {
	return s.accountWrite(ctx, func(tx *sql.Tx) error {
		return revokeCallerTx(ctx, tx, id)
	})
}

func revokeCallerTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE callers SET revoked=1 WHERE id=?", id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM claude_shared_enrollment WHERE caller=?", id)
	return err
}
