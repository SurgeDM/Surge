package orchestrator

import (
	"fmt"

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
			persistRemoval(event)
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

func persistRemoval(event types.DownloadEvent) {
	// Remove resume metadata before touching files so a deleted download does not
	// come back during startup recovery. DeleteState atomically removes both the
	// detail gob and the master list entry, so no separate RemoveFromMasterList call
	// is needed.
	if err := store.DeleteState(event.DownloadID); err != nil {
		utils.Debug("Lifecycle: Failed to delete state: %v", err)
	}

	// Only incomplete working files should be removed here; completed files have
	// already been promoted to their final name by the completion path.
	if event.DestPath != "" && !event.Completed {
		if err := RemoveIncompleteFile(event.DestPath); err != nil {
			utils.Debug("Lifecycle: Failed to remove incomplete file: %v", err)
		}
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
