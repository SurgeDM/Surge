package orchestrator

import (
	"cmp"
	"fmt"
	"path/filepath"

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

type removalAttempt struct {
	done  chan struct{}
	err   error
	purge bool
}

type removalState struct {
	attempt *removalAttempt
	cleanup *removalCleanup
	err     error
}

func (state removalState) failureStatus(id string) (types.DownloadStatus, bool) {
	if state.cleanup == nil || state.err == nil {
		return types.DownloadStatus{}, false
	}
	phase := types.PhaseRemovalCleanup
	if state.cleanup.event.PurgeArtifact {
		phase = types.PhasePurgeCleanup
	}
	return types.DownloadStatus{
		ID: id, Filename: state.cleanup.event.Filename, DestPath: state.cleanup.event.DestPath,
		Status: "error", Phase: phase, Error: state.err.Error(),
	}, true
}

// RemovalFailure describes the most recent failure of a retryable removal.
func (mgr *LifecycleManager) RemovalFailure(id string) (types.DownloadStatus, bool) {
	state, _ := mgr.pendingRemoval(id)
	return state.failureStatus(id)
}

// RemovalFailures returns the cleanup failures that can still be retried.
func (mgr *LifecycleManager) RemovalFailures() map[string]types.DownloadStatus {
	mgr.downloadLocksMu.Lock()
	defer mgr.downloadLocksMu.Unlock()
	if len(mgr.removals) == 0 {
		return nil
	}
	failures := make(map[string]types.DownloadStatus)
	for id, state := range mgr.removals {
		if status, ok := state.failureStatus(id); ok {
			failures[id] = status
		}
	}
	return failures
}

// Cancel stops the transfer and requests removal of its persisted state.
func (mgr *LifecycleManager) Cancel(id string) error {
	_, err := mgr.requestRemoval(id, false)
	return err
}

// CancelAndWait reports the result of removal after the lifecycle worker applies it.
func (mgr *LifecycleManager) CancelAndWait(id string) error {
	return mgr.removeAndWait(id, false)
}

// PurgeAndWait also removes an artifact that the store recorded as completed.
func (mgr *LifecycleManager) PurgeAndWait(id string) error {
	return mgr.removeAndWait(id, true)
}

func (mgr *LifecycleManager) removeAndWait(id string, purge bool) error {
	attempt, err := mgr.requestRemoval(id, purge)
	if err != nil || attempt == nil {
		return err
	}
	select {
	case <-attempt.done:
		return attempt.err
	case <-mgr.eventBus.ctx.Done():
		return mgr.eventBus.ctx.Err()
	case <-mgr.shutdownCtx.Done():
		return mgr.shutdownCtx.Err()
	}
}

func (mgr *LifecycleManager) requestRemoval(id string, purge bool) (*removalAttempt, error) {
	unlock := mgr.lockDownload(id)
	defer unlock()
	if err := mgr.shutdownCtx.Err(); err != nil {
		return nil, err
	}
	if pending, ok := mgr.pendingRemoval(id); ok {
		if pending.attempt != nil {
			if pending.attempt.purge != purge {
				return nil, types.ErrRemoving
			}
			return pending.attempt, nil
		}
		cleanup := pending.cleanup
		if cleanup.event.PurgeArtifact && !purge {
			return nil, fmt.Errorf("%w: retry purge to finish removing the file", types.ErrRemoving)
		}
		if cleanup.metadataDeleted {
			if err := cleanup.remove(retryFileRemoval); err != nil {
				mgr.finishRemoval(id, cleanup, err)
				return nil, err
			}
			if mgr.eventBus != nil {
				mgr.eventBus.publishLifecycleResult(cleanup.event)
			}
			mgr.finishRemoval(id, nil, nil)
			return nil, nil
		}
		// The master record still exists. Release any anchors left by the
		// aborted attempt, then start again against the current record.
		if err := cleanup.release(); err != nil {
			mgr.finishRemoval(id, cleanup, err)
			return nil, err
		}
		mgr.finishRemoval(id, nil, nil)
	}
	if store.IsMoving(id) {
		return nil, types.ErrMoving
	}

	var result types.CancelResult
	if mgr.pool != nil {
		result = mgr.pool.Cancel(id)
	}
	entry, err := store.GetDownload(id)
	if err != nil {
		return nil, err
	}
	if !result.Found && entry == nil {
		return nil, nil
	}
	if entry != nil {
		result.Filename = cmp.Or(result.Filename, entry.Filename)
		result.DestPath = cmp.Or(result.DestPath, entry.DestPath)
		result.Completed = result.Completed || entry.Status == "completed"
	}
	purgeArtifact := purge && entry != nil && entry.Status == "completed"
	if purgeArtifact {
		result.DestPath = filepath.Clean(entry.DestPath)
		if result.DestPath == "." {
			result.DestPath = ""
		}
	}
	event := types.DownloadEvent{
		Type:          types.EventRemoved,
		DownloadID:    id,
		Filename:      result.Filename,
		DestPath:      result.DestPath,
		Completed:     result.Completed,
		PurgeArtifact: purgeArtifact,
	}
	if mgr.eventBus == nil {
		cleanup, err := persistRemoval(event)
		mgr.finishRemoval(id, cleanup, err)
		return nil, err
	}

	attempt := &removalAttempt{done: make(chan struct{}), purge: purge}
	mgr.downloadLocksMu.Lock()
	mgr.removals[id] = removalState{attempt: attempt}
	mgr.downloadLocksMu.Unlock()
	if err := mgr.eventBus.Publish(event); err != nil {
		mgr.finishRemoval(id, nil, err)
		return nil, fmt.Errorf("queue download removal: %w", err)
	}
	return attempt, nil
}

func (mgr *LifecycleManager) isRemoving(id string) bool {
	_, pending := mgr.pendingRemoval(id)
	return pending
}

func (mgr *LifecycleManager) pendingRemoval(id string) (removalState, bool) {
	mgr.downloadLocksMu.Lock()
	defer mgr.downloadLocksMu.Unlock()
	state, pending := mgr.removals[id]
	return state, pending
}

func (mgr *LifecycleManager) finishRemoval(id string, cleanup *removalCleanup, err error) {
	// The worker settles the request without acquiring a command's per-ID lock.
	mgr.downloadLocksMu.Lock()
	attempt := mgr.removals[id].attempt
	mgr.removalVersion.Add(1)
	retain := cleanup != nil && mgr.shutdownCtx.Err() == nil
	if retain {
		mgr.removals[id] = removalState{cleanup: cleanup, err: err}
	} else {
		delete(mgr.removals, id)
	}
	if attempt != nil {
		attempt.err = err
		close(attempt.done)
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
