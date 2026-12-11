package extensions

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"time"
)

// LockFile records where installed extensions came from. It lives beside
// extensions.yaml and is owned by term-llm; hand-made extensions have no entry.
const LockFile = "extensions.lock.json"

// maxLockBytes leaves room for per-file hashes of many extensions and their
// rollback copies.
const maxLockBytes = 16 << 20

// Installed describes one extension installed from a source.
type Installed struct {
	Source      Source `json:"source"`
	Commit      string `json:"commit"`
	ContentHash string `json:"content_hash"`
	// Files maps each installed file to its hex SHA-256, so an update can tell
	// which files were edited locally. Records written before it existed lack
	// it; ContentHash still detects that something changed.
	Files       map[string]string `json:"files,omitempty"`
	HasJS       bool              `json:"has_js"`
	InstalledAt time.Time         `json:"installed_at"`
	// Previous is the version kept in .previous/<id> for rollback, if any.
	Previous *Installed `json:"previous,omitempty"`
}

type lockDocument struct {
	Version    int                   `json:"version"`
	Extensions map[string]*Installed `json:"extensions"`
}

// ReadLock returns installed-extension records keyed by ID. A missing lock
// file means nothing was installed from a source.
func ReadLock(dir string) (map[string]*Installed, error) {
	root, err := os.OpenRoot(dir)
	if os.IsNotExist(err) {
		return map[string]*Installed{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readLock(root)
}

func readLock(root *os.Root) (map[string]*Installed, error) {
	data, err := readBounded(root, LockFile, maxLockBytes)
	if os.IsNotExist(err) {
		return map[string]*Installed{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", LockFile, err)
	}
	var doc lockDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", LockFile, err)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("%s has unsupported version %d", LockFile, doc.Version)
	}
	if doc.Extensions == nil {
		doc.Extensions = map[string]*Installed{}
	}
	for id, entry := range doc.Extensions {
		if !ValidID(id) {
			return nil, fmt.Errorf("%s contains invalid extension ID %q", LockFile, id)
		}
		for e := entry; e != nil; e = e.Previous {
			if err := e.Source.validate(); err != nil || !commitSHA.MatchString(e.Commit) {
				return nil, fmt.Errorf("%s has an invalid record for %s", LockFile, id)
			}
			if e.Previous != nil && e.Previous.Previous != nil {
				return nil, fmt.Errorf("%s has an invalid record for %s", LockFile, id)
			}
			for name, hash := range e.Files {
				if !safePath(name) || !fileHash.MatchString(hash) {
					return nil, fmt.Errorf("%s has an invalid record for %s", LockFile, id)
				}
			}
		}
	}
	return doc.Extensions, nil
}

// lockWriter is swapped in tests to exercise partial-failure recovery.
var lockWriter = writeLock

func writeLock(root *os.Root, entries map[string]*Installed) error {
	data, err := json.MarshalIndent(lockDocument{Version: 1, Extensions: entries}, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > maxLockBytes {
		// The reader would refuse it; fail while the change can still be undone.
		return fmt.Errorf("%s would exceed %d bytes", LockFile, maxLockBytes)
	}
	return writeFileAtomic(root, LockFile, append(data, '\n'))
}

// writeFileAtomic replaces name inside root through a temporary file, so a
// racing symlink cannot redirect the write outside the directory.
func writeFileAtomic(root *os.Root, name string, data []byte) error {
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file", name)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	tmp := "." + name + "-" + randomSuffix() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, bytes.NewReader(data)); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return err
	}
	syncDir(root, path.Dir(name))
	return nil
}

func randomSuffix() string {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(nonce[:])
}

var fileHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fileHashes records each file's hex SHA-256 for Installed.Files.
func fileHashes(files map[string][]byte) map[string]string {
	hashes := make(map[string]string, len(files))
	for name, b := range files {
		sum := sha256.Sum256(b)
		hashes[name] = hex.EncodeToString(sum[:])
	}
	return hashes
}

// ContentHash fingerprints a file set independent of map order.
func ContentHash(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(files[name]))
		h.Write(files[name])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
