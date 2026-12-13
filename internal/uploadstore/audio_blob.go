package uploadstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"

	"github.com/term-llm/term-llm/internal/appdata"
)

const audioBlobsDir = "transcript-audio"

// StoreAudioBlob writes one content-addressed, private transcript recording.
// Repeated transcript snapshots and archived copies refer to the same bytes.
func StoreAudioBlob(raw []byte) (string, error) {
	key := audioBlobDigest(raw)
	root, err := audioBlobRoot(true)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if info, err := root.Lstat(key); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(raw)) {
		return key, nil
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	stage := ".stage-" + hex.EncodeToString(entropy[:])
	f, err := root.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer root.Remove(stage)
	defer f.Close()
	if _, err := f.Write(raw); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := root.Link(stage, key); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := syncDirectories(root, "."); err != nil {
		return "", err
	}
	return key, nil
}

// ReadAudioBlob accepts only a canonical digest and verifies the bytes before
// returning them. It cannot be used to load an arbitrary local file or URL.
func ReadAudioBlob(key string, maxBytes int64) ([]byte, error) {
	if len(key) != sha256.Size*2 {
		return nil, ErrInvalidUpload
	}
	if decoded, err := hex.DecodeString(key); err != nil || hex.EncodeToString(decoded) != key {
		return nil, ErrInvalidUpload
	}
	root, err := audioBlobRoot(false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := readReferenceFile(root, key, maxBytes)
	if err != nil {
		return nil, err
	}
	if audioBlobDigest(raw) != key {
		return nil, ErrInvalidUpload
	}
	return raw, nil
}

func audioBlobRoot(create bool) (*os.Root, error) {
	dir, err := appdata.GetDataDir()
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if create {
		if err := root.Mkdir(audioBlobsDir, 0o700); err == nil {
			if err := syncDirectories(root, "."); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := root.Lstat(audioBlobsDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrInvalidUpload
	}
	return root.OpenRoot(audioBlobsDir)
}

func audioBlobDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
