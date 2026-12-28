//go:build !linux && !freebsd && !windows

package orchestrator

import (
	"errors"
	"os"
	"path/filepath"
)

// A private hard link keeps the inode alive when the filesystem does not
// allow opening a file that the caller can still unlink.
type workingFileLink struct {
	path string
}

func linkWorkingFile(path string) (workingFileIdentity, error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), ".surge-removal-")
	if err != nil {
		return nil, err
	}
	link := filepath.Join(dir, "partial")
	if err := os.Link(path, link); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	return workingFileLink{path: link}, nil
}

func (link workingFileLink) Stat() (os.FileInfo, error) {
	return os.Lstat(link.path)
}

func (link workingFileLink) Close() error {
	return errors.Join(os.Remove(link.path), os.Remove(filepath.Dir(link.path)))
}
