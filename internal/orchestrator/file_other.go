//go:build !windows

package orchestrator

import "os"

// retryRemove is a no-op wrapper on non-Windows platforms where file locking
// does not prevent deletion of open files.
func retryRemove(path string) error {
	return os.Remove(path)
}
