// Package extdb runs named, operator-approved SQL programs against a web
// extension's own SQLite database. Only scalar bindings come from the browser.
package extdb

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

type operation struct {
	kind       string
	statements []string
	columns    []string
	params     map[string]bool
	scope, key string
}

type migration struct {
	name   string
	sql    string
	digest string
}

type program struct {
	ops        map[string]*operation
	migrations []migration
}

func parse(files map[string][]byte) (*program, error) {
	p := &program{ops: make(map[string]*operation)}
	for name, data := range files {
		if len(data) == 0 || !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
			return nil, fmt.Errorf("invalid SQL file %q", name)
		}
		if name == "database/queries.sql" {
			if err := p.parseOperations(string(data)); err != nil {
				return nil, err
			}
		} else {
			p.migrations = append(p.migrations, migration{name, string(data), fmt.Sprintf("%x", sha256.Sum256(data))})
		}
	}
	if len(p.ops) == 0 || len(p.migrations) == 0 {
		return nil, fmt.Errorf("database needs named queries and migrations")
	}
	sort.Slice(p.migrations, func(i, j int) bool { return p.migrations[i].name < p.migrations[j].name })
	for i, m := range p.migrations {
		if !strings.HasPrefix(m.name, fmt.Sprintf("database/migrations/%03d_", i+1)) {
			return nil, fmt.Errorf("expected migration %03d, got %s", i+1, m.name)
		}
	}
	return p, nil
}

// Split only the runtime DML. Leave trigger bodies and other migration scripts
// to SQLite. Skip SQL strings, quoted identifiers and comments as whole tokens
// so neither semicolons nor operation headers inside them change the program.
var token = regexp.MustCompile(`(?s)^('(?:''|[^'])*'|"(?:""|[^"])*"|` + "`(?:``|[^`])*`" + `|\[[^\]]*\]|/\*.*?\*/|--[^\n]*|:[A-Za-z][A-Za-z0-9_]*|[\t\n\r\f ]+|[^'"` + "`" + `\[;:/?$@\t\n\r\f -]+|.)`)
var header = regexp.MustCompile(`^--\s*name:\s*([a-zA-Z][a-zA-Z0-9_]{0,63})\s+:(many|one|exec)$`)
var scopeHeader = regexp.MustCompile(`^--\s*scope:\s*([a-zA-Z][a-zA-Z0-9_]{0,63})(?:\s+:([a-zA-Z][a-zA-Z0-9_]*))?$`)

func (p *program) parseOperations(text string) error {
	var op *operation
	var sql strings.Builder
	finish := func() {
		if stmt := strings.TrimSpace(sql.String()); stmt != "" {
			op.statements = append(op.statements, stmt)
		}
		sql.Reset()
	}
	for len(text) > 0 {
		tok := token.FindString(text)
		text = text[len(tok):]
		switch {
		case strings.HasPrefix(tok, "--"):
			comment := strings.TrimSpace(tok[2:])
			switch {
			case strings.HasPrefix(comment, "scope:"):
				m := scopeHeader.FindStringSubmatch(strings.TrimSpace(tok))
				if m == nil || op == nil || op.scope != "" || len(op.statements) != 0 || strings.TrimSpace(sql.String()) != "" {
					return fmt.Errorf("expected one -- scope: group [:key] after a name: %.100s", tok)
				}
				op.scope, op.key = m[1], m[2]
			case strings.HasPrefix(comment, "name:"):
				finish()
				m := header.FindStringSubmatch(strings.TrimSpace(tok))
				if m == nil || p.ops[m[1]] != nil {
					return fmt.Errorf("invalid or duplicate query header: %.100s", tok)
				}
				op = &operation{kind: m[2], params: map[string]bool{}}
				p.ops[m[1]] = op
			}
			sql.WriteByte(' ')
		case strings.HasPrefix(tok, "/*"):
			sql.WriteByte(' ')
		case tok == ";":
			finish()
		case strings.TrimSpace(tok) == "":
			sql.WriteString(tok)
		case op == nil:
			return fmt.Errorf("expected -- name: operation :many, :one or :exec")
		case tok == ":" || tok == "?" || tok == "@" || tok == "$":
			return fmt.Errorf("use :named parameters")
		default:
			if tok[0] == ':' {
				op.params[tok[1:]] = true
			}
			sql.WriteString(tok)
		}
	}
	finish()
	for name, op := range p.ops {
		if op.key != "" && !op.params[op.key] {
			return fmt.Errorf("%s: scope key :%s is not a bound parameter", name, op.key)
		}
		if len(op.statements) == 0 || len(op.statements) > 32 || (op.kind != "exec" && len(op.statements) != 1) || len(op.params) > 64 {
			return fmt.Errorf("%s: expected one query or up to 32 writes and at most 64 parameters", name)
		}
	}
	return nil
}
