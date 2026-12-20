//go:build !windows

package orchestrator

import (
	"errors"
	"os"
	"syscall"

	"github.com/SurgeDM/Surge/internal/utils"
)

func isCrossDeviceErr(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func isLinkUnsupportedErr(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS)
}

// retryRemove is a no-op wrapper on non-Windows platforms where file locking
// does not prevent deletion of open files.
func retryRemove(path string) error {
	return os.Remove(path)
}

// retryRenameNoReplace delegates directly to atomic no-replace rename on non-Windows platforms.
func retryRenameNoReplace(oldpath, newpath string) error {
	return utils.RenameNoReplace(oldpath, newpath)
}
