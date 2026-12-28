package orchestrator

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// StartEventWorker persists lifecycle events in the order they arrive.
func (mgr *LifecycleManager) StartEventWorker(ch <-chan types.DownloadEvent) {
	for event := range ch {
		switch event.Type {
		case types.EventStarted:
			persistStarted(event)
		case types.EventPaused:
			persistPaused(event)
		case types.EventComplete:
			mgr.handleComplete(event)
		case types.EventError:
			mgr.handleError(event)
		case types.EventRemoved:
			mgr.handleRemoval(event, func(result types.DownloadEvent) {
				if mgr.eventBus != nil {
					mgr.eventBus.publishLifecycleResult(result)
				}
			})
		case types.EventQueued:
			persistQueued(event)
		}
	}
}

func persistStarted(event types.DownloadEvent) {
	// Persist the started record immediately so crash recovery and later lifecycle
	// events have a stable destination record even before the first pause snapshot.
	entry := types.DownloadRecord{Artifact: event.Artifact,
		ID:           event.DownloadID,
		URL:          event.URL,
		URLHash:      store.URLHash(event.URL),
		DestPath:     event.DestPath,
		Filename:     event.Filename,
		Status:       "downloading",
		TotalSize:    event.Total,
		Downloaded:   0,
		RateLimit:    event.RateLimit,
		RateLimitSet: event.RateLimitSet,
		Workers:      event.Workers,
		MinChunkSize: event.MinChunkSize,
	}
	if existing, _ := store.GetDownload(event.DownloadID); existing != nil {
		entry.Mirrors = append([]string(nil), existing.Mirrors...)
		if existing.Downloaded > 0 {
			entry.Downloaded = existing.Downloaded
		}
		if existing.TimeTaken > 0 {
			entry.TimeTaken = existing.TimeTaken
		}
	}
	if err := store.AddToMasterList(entry); err != nil {
		utils.Debug("Lifecycle: Failed to save initial download state: %v", err)
	}
}

func (mgr *LifecycleManager) handleComplete(event types.DownloadEvent) {
	result := mgr.finalizeDownload(event)
	if mgr.pool != nil {
		mgr.pool.FinishFinalization(event.DownloadID)
	}
	if result != nil && mgr.eventBus != nil {
		mgr.eventBus.publishLifecycleResult(*result)
	}
}

func (mgr *LifecycleManager) handleError(event types.DownloadEvent) {
	existing, _ := store.GetDownload(event.DownloadID)
	if existing != nil && event.Artifact != (types.ArtifactPolicy{}) {
		existing.Artifact = event.Artifact
	}

	if event.State != nil {
		persistErrorSnapshot(event, existing)
	} else {
		persistErrorWithoutSnapshot(event, existing)
	}

	if settings := mgr.GetSettings(); config.Resolve[bool](settings.General.DownloadCompleteNotification) {
		filename := event.Filename
		if filename == "" && existing != nil {
			filename = existing.Filename
		}
		if filename == "" {
			filename = event.DownloadID
		}

		msg := "Download failed"
		if event.Err != nil {
			msg = event.Err.Error()
		}

		notify(fmt.Sprintf("Download failed: %s", filename), msg)
	}
}

func (mgr *LifecycleManager) handleRemoval(event types.DownloadEvent, publish func(types.DownloadEvent)) {
	cleanup, err := persistRemoval(event)
	if err != nil {
		// An observer can retry as soon as it receives the failure.
		mgr.finishRemoval(event.DownloadID, cleanup, err)
		utils.Debug("Lifecycle: Failed to remove download %s: %v", event.DownloadID, err)
		publish(types.DownloadEvent{
			Type: types.EventSystem, DownloadID: event.DownloadID,
			Message: err.Error(), Err: err, ResyncRequired: true,
		})
		return
	}
	// Publish the old job's removal before allowing its ID to be reused.
	defer mgr.finishRemoval(event.DownloadID, nil, nil)
	publish(event)
}

type workingFileIdentity interface {
	Stat() (os.FileInfo, error)
	Close() error
}

type removalCleanup struct {
	filename string
	destPath string

	mu   sync.Mutex // protects the handle during retries and shutdown
	file workingFileIdentity
}

func persistRemoval(event types.DownloadEvent) (*removalCleanup, error) {
	var cleanup *removalCleanup
	if event.DestPath != "" && !event.Completed {
		var err error
		cleanup, err = openRemovalCleanup(event)
		if err != nil {
			return nil, err
		}
	}
	// Retain the working file if deleting its resume metadata fails.
	if err := store.DeleteState(event.DownloadID); err != nil {
		if cleanup != nil {
			cleanup.close()
		}
		return nil, fmt.Errorf("delete download state: %w", err)
	}
	if cleanup != nil {
		if err := cleanup.remove(retryFileRemoval); err != nil {
			return cleanup, err
		}
		cleanup.close()
	}
	return nil, nil
}

func openRemovalCleanup(event types.DownloadEvent) (*removalCleanup, error) {
	path := event.DestPath + types.IncompleteSuffix
	file, err := openWorkingFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open incomplete file for removal: %w", err)
	}
	// Keep the handle open so an unlinked file's identity cannot be recycled.
	return &removalCleanup{filename: event.Filename, destPath: event.DestPath, file: file}, nil
}

func (cleanup *removalCleanup) remove(retry func(string, func(string) error) error) error {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	if cleanup.file == nil {
		return context.Canceled
	}
	path := cleanup.destPath + types.IncompleteSuffix
	if err := retry(path, func(path string) error {
		current, err := fileIdentity(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		original, err := cleanup.file.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(original, current) {
			return nil
		}
		err = os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}); err != nil {
		return fmt.Errorf("remove incomplete file: %w", err)
	}
	return nil
}

func (cleanup *removalCleanup) close() {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	if cleanup.file != nil {
		if err := cleanup.file.Close(); err != nil {
			utils.Debug("Lifecycle: failed to release cleanup identity for %s: %v", cleanup.destPath, err)
		}
		cleanup.file = nil
	}
}

func persistQueued(event types.DownloadEvent) {
	// Admission persists queued state before publishing. Keep the fallback
	// for other producers without replacing an existing record.
	if existing, _ := store.GetDownload(event.DownloadID); existing == nil {
		if err := store.AddToMasterList(types.DownloadRecord{
			ID:           event.DownloadID,
			URL:          event.URL,
			URLHash:      store.URLHash(event.URL),
			DestPath:     event.DestPath,
			Filename:     event.Filename,
			Mirrors:      append([]string(nil), event.Mirrors...),
			Status:       "queued",
			RateLimit:    event.RateLimit,
			RateLimitSet: event.RateLimitSet,
			Workers:      event.Workers,
			MinChunkSize: event.MinChunkSize,
		}); err != nil {
			utils.Debug("Lifecycle: Failed to persist queued download: %v", err)
		}
	}
}
