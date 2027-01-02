//go:build windows

package orchestrator

import (
	"os"
	"path/filepath"
	"time"

	"github.com/SurgeDM/Surge/internal/utils"
	"golang.org/x/sys/windows"
)

func openWorkingFile(path string) (workingFileIdentity, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	// Root.OpenFile shares delete access so this handle does not block cleanup.
	return root.OpenFile(filepath.Base(path), os.O_RDONLY|windows.O_FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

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

// retryFileRemoval retries after transient Windows file-locking errors.
func retryFileRemoval(path string, remove func(string) error) error {
	var err error
	wait := retryBaseInterval
	for i := 0; i < retryAttempts; i++ {
		err = remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		utils.Debug("retryRemove(%s): attempt %d failed: %v", path, i+1, err)
		if i+1 < retryAttempts {
			time.Sleep(wait)
			wait *= 2
		}
	}
	return err
}
