package extensions

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Source identifies an extension published on GitHub: a repository, an
// optional ref (branch, tag or commit; empty means the default branch) and an
// optional subdirectory holding extension.yaml.
type Source struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Ref   string `json:"ref,omitempty"`
	Path  string `json:"path,omitempty"`
}

var (
	validOwner = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	validRepo  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	validRef   = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
)

// ParseSource accepts owner/repo[/sub/path][@ref] or a github.com URL, including
// https://github.com/owner/repo/tree/<ref>/<sub/path>. Refs containing slashes
// are only unambiguous in the @ref form.
func ParseSource(raw string) (Source, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Source{}, fmt.Errorf("empty extension source")
	}
	var s Source
	var parts []string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return Source{}, fmt.Errorf("invalid URL: %w", err)
		}
		if u.Scheme != "https" || (u.Host != "github.com" && u.Host != "www.github.com") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return Source{}, fmt.Errorf("only https://github.com/ URLs are supported")
		}
		parts = splitPath(u.Path)
		if len(parts) >= 2 {
			parts[1] = strings.TrimSuffix(parts[1], ".git")
		}
		if len(parts) > 2 {
			if parts[2] != "tree" || len(parts) < 4 {
				return Source{}, fmt.Errorf("unsupported GitHub URL; use https://github.com/owner/repo or .../tree/<ref>/<path>")
			}
			s.Ref = parts[3]
			parts = append(parts[:2], parts[4:]...)
		}
	} else {
		if i := strings.LastIndex(raw, "@"); i >= 0 {
			s.Ref = raw[i+1:]
			raw = raw[:i]
			if s.Ref == "" {
				return Source{}, fmt.Errorf("empty ref after @")
			}
		}
		parts = splitPath(raw)
	}
	if len(parts) < 2 {
		return Source{}, fmt.Errorf("extension source must include owner/repo")
	}
	s.Owner, s.Repo, s.Path = parts[0], parts[1], strings.Join(parts[2:], "/")
	return s, s.validate()
}

func splitPath(p string) []string {
	var parts []string
	for _, part := range strings.Split(p, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func (s Source) validate() error {
	if !validOwner.MatchString(s.Owner) {
		return fmt.Errorf("invalid GitHub owner %q", s.Owner)
	}
	if !validRepo.MatchString(s.Repo) || s.Repo == "." || s.Repo == ".." {
		return fmt.Errorf("invalid GitHub repository %q", s.Repo)
	}
	if s.Ref != "" && (!validRef.MatchString(s.Ref) || strings.Contains(s.Ref, "..") || strings.HasPrefix(s.Ref, "/") || strings.HasSuffix(s.Ref, "/")) {
		return fmt.Errorf("invalid ref %q", s.Ref)
	}
	if s.Path != "" && (!safePath(s.Path) || path.Clean(s.Path) != s.Path) {
		return fmt.Errorf("invalid path %q", s.Path)
	}
	return nil
}

// String renders the canonical owner/repo[/path][@ref] form ParseSource accepts.
func (s Source) String() string {
	out := s.Owner + "/" + s.Repo
	if s.Path != "" {
		out += "/" + s.Path
	}
	if s.Ref != "" {
		out += "@" + s.Ref
	}
	return out
}

// SameRepository reports whether two sources point at the same extension,
// ignoring the ref they track.
func (s Source) SameRepository(o Source) bool {
	return strings.EqualFold(s.Owner, o.Owner) && strings.EqualFold(s.Repo, o.Repo) && s.Path == o.Path
}

// DefaultID derives an extension ID from the source's last path segment, or the
// repository name without a term-llm- prefix.
func (s Source) DefaultID() string {
	name := s.Repo
	if s.Path != "" {
		name = path.Base(s.Path)
	}
	name = strings.ToLower(name)
	for _, prefix := range []string{"term-llm-extension-", "term-llm-"} {
		name = strings.TrimPrefix(name, prefix)
	}
	name = strings.TrimSuffix(name, "-extension")
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r == '_' || r == '.':
			return '-'
		}
		return -1
	}, name)
	return strings.Trim(name, "-")
}

// OfficialOwner is the GitHub organization whose extensions can count as
// official. Official extensions skip the default AI review prompt; the static
// check still runs on them.
const OfficialOwner = "term-llm"

// InOfficialOrg reports whether the source names a repository in the term-llm
// organization. That alone does not make it official: GitHub serves commits
// from forks through the parent repository, so Plan.Official also requires the
// commit to be on the repository's default branch.
func (s Source) InOfficialOrg() bool { return strings.EqualFold(s.Owner, OfficialOwner) }
