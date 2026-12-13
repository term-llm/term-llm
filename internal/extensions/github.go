package extensions

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/term-llm/term-llm/internal/providerhttp"
)

const (
	githubAPIBase = "https://api.github.com"
	// maxArchiveBytes bounds the compressed download; files outside the
	// extension's subdirectory still count, so it is larger than MaxBytes.
	maxArchiveBytes = 128 << 20
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Fetcher downloads extension files from GitHub at an exact commit.
type Fetcher interface {
	ResolveCommit(ctx context.Context, s Source) (string, error)
	Download(ctx context.Context, s Source, commit string) (map[string][]byte, error)
	// OnDefaultBranch reports whether commit is the default branch's tip or one
	// of its ancestors. GitHub serves commits from any fork in the network
	// through the parent repository, so a resolved commit alone proves nothing
	// about who wrote it.
	OnDefaultBranch(ctx context.Context, s Source, commit string) (bool, error)
}

// GitHubFetcher uses the GitHub REST API. GITHUB_API_URL overrides the API root
// and GITHUB_TOKEN, when set, raises rate limits and allows private repos.
type GitHubFetcher struct {
	HTTP    *http.Client
	BaseURL string
	Token   string
}

func NewGitHubFetcher() (*GitHubFetcher, error) {
	base, err := providerhttp.EnvBaseURL("GITHUB_API_URL", githubAPIBase)
	if err != nil {
		return nil, err
	}
	token := os.Getenv("GITHUB_TOKEN")
	if token != "" && !secureEndpoint(base) {
		return nil, fmt.Errorf("refusing to send GITHUB_TOKEN to %s over plain HTTP; use https or unset GITHUB_TOKEN", base)
	}
	return &GitHubFetcher{HTTP: &http.Client{Timeout: 10 * time.Minute}, BaseURL: base, Token: token}, nil
}

// secureEndpoint allows HTTPS anywhere and plain HTTP only to loopback.
func secureEndpoint(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
}

func (f *GitHubFetcher) get(ctx context.Context, endpoint, accept string) (*http.Response, error) {
	return f.getWith(ctx, f.HTTP, endpoint, accept)
}

func (f *GitHubFetcher) getWith(ctx context.Context, client *http.Client, endpoint, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.BaseURL+endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if f.Token != "" {
		// net/http drops Authorization when a redirect leaves the API host.
		req.Header.Set("Authorization", "Bearer "+f.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body := providerhttp.ReadBodyAndClose(resp, 4<<10)
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusUnprocessableEntity:
			return nil, fmt.Errorf("GitHub returned %s: repository or ref not found (set GITHUB_TOKEN for private repositories)", resp.Status)
		case http.StatusForbidden, http.StatusTooManyRequests:
			return nil, fmt.Errorf("GitHub returned %s; you may be rate limited (set GITHUB_TOKEN): %s", resp.Status, strings.TrimSpace(string(body)))
		}
		return nil, fmt.Errorf("GitHub returned %s", resp.Status)
	}
	return resp, nil
}

func (f *GitHubFetcher) ResolveCommit(ctx context.Context, s Source) (string, error) {
	ref := s.Ref
	if ref == "" {
		ref = "HEAD"
	}
	endpoint := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) + "/commits/" + url.PathEscape(ref)
	resp, err := f.get(ctx, endpoint, "application/vnd.github.sha")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", s, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", s, err)
	}
	sha := strings.TrimSpace(string(b))
	if !commitSHA.MatchString(sha) {
		return "", fmt.Errorf("resolve %s: unexpected commit response", s)
	}
	return sha, nil
}

func (f *GitHubFetcher) Download(ctx context.Context, s Source, commit string) (map[string][]byte, error) {
	if !commitSHA.MatchString(commit) {
		return nil, fmt.Errorf("download %s: invalid commit %q", s, commit)
	}
	endpoint := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) + "/tarball/" + commit
	resp, err := f.get(ctx, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", s, err)
	}
	defer resp.Body.Close()
	files, err := ExtractTarball(io.LimitReader(resp.Body, maxArchiveBytes+1), s.Path)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", s, err)
	}
	return files, nil
}

// maxCompareBytes bounds the compare response read while looking for its
// status; the fields before it describe two commits.
const maxCompareBytes = 4 << 20

func (f *GitHubFetcher) OnDefaultBranch(ctx context.Context, s Source, commit string) (bool, error) {
	if !commitSHA.MatchString(commit) {
		return false, fmt.Errorf("check %s: invalid commit %q", s, commit)
	}
	// HEAD names the default branch. "behind" and "identical" mean the commit
	// is reachable from it; "ahead" and "diverged" mean it is not.
	endpoint := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) + "/compare/HEAD..." + commit + "?per_page=1"
	// A repository moved out of the organization keeps redirecting from its
	// old name, so a redirect here means the answer is about someone else's
	// repository.
	noRedirect := *f.HTTP
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := f.getWith(ctx, &noRedirect, endpoint, "application/vnd.github+json")
	if err != nil {
		return false, fmt.Errorf("check %s: %w", s, err)
	}
	defer resp.Body.Close()
	status, err := compareStatus(io.LimitReader(resp.Body, maxCompareBytes))
	if err != nil {
		return false, fmt.Errorf("check %s: %w", s, err)
	}
	return status == "behind" || status == "identical", nil
}

