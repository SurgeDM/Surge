//go:build !windows

package orchestrator

import "os"

func fileIdentity(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}

func retryFileRemoval(path string, remove func(string) error) error {
	return remove(path)
}
