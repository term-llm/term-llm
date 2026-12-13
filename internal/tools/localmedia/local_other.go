//go:build !unix

package localmedia

import "os"

func openLocal(path string) (*os.File, error) { return os.Open(path) }
