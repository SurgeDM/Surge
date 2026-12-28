//go:build !windows

package orchestrator

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

// A private hard link keeps the inode alive when the caller can unlink the
// file but does not have permission to open it.
type workingFileLink struct {
	parent   *os.Root
	dir      *os.Root
	name     string
	unlinked bool
	released bool
}

func linkWorkingFile(path string) (workingFileIdentity, error) {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	name := ".surge-removal-" + uuid.NewString()
	if err := parent.Mkdir(name, 0700); err != nil {
		_ = parent.Close()
		return nil, err
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		_ = parent.Remove(name)
		_ = parent.Close()
		return nil, err
	}
	link := &workingFileLink{parent: parent, dir: dir, name: name}
	if err := parent.Link(filepath.Base(path), filepath.Join(name, "partial")); err != nil {
		_ = dir.Close()
		_ = parent.Remove(name)
		_ = parent.Close()
		return nil, err
	}
	return link, nil
}

func (link *workingFileLink) Stat() (os.FileInfo, error) {
	return link.dir.Lstat("partial")
}

func (link *workingFileLink) release() error {
	if link.released {
		return nil
	}
	if !link.unlinked {
		if err := link.dir.Remove("partial"); err != nil && !os.IsNotExist(err) {
			return err
		}
		link.unlinked = true
	}
	current, err := link.parent.Lstat(link.name)
	if os.IsNotExist(err) {
		link.released = true
		return nil
	}
	if err != nil {
		return err
	}
	original, err := link.dir.Stat(".")
	if err != nil {
		return err
	}
	// Do not remove a replacement directory after the anchor has been released.
	if os.SameFile(current, original) {
		if err := link.parent.Remove(link.name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	link.released = true
	return nil
}

func (link *workingFileLink) Close() error {
	return errors.Join(link.release(), link.dir.Close(), link.parent.Close())
}
