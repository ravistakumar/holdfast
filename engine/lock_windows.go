//go:build windows

package engine

import (
	"io"
	"os"
	"syscall"
)

// lockDir opens path with no sharing allowed. While the handle is open, any
// other attempt to open the file fails, which makes it an exclusive lock that
// Windows releases when the process exits.
func lockDir(path string) (io.Closer, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0, // share mode: none
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}
