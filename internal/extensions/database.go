package extensions

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	databaseDir      = "database"
	migrationsDir    = "database/migrations"
	queriesPath      = "database/queries.sql"
	maxDatabaseBytes = 64 << 10
)

var migrationName = regexp.MustCompile(`^[0-9]{3}_[a-zA-Z0-9_-]+\.sql$`)

// The top-level database namespace is private; other SQL (e.g. elsewhere in
// a source repository) is neither installed nor loaded.
func inDatabaseDir(name string) bool {
	top, _, _ := strings.Cut(name, "/")
	return strings.EqualFold(top, databaseDir)
}

func databaseFile(name string) bool {
	if name == queriesPath {
		return true
	}
	base, ok := strings.CutPrefix(name, migrationsDir+"/")
	return ok && migrationName.MatchString(base) && !strings.HasPrefix(base, "000_")
}

func checkDatabasePath(name string, dir bool) error {
	if (dir && (name == databaseDir || name == migrationsDir)) || (!dir && databaseFile(name)) {
		return nil
	}
	return fmt.Errorf("unexpected database path %q; use %s or %s/001_<name>.sql", name, queriesPath, migrationsDir)
}

// databaseProgram checks the file layout and byte budget, not SQL syntax or
// migration ordering. Files are keyed relative to the extension directory.
func databaseProgram(files map[string][]byte, declared bool) (map[string][]byte, error) {
	var program map[string][]byte
	total := 0
	firstMigration := false
	for _, name := range sortedKeys(files) {
		if !inDatabaseDir(name) {
			continue
		}
		if !declared {
			return nil, fmt.Errorf("database files require database: true in extension.yaml")
		}
		if err := checkDatabasePath(name, false); err != nil {
			return nil, err
		}
		data := files[name]
		total += len(data)
		if total > maxDatabaseBytes {
			return nil, fmt.Errorf("database files exceed %d bytes", maxDatabaseBytes)
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, fmt.Errorf("%s must be UTF-8 text without NUL bytes", name)
		}
		if program == nil {
			program = make(map[string][]byte)
		}
		program[name] = data
		firstMigration = firstMigration || strings.HasPrefix(name, migrationsDir+"/001_")
	}
	if declared {
		if _, ok := program[queriesPath]; !ok {
			return nil, fmt.Errorf("database: true requires %s", queriesPath)
		}
		if !firstMigration {
			return nil, fmt.Errorf("database: true requires %s/001_<name>.sql", migrationsDir)
		}
	}
	return program, nil
}
