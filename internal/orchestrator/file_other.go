//go:build !windows

package orchestrator

import (
	"os"
	"syscall"
)

func openWorkingFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func fileIdentity(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}

func retryFileRemoval(path string, remove func(string) error) error {
	return remove(path)
}
