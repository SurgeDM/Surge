package orchestrator

import (
	"cmp"
	"fmt"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
)

// Pause pauses an active download.
func (mgr *LifecycleManager) Pause(id string) error {
	unlock := mgr.lockDownload(id)
	defer unlock()

	if mgr.isRemoving(id) {
		return types.ErrRemoving
	}
	if store.IsMoving(id) {
		return types.ErrMoving
	}
	if mgr.pool == nil {
		return types.ErrEngineNotInit
	}

	if result := mgr.pool.Pause(id); result.Found {
		if result.QueuedConfig != nil && mgr.eventBus != nil {
			_ = mgr.eventBus.Publish(types.DownloadEvent{
				Type:         types.EventPaused,
				DownloadID:   id,
				Downloaded:   result.QueuedConfig.Downloaded,
				RateLimit:    result.QueuedConfig.RateLimit,
				RateLimitSet: result.QueuedConfig.RateLimitSet,
			})
		}
		return nil
	}

	// Downloads paused in a prior session are not tracked by the in-memory pool;
	// synthesize a paused event so the UI can clear any transient "pausing" spinner.
	entry, err := store.GetDownload(id)
	if err == nil && entry != nil {
		if entry.Status == "completed" || entry.Status == "paused" || entry.Status == "error" {
			return nil // A stopped record must not be rewritten as a fresh pause.
		}
		if mgr.eventBus != nil {
			_ = mgr.eventBus.Publish(types.DownloadEvent{
				Type:         types.EventPaused,
				DownloadID:   id,
				Filename:     entry.Filename,
				Downloaded:   entry.Downloaded,
				RateLimit:    entry.RateLimit,
				RateLimitSet: entry.RateLimitSet,
			})
		}
		return nil // Already stopped
	}

	return types.ErrNotFound
}

// Cancel stops the transfer and requests removal of its persisted state.
func (mgr *LifecycleManager) Cancel(id string) error {
	unlock := mgr.lockDownload(id)
	defer unlock()
	if err := mgr.shutdownCtx.Err(); err != nil {
		return err
	}
	if cleanup, pending := mgr.pendingRemoval(id); pending {
		if cleanup == nil {
			return nil
		}
		if err := cleanup.remove(retryFileRemoval); err != nil {
			return err
		}
		cleanup.close()
		if mgr.eventBus != nil {
			mgr.eventBus.publishLifecycleResult(types.DownloadEvent{
				Type: types.EventRemoved, DownloadID: id, Filename: cleanup.filename, DestPath: cleanup.destPath,
			})
		}
		mgr.finishRemoval(id, nil)
		return nil
	}
	if store.IsMoving(id) {
		return types.ErrMoving
	}

	var result types.CancelResult
	if mgr.pool != nil {
		result = mgr.pool.Cancel(id)
	}
	entry, err := store.GetDownload(id)
	if err != nil {
		return err
	}
	if !result.Found && entry == nil {
		return nil
	}
	if entry != nil {
		result.Filename = cmp.Or(result.Filename, entry.Filename)
		result.DestPath = cmp.Or(result.DestPath, entry.DestPath)
		result.Completed = result.Completed || entry.Status == "completed"
	}
	event := types.DownloadEvent{
		Type:       types.EventRemoved,
		DownloadID: id,
		Filename:   result.Filename,
		DestPath:   result.DestPath,
		Completed:  result.Completed,
	}
	if mgr.eventBus == nil {
		cleanup, err := persistRemoval(event)
		mgr.finishRemoval(id, cleanup)
		return err
	}

	mgr.downloadLocksMu.Lock()
	mgr.removals[id] = nil
	mgr.downloadLocksMu.Unlock()
	if err := mgr.eventBus.Publish(event); err != nil {
		mgr.finishRemoval(id, nil)
		return fmt.Errorf("queue download removal: %w", err)
	}
	return nil
}

func (mgr *LifecycleManager) isRemoving(id string) bool {
	_, pending := mgr.pendingRemoval(id)
	return pending
}

func (mgr *LifecycleManager) pendingRemoval(id string) (*removalCleanup, bool) {
	mgr.downloadLocksMu.Lock()
	defer mgr.downloadLocksMu.Unlock()
	cleanup, pending := mgr.removals[id]
	return cleanup, pending
}

func (mgr *LifecycleManager) finishRemoval(id string, cleanup *removalCleanup) {
	// The persistence worker can settle a removal without waiting on a command
	// that holds the per-ID lock while publishing to the bus.
	mgr.downloadLocksMu.Lock()
	mgr.removalVersion.Add(1)
	retain := cleanup != nil && mgr.shutdownCtx.Err() == nil
	if retain {
		mgr.removals[id] = cleanup
	} else {
		delete(mgr.removals, id)
	}
	mgr.downloadLocksMu.Unlock()
	if cleanup != nil && !retain {
		cleanup.close()
	}
}

// UpdateURL updates the URL of a download in both the pool (in-memory) and the DB.
func (mgr *LifecycleManager) UpdateURL(id string, newURL string) error {
	unlock := mgr.lockDownload(id)
	defer unlock()
	if mgr.isRemoving(id) {
		return types.ErrRemoving
	}
	if store.IsMoving(id) {
		return types.ErrMoving
	}
	// Update in-memory state via pool (validates download state too)
	if mgr.pool != nil {
		if err := mgr.pool.UpdateURL(id, newURL); err != nil {
			return err
		}
	}
	return store.UpdateURL(id, newURL)
}
