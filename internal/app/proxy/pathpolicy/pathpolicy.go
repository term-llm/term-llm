// Package pathpolicy validates escaped request paths and matches route allow rules.
package pathpolicy

import (
	"encoding/hex"
	"net/url"
	"path"
	"strings"
)

// Safe reports whether an escaped path is absolute and free of control
// characters, backslashes and dot segments at every decoding layer.
func Safe(escaped string) bool {
	if len(escaped) > 8<<10 || !strings.HasPrefix(escaped, "/") {
		return false
	}
	// Check every layer, including the wire path. Bound the number of passes
	// and reject if the path is still changing at the last pass.
	p := escaped
	for i := 0; i < 4; i++ {
		for _, c := range p {
			if c == '\\' || c < 32 || c == 127 {
				return false
			}
		}
		for s := range strings.SplitSeq(p, "/") {
			if s == "." || s == ".." {
				return false
			}
		}
		var q string
		if i == 0 {
			var err error
			q, err = url.PathUnescape(p)
			if err != nil {
				return false
			}
		} else {
			q = unescapeNested(p)
		}
		if q == p {
			return true
		}
		p = q
	}
	return false
}

// After the wire pass, a percent that doesn't start a valid triplet is literal.
// It must not prevent decoding the valid triplets elsewhere in the path.
func unescapeNested(p string) string {
	var b strings.Builder
	last := 0
	for i := 0; i+2 < len(p); i++ {
		if p[i] != '%' {
			continue
		}
		var decoded [1]byte
		if _, err := hex.Decode(decoded[:], []byte(p[i+1:i+3])); err != nil {
			continue
		}
		b.WriteString(p[last:i])
		b.WriteByte(decoded[0])
		i += 2
		last = i + 1
	}
	if last == 0 {
		return p
	}
	b.WriteString(p[last:])
	return b.String()
}

// ValidAllowPath reports whether p is a valid allow-rule path: a canonical
// prefix, an exact "=/path" or a "/prefix/*" catch-all.
func ValidAllowPath(p string) bool {
	if exact, ok := strings.CutPrefix(p, "="); ok {
		p = exact
	} else if strings.HasSuffix(p, "/*") {
		p = strings.TrimSuffix(p, "*")
	}
	return !strings.ContainsRune(p, '*') && Canonical(p)
}

// Canonical reports whether p is safe, unescaped and already clean.
func Canonical(p string) bool {
	return Safe(p) && !strings.ContainsAny(p, "%?# ") && (path.Clean(p) == p || p != "/" && path.Clean(p)+"/" == p)
}

// Allows applies a route's allow list. Policy paths are relative to the
// upstream base, not the local mount. Exact and plain entries require
// canonical paths; a catch-all permits a safe opaque tail.
func Allows(allow []string, method, p string) bool {
	if len(allow) == 0 {
		return true
	}
	plainMatch := false
	for _, entry := range allow {
		if !EntryMatches(entry, method, p) {
			continue
		}
		if strings.HasSuffix(entry, "/*") {
			return Safe(p)
		}
		plainMatch = true
	}
	return plainMatch && Canonical(p)
}

// EntryMatches matches literally against the escaped path. The slash before a
// terminal * is part of the prefix, unlike plain entries which have no segment
// boundary. Callers enforce canonical/safe path checks or Bedrock's fixed model shape.
func EntryMatches(entry, method, path string) bool {
	m, prefix, ok := strings.Cut(entry, " ")
	if !ok || m != method {
		return false
	}
	if exact, ok := strings.CutPrefix(prefix, "="); ok {
		return path == exact
	}
	if strings.HasSuffix(prefix, "/*") {
		prefix = strings.TrimSuffix(prefix, "*")
	}
	return strings.HasPrefix(path, prefix)
}

// MatchedEntry returns the most specific allowed entry, or the empty string.
// Prefer exact matches, then the longest matched path (not counting '*').
func MatchedEntry(allow []string, method, p string) string {
	canonical := Canonical(p)
	best, length := "", 0
	for _, entry := range allow {
		if !EntryMatches(entry, method, p) {
			continue
		}
		_, pattern, _ := strings.Cut(entry, " ")
		wildcard := strings.HasSuffix(pattern, "/*")
		if !(canonical || wildcard && Safe(p)) {
			continue
		}
		if strings.HasPrefix(pattern, "=") {
			return entry
		}
		if n := len(strings.TrimSuffix(pattern, "*")); n > length {
			best, length = entry, n
		}
	}
	return best
}
