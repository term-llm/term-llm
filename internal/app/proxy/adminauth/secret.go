package adminauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/passkeyauth"
)

// Hash is the hex SHA-256 used for every stored or compared proxy secret.
func Hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// ParseSecret validates operator secret file contents and returns its hash.
// A secret with reservedPrefix (scoped admin API keys) could never
// authenticate as a header, so it is rejected.
func ParseSecret(b []byte, reservedPrefix string) (string, error) {
	token := strings.TrimSpace(string(b))
	clear(b)
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("admin token must have at least 32 non-whitespace characters; provision 256 random bits")
	}
	if reservedPrefix != "" && strings.HasPrefix(token, reservedPrefix) {
		return "", fmt.Errorf("admin token must not be an admin API key (%s...); provision a separate random secret", reservedPrefix)
	}
	return Hash(token), nil
}

// HTTPSOrigin normalises an operator-supplied HTTPS origin without a path.
func HTTPSOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("public URL must be an HTTPS origin")
	}
	hostname := strings.ToLower(u.Hostname())
	host := hostname
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host = net.JoinHostPort(hostname, port)
	}
	return "https://" + host, nil
}

// HostGrant loads an optional one-use bootstrap or recovery host secret. It
// must differ from the persistent operator secret (adminHash, if any), which
// would otherwise outlive the one-use grant as a full-admin credential.
// A configured but disabled file (for example bootstrap after enrollment) is
// still checked for reuse when readable.
func HostGrant(kind passkeyauth.GrantKind, path string, enabled bool, adminHash string) (*passkeyauth.Grants, error) {
	if path == "" || !enabled && adminHash == "" {
		return passkeyauth.NewGrants(kind, nil, nil, nil)
	}
	secret, err := readHostSecret(path)
	defer clear(secret)
	if err != nil && enabled {
		return nil, fmt.Errorf("passkey %s %w", kind, err)
	}
	if err == nil && adminHash != "" && Hash(strings.TrimSpace(string(secret))) == adminHash {
		return nil, fmt.Errorf("passkey %s secret must differ from --admin-token-file", kind)
	}
	if !enabled {
		return passkeyauth.NewGrants(kind, nil, nil, nil)
	}
	return passkeyauth.NewGrants(kind, secret, nil, nil)
}

// Bound before the shared private-file reader; never expose contents/errors.
func readHostSecret(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Size() > 4096 {
		return nil, fmt.Errorf("file unavailable or too large")
	}
	secret, err := passkeyauth.ReadPrivateSecretFile(path)
	if err != nil {
		return nil, fmt.Errorf("file must contain a private non-symlink host secret")
	}
	return secret, nil
}

// CreateBootstrapFile writes a fresh enrollment secret into an already checked
// and locked auth directory. A new file avoids symlink adoption and rearming a
// secret left behind by an interrupted process.
func CreateBootstrapFile(dir string) (path string, err error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", fmt.Errorf("generate enrollment secret: %w", err)
	}
	defer clear(secret[:])
	f, err := fileprivacy.CreateTemp(dir, "bootstrap-*")
	if err != nil {
		return "", fmt.Errorf("create enrollment secret file: %w", err)
	}
	path = f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	_, err = fmt.Fprintln(f, hex.EncodeToString(secret[:]))
	closeErr := f.Close()
	if err != nil {
		return path, fmt.Errorf("write enrollment secret: %w", err)
	}
	if closeErr != nil {
		return path, fmt.Errorf("close enrollment secret: %w", closeErr)
	}
	return path, nil
}
