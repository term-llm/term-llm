package servepath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Canonical resolves symlinks in path, which need not exist.
func Canonical(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if os.IsNotExist(err) {
		return filepath.Clean(abs), nil
	}
	return "", err
}

// Same reports whether a and b name the same file. Blank paths are equal.
func Same(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return strings.TrimSpace(a) == "" && strings.TrimSpace(b) == ""
	}
	aa, errA := Canonical(a)
	bb, errB := Canonical(b)
	if errA != nil || errB != nil {
		cleanA, cleanB := filepath.Clean(a), filepath.Clean(b)
		if runtime.GOOS == "windows" {
			return strings.EqualFold(cleanA, cleanB)
		}
		return cleanA == cleanB
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(aa, bb)
	}
	return aa == bb
}

// Within reports whether path is dir or below it, by the rules of goos.
func Within(path, dir, goos string) bool {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	if goos == "windows" {
		path, dir = strings.ToLower(path), strings.ToLower(dir)
	}
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}
