//go:build windows

package orchestrator

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/SurgeDM/Surge/internal/utils"
)

const (
	retryAttempts     = 5
	retryBaseInterval = 50 * time.Millisecond
)

// retryRemove wraps os.Remove with exponential backoff for transient Windows
// file-locking errors. On Windows, a file cannot be deleted while any process
// holds an open handle; handles may linger briefly after Close() returns due
// to OS buffering, antivirus scans, or garbage collection of finalizers.
func retryRemove(path string) error {
	var err error
	wait := retryBaseInterval
	for i := 0; i < retryAttempts; i++ {
		err = os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		utils.Debug("retryRemove(%s): attempt %d failed: %v", path, i+1, err)
		time.Sleep(wait)
		wait *= 2
	}
	return err
}

func isCrossDeviceErr(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}

func isLinkUnsupportedErr(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

func isTransientRenameErr(err error) bool {
	// Windows can report a missing delete-share handle as access denied.
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// retryRenameNoReplace wraps utils.RenameNoReplace with exponential backoff for
// transient Windows handle conflicts while returning terminal outcomes immediately.
func retryRenameNoReplace(oldpath, newpath string) error {
	var err error
	wait := retryBaseInterval
	for i := 0; i < retryAttempts; i++ {
		err = utils.RenameNoReplace(oldpath, newpath)
		if err == nil ||
			errors.Is(err, os.ErrExist) ||
			errors.Is(err, os.ErrNotExist) ||
			errors.Is(err, errors.ErrUnsupported) ||
			isCrossDeviceErr(err) ||
			!isTransientRenameErr(err) {
			return err
		}
		utils.Debug("retryRenameNoReplace(%s -> %s): attempt %d failed: %v", oldpath, newpath, i+1, err)
		if i < retryAttempts-1 {
			time.Sleep(wait)
			wait *= 2
		}
	}
	return err
}
