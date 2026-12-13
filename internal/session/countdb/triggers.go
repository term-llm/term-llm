// Package countdb owns the triggers that maintain sessions.message_count.
package countdb

import (
	"fmt"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// InstallTriggers replaces the conversation-count triggers. The countable
// predicates are supplied by the caller and frozen by migration version.
func InstallTriggers(db sqliteutil.Executor, oldCountable, newCountable string) error {
	stmts := []string{
		`DROP TRIGGER IF EXISTS messages_count_ai`,
		`DROP TRIGGER IF EXISTS messages_count_ad`,
		`DROP TRIGGER IF EXISTS messages_count_au`,
		fmt.Sprintf(`CREATE TRIGGER messages_count_ai AFTER INSERT ON messages
		WHEN %s
		BEGIN
		    UPDATE sessions
		    SET message_count = COALESCE(message_count, 0) + 1
		    WHERE id = new.session_id;
		END;`, newCountable),
		fmt.Sprintf(`CREATE TRIGGER messages_count_ad AFTER DELETE ON messages
		WHEN %s
		BEGIN
		    UPDATE sessions
		    SET message_count = COALESCE(message_count, 0) - 1
		    WHERE id = old.session_id;
		END;`, oldCountable),
		fmt.Sprintf(`CREATE TRIGGER messages_count_au AFTER UPDATE ON messages
		WHEN old.session_id <> new.session_id
		  OR (%s <> %s)
		BEGIN
		    UPDATE sessions
		    SET message_count = COALESCE(message_count, 0) - CASE
		        WHEN %s THEN 1
		        ELSE 0
		    END
		    WHERE id = old.session_id;
		    UPDATE sessions
		    SET message_count = COALESCE(message_count, 0) + CASE
		        WHEN %s THEN 1
		        ELSE 0
		    END
		    WHERE id = new.session_id;
		END;`, oldCountable, newCountable, oldCountable, newCountable),
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
