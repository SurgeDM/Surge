package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"github.com/SurgeDM/Surge/internal/types"
)

// SetCategory persists an explicit assignment independently of engine snapshots.
func SetCategory(id, category string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	for i := range list.Downloads {
		if list.Downloads[i].ID == id {
			list.Downloads[i].CategoryMoveError = ""
			list.Downloads[i].PendingCategoryMove = ""
			list.Downloads[i].CategoryAssigned = true
			list.Downloads[i].CategoryOverride = &category
			return saveMasterListLocked(list)
		}
	}
	return fmt.Errorf("%w: %s", types.ErrNotFound, id)
}

// CategoryMoveCleanupError reports a committed move whose original copy
// could not be removed.
type CategoryMoveCleanupError struct{ err error }

func (e *CategoryMoveCleanupError) Error() string { return e.err.Error() }
func (e *CategoryMoveCleanupError) Unwrap() error { return e.err }

// MoveCompletedCategory saves the new destination before removing the source.
// Destination creation is exclusive, so existing files are never replaced.
func MoveCompletedCategory(id, category, directory string, onMoving ...func(bool)) error {
	notify := moveNotifier(onMoving)
	defer notify(false)
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	for i := range list.Downloads {
		entry := &list.Downloads[i]
		if entry.ID != id {
			continue
		}
		if entry.Status != "completed" {
			return fmt.Errorf("download must complete before moving")
		}
		source := entry.DestPath
		if _, err := os.Stat(source); err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("move failed: file missing: %w", err)
			}
			return fmt.Errorf("move failed: cannot access source: %w", err)
		}
		target, err := categoryMoveTarget(directory, source)
		if err != nil {
			return err
		}
		if target == source {
			entry.PendingCategoryMove = ""
			entry.CategoryMoveError = ""
			entry.CategoryAssigned = true
			entry.CategoryOverride = &category
			return saveMasterListLocked(list)
		}
		fresh, index, err := copyCategoryOutsideLock(list, i, target, notify)
		if err != nil {
			return fmt.Errorf("move failed: %w", err)
		}
		list = fresh
		entry = &list.Downloads[index]
		entry.DestPath = target
		entry.CategoryMoveError = ""
		entry.PendingCategoryMove = ""
		entry.CategoryAssigned = true
		entry.CategoryOverride = &category
		return commitCategoryMoveLocked(list, source, target, fmt.Sprintf("file saved at %s, but old copy could not be removed", target))
	}
	return fmt.Errorf("%w: %s", types.ErrNotFound, id)
}

func categoryMoveTarget(directory, source string) (string, error) {
	name := filepath.Base(source)
	if !filepath.IsAbs(directory) || !filepath.IsLocal(name) || name == "." {
		return "", fmt.Errorf("invalid category destination or filename")
	}
	return filepath.Join(directory, name), nil
}

func rollbackCategoryCopy(target string, cause error) error {
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return errors.Join(cause, fmt.Errorf("rollback category copy: %w", err))
	}
	return cause
}

func commitCategoryMoveLocked(list *types.MasterList, source, target, cleanupMessage string) error {
	if err := saveMasterListLocked(list); err != nil {
		return rollbackCategoryCopy(target, err)
	}
	if err := os.Remove(source); err != nil {
		return &CategoryMoveCleanupError{fmt.Errorf("%s: %w", cleanupMessage, err)}
	}
	return nil
}

// ScheduleCategoryMove persists a move request without changing an open file.
func ScheduleCategoryMove(id, category, directory string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	for i := range list.Downloads {
		if list.Downloads[i].ID == id {
			if list.Downloads[i].Status == "completed" {
				return fmt.Errorf("download completed; retry category move")
			}
			list.Downloads[i].CategoryAssigned = true
			list.Downloads[i].CategoryOverride = &category
			list.Downloads[i].CategoryMoveError = ""
			list.Downloads[i].PendingCategoryMove = directory
			return saveMasterListLocked(list)
		}
	}
	return types.ErrNotFound
}

// copyCategoryFile creates a durable destination without overwriting anything.
func copyCategoryFile(source, target string) (err error) {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file")
	}
	if err := os.Link(source, target); err == nil {
		return nil
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		_ = out.Close()
		if err != nil {
			err = rollbackCategoryCopy(target, err)
		}
	}()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// movingDownloads is transient: persisted completion and destination only change
// after a successful copy. All access is protected by masterMu.
var movingDownloads = make(map[string]bool)
var changingDownloads = make(map[string]int)

// BeginDownloadChange prevents a move from starting midway through a service
// mutation (for example, between deleting metadata and deleting a file).
func BeginDownloadChange(id string) (func(), error) {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return nil, types.ErrMoving
	}
	changingDownloads[id]++
	return func() {
		masterMu.Lock()
		defer masterMu.Unlock()
		changingDownloads[id]--
		if changingDownloads[id] == 0 {
			delete(changingDownloads, id)
		}
	}, nil
}

func IsMoving(id string) bool {
	masterMu.RLock()
	defer masterMu.RUnlock()
	return movingDownloads[id]
}

// moveNotifier only sends the end notification if a copy actually started.
func moveNotifier(callbacks []func(bool)) func(bool) {
	started := false
	return func(moving bool) {
		if !moving && !started {
			return
		}
		started = moving
		if len(callbacks) > 0 && callbacks[0] != nil {
			callbacks[0](moving)
		}
	}
}

// Called with masterMu held; returns with it held. Other downloads remain
// readable and writable during filesystem work. The moving record is reserved.
func copyCategoryOutsideLock(list *types.MasterList, index int, target string, notify func(bool)) (*types.MasterList, int, error) {
	snapshot := list.Downloads[index]
	if changingDownloads[snapshot.ID] > 0 {
		return list, index, fmt.Errorf("download is being changed; retry move")
	}
	movingDownloads[snapshot.ID] = true
	masterMu.Unlock()
	notify(true)
	copyErr := os.MkdirAll(filepath.Dir(target), 0755)
	if copyErr == nil {
		copyErr = copyCategoryFile(snapshot.DestPath, target)
	}
	masterMu.Lock()
	delete(movingDownloads, snapshot.ID)
	fresh, err := loadMasterListUnlocked()
	if err == nil {
		for i, entry := range fresh.Downloads {
			if entry.ID == snapshot.ID && reflect.DeepEqual(entry, snapshot) {
				return fresh, i, copyErr
			}
		}
		err = fmt.Errorf("download changed while moving; file kept at original location")
	}
	if copyErr == nil {
		err = rollbackCategoryCopy(target, err)
	}
	return nil, 0, err
}