// compareStatus reads the top-level "status" of a compare response, stopping
// there so the file list after it is never read.
func compareStatus(r io.Reader) (string, error) {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", errors.New("unexpected compare response")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("read compare response: %w", err)
		}
		if key, _ := tok.(string); key == "status" {
			var status string
			if err := dec.Decode(&status); err != nil {
				return "", fmt.Errorf("read compare status: %w", err)
			}
			return status, nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return "", fmt.Errorf("read compare response: %w", err)
		}
	}
	return "", errors.New("compare response has no status")
}

// ExtractTarball reads a GitHub repository tarball (one top-level directory)
// and returns the files under subdir, keyed by path relative to it. Only files
// the extension format can use are kept. Links, devices and paths outside the
// subdirectory never reach the caller, and the same file-count and size limits
// as the extension scanner apply.
func ExtractTarball(r io.Reader, subdir string) (map[string][]byte, error) {
	counter := &countingReader{r: r}
	gz, err := gzip.NewReader(counter)
	if err != nil {
		return nil, fmt.Errorf("read archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	prefix := ""
	if subdir != "" {
		prefix = subdir + "/"
	}
	files := map[string][]byte{}
	total, sqlSize := 0, 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		if counter.n > maxArchiveBytes {
			return nil, fmt.Errorf("archive exceeds %d bytes", maxArchiveBytes)
		}
		// GitHub wraps the tree in "<owner>-<repo>-<sha>/"; drop that segment.
		_, name, _ := strings.Cut(h.Name, "/")
		rel, selected := strings.CutPrefix(strings.TrimSuffix(name, "/"), prefix)
		if !selected || rel == "" {
			continue
		}
		private := inDatabaseDir(rel) && h.Typeflag != tar.TypeXGlobalHeader
		if private {
			if err := checkArchivedDatabaseFile(rel, h, files, sqlSize); err != nil {
				return nil, err
			}
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg:
		case tar.TypeSymlink, tar.TypeLink:
			if keepInstalled(rel) {
				return nil, fmt.Errorf("links are not supported: %s", rel)
			}
			continue
		default:
			continue
		}
		if strings.IndexFunc(rel, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("file name contains control characters: %q", rel)
		}
		if !safePath(rel) || !keepInstalled(rel) || hasHiddenSegment(rel) {
			continue
		}
		if len(files) >= MaxFiles {
			return nil, fmt.Errorf("too many files (limit %d)", MaxFiles)
		}
		if h.Size > MaxBytes {
			return nil, fmt.Errorf("file exceeds size limit: %s", rel)
		}
		b, err := io.ReadAll(io.LimitReader(tr, MaxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		total += len(b)
		if len(b) > MaxBytes || total > MaxBytes {
			return nil, fmt.Errorf("extension exceeds %d bytes", MaxBytes)
		}
		if private {
			sqlSize += len(b)
		}
		files[rel] = b
	}
	if files["extension.yaml"] == nil {
		where := "the repository root"
		if subdir != "" {
			where = subdir
		}
		return nil, fmt.Errorf("no extension.yaml in %s", where)
	}
	return files, nil
}

func checkArchivedDatabaseFile(name string, h *tar.Header, files map[string][]byte, used int) error {
	if err := checkDatabasePath(name, h.Typeflag == tar.TypeDir); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeDir {
		return nil
	}
	if h.Typeflag != tar.TypeReg {
		return fmt.Errorf("database file must be a regular file: %s", name)
	}
	if _, exists := files[name]; exists {
		return fmt.Errorf("duplicate database file: %s", name)
	}
	if h.Size > int64(maxDatabaseBytes-used) {
		return fmt.Errorf("database files exceed %d bytes", maxDatabaseBytes)
	}
	return nil
}

// keepInstalled reports whether an installed extension keeps this file: its
// manifest, public assets, private SQL, and plain-text docs and licenses.
func keepInstalled(rel string) bool {
	if inDatabaseDir(rel) {
		return databaseFile(rel)
	}
	if rel == "extension.yaml" || supported(rel) {
		return true
	}
	base := strings.ToUpper(path.Base(rel))
	switch strings.ToLower(path.Ext(rel)) {
	case ".md", ".txt":
		return true
	case "":
		return strings.HasPrefix(base, "LICENSE") || strings.HasPrefix(base, "COPYING") || strings.HasPrefix(base, "NOTICE")
	}
	return false
}

func hasHiddenSegment(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
