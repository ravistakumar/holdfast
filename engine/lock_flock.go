//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package engine

import (
	"io"
	"os"
	"syscall"
)

// lockDir takes an exclusive advisory lock on path, so that two processes
// cannot append to the same logs. The lock is released when the returned
// closer is closed or the process exits, however it exits.
func lockDir(path string) (io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
