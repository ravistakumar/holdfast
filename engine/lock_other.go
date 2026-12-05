//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package engine

import (
	"io"
	"os"
)

// lockDir is a best-effort stand-in on platforms without a locking call this
// package knows how to use: it creates the lock file but cannot stop a second
// process. Do not run two Holdfast processes on one data directory there.
func lockDir(path string) (io.Closer, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}
