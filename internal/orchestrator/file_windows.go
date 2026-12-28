//go:build windows

package orchestrator

import (
	"os"
	"path/filepath"
	"time"

	"github.com/SurgeDM/Surge/internal/utils"
)

const (
	retryAttempts     = 5
	retryBaseInterval = 50 * time.Millisecond
)

func fileIdentity(path string) (os.FileInfo, error) {
	// Root.Lstat obtains the file ID from a handle. Ordinary Lstat can defer
	// looking it up by path until SameFile, when the path may name a new file.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Lstat(filepath.Base(path))
}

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
