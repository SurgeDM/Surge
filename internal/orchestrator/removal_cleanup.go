package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

type workingFileIdentity interface {
	Stat() (os.FileInfo, error)
	Close() error
}

type removalFile struct {
	path     string
	identity workingFileIdentity
	removed  bool
}

type removalCleanup struct {
	event           types.DownloadEvent
	metadataDeleted bool
	detailPending   bool

	mu     sync.Mutex // protects retained identities during retries and shutdown
	files  []removalFile
	closed bool
}

func persistRemoval(event types.DownloadEvent) (*removalCleanup, error) {
	cleanup := &removalCleanup{event: event}
	if err := cleanup.prepare(); err != nil {
		return cleanup.abort(err)
	}
	if err := store.DeleteState(event.DownloadID); err != nil {
		if _, committed := errors.AsType[*store.RemovalCleanupError](err); !committed {
			return cleanup.abort(fmt.Errorf("delete download state: %w", err))
		}
		// The master record is gone. Keep the original file identities for retry.
		cleanup.metadataDeleted = true
		cleanup.detailPending = true
		return cleanup, err
	}
	cleanup.metadataDeleted = true
	if err := cleanup.remove(retryFileRemoval); err != nil {
		return cleanup, err
	}
	return nil, nil
}

func (cleanup *removalCleanup) prepare() error {
	path := cleanup.event.DestPath
	if path == "" {
		return nil
	}
	if cleanup.event.PurgeArtifact {
		if err := cleanup.addFile(path); err != nil {
			return err
		}
	}
	if !cleanup.event.Completed || cleanup.event.PurgeArtifact {
		return cleanup.addFile(path + types.IncompleteSuffix)
	}
	return nil
}

func (cleanup *removalCleanup) addFile(path string) error {
	file, err := openWorkingFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open file for removal: %w", err)
	}
	// Keep the reference live so an unlinked file's identity cannot be recycled.
	cleanup.files = append(cleanup.files, removalFile{path: path, identity: file})
	return nil
}

func (cleanup *removalCleanup) abort(cause error) (*removalCleanup, error) {
	if err := cleanup.release(); err != nil {
		return cleanup, errors.Join(cause, err)
	}
	return nil, cause
}

func (cleanup *removalCleanup) remove(retry func(string, func(string) error) error) error {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	if cleanup.closed {
		return context.Canceled
	}
	if cleanup.detailPending {
		if err := store.RetryDetailCleanup(cleanup.event.DownloadID); err != nil {
			return err
		}
		cleanup.detailPending = false
	}
	for i := range cleanup.files {
		file := &cleanup.files[i]
		if file.identity == nil {
			continue
		}
		if !file.removed {
			if err := retry(file.path, file.removeIfSame); err != nil {
				if file.path == cleanup.event.DestPath {
					return fmt.Errorf("remove completed file: %w", err)
				}
				return fmt.Errorf("remove incomplete file: %w", err)
			}
			file.removed = true
		}
		if err := file.release(); err != nil {
			return err
		}
	}
	return nil
}

func (file *removalFile) removeIfSame(path string) error {
	current, err := fileIdentity(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	original, err := file.identity.Stat()
	// Darwin can report ENOENT for an open directory after it was unlinked.
	// The current path then belongs to a replacement.
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (file *removalFile) release() error {
	// A private hard link retains file data after the original name is removed.
	// Keep it available for retry if unlinking it fails.
	if anchor, ok := file.identity.(interface{ release() error }); ok {
		if err := anchor.release(); err != nil {
			return fmt.Errorf("release cleanup identity for %q: %w", file.path, err)
		}
	}
	file.close()
	return nil
}

func (file *removalFile) close() {
	if file.identity == nil {
		return
	}
	if err := file.identity.Close(); err != nil {
		utils.Debug("Lifecycle: failed to close cleanup identity for %s: %v", file.path, err)
	}
	file.identity = nil
}

func (cleanup *removalCleanup) release() error {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	if cleanup.closed {
		return context.Canceled
	}
	var errs []error
	for i := range cleanup.files {
		if err := cleanup.files[i].release(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cleanup *removalCleanup) close() {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	cleanup.closed = true
	for i := range cleanup.files {
		cleanup.files[i].close()
	}
}
