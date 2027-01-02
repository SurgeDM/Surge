//go:build !linux && !darwin && !freebsd && !windows

package orchestrator

import (
	"errors"
	"os"
	"syscall"
)

func openWorkingFile(path string) (workingFileIdentity, error) {
	// Normal files and directories need only a descriptor. For an unreadable
	// file or a symlink, try to pin the directory entry with a hard link.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsPermission(err) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
		return linkWorkingFile(path)
	}
	return file, err
}
