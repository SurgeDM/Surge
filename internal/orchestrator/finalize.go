package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

var (
	renameArtifactNoReplace    = utils.RenameNoReplace
	removeCompletedWorkingFile = retryRemove
	notify                     = utils.Notify
)

func (mgr *LifecycleManager) finalizeDownload(event types.DownloadEvent) *types.DownloadEvent {
	if existing, _ := store.GetDownload(event.DownloadID); existing != nil && existing.Status == "completed" {
		return nil
	}
	var avgSpeed float64
	if event.Elapsed.Seconds() > 0 {
		avgSpeed = float64(event.Total) / event.Elapsed.Seconds()
	}

	destPath := ""
	// Recover the final destination from the record persisted before completion.
	existing, _ := store.GetDownload(event.DownloadID)
	var url, urlHash string
	filename := event.Filename
	if existing != nil {
		destPath = existing.DestPath
		url = existing.URL
		urlHash = existing.URLHash
		if filename == "" {
			filename = existing.Filename
		}
	}

	policy := event.Artifact
	if existing != nil && existing.Artifact != (types.ArtifactPolicy{}) {
		policy.OnExists = existing.Artifact.OnExists
		policy.ExpectedSHA256 = existing.Artifact.ExpectedSHA256
	}
	entry := types.DownloadRecord{Artifact: policy,
		ID:           event.DownloadID,
		URL:          url,
		URLHash:      urlHash,
		DestPath:     destPath,
		Filename:     filename,
		TotalSize:    event.Total,
		Downloaded:   event.Total,
		TimeTaken:    event.Elapsed.Milliseconds(),
		AvgSpeed:     avgSpeed,
		RateLimit:    event.RateLimit,
		RateLimitSet: event.RateLimitSet,
	}
	if existing != nil {
		entry.Workers = existing.Workers
		entry.MinChunkSize = existing.MinChunkSize
	}

	// Completion only becomes durable once the working file is promoted, so a
	// finalization failure must stay retryable instead of being recorded as done.
	if err := finalizeArtifact(destPath, policy); err != nil {
		utils.Debug("Lifecycle: Failed to finalize completed file at %s: %v", destPath, err)
		entry.Status = "error"
		entry.Error = err.Error()
		entry.ErrorCode = artifactErrorCode(err)
		if err := store.AddToMasterList(entry); err != nil {
			utils.Debug("Lifecycle: Failed to persist finalization error state: %v", err)
		}
		if filename == "" {
			filename = event.DownloadID
		}
		if settings := mgr.GetSettings(); config.Resolve[bool](settings.General.DownloadCompleteNotification) {
			notify(fmt.Sprintf("Download failed: %s", filename), err.Error())
		}
		return &types.DownloadEvent{
			Type: types.EventError, DownloadID: event.DownloadID, Filename: filename,
			DestPath: destPath, Downloaded: event.Total, Err: err,
		}
	}

	entry.Status = "completed"
	entry.CompletedAt = time.Now().Unix()
	completionErr := store.AddToMasterList(entry, func(moving bool) {
		if mgr.eventBus != nil {
			mgr.eventBus.publishLifecycleResult(types.DownloadEvent{Type: types.EventSystem, DownloadID: entry.ID, Moving: &moving})
		}
	})
	if completionErr != nil {
		utils.Debug("Lifecycle: Failed to persist completed download: %v", completionErr)
	}

	saved, readErr := store.GetDownload(event.DownloadID)
	if readErr != nil || saved == nil || saved.Status != "completed" {
		err := completionErr
		if err == nil {
			err = fmt.Errorf("could not read committed completion: %v", readErr)
		}
		return &types.DownloadEvent{
			Type: types.EventError, DownloadID: event.DownloadID, Filename: filename,
			DestPath: destPath, Downloaded: event.Total, Err: err,
		}
	}
	if saved.CategoryOverride != nil && mgr.eventBus != nil {
		categoryEvent := types.DownloadEvent{Type: types.EventSystem, DownloadID: event.DownloadID, CategoryOverride: saved.CategoryOverride, DestPath: saved.DestPath}
		if saved.CategoryMoveError != "" {
			categoryEvent.Message = "Category move failed; file kept at original location: " + saved.CategoryMoveError
		} else if completionErr != nil {
			categoryEvent.Message = completionErr.Error()
		}
		mgr.eventBus.publishLifecycleResult(categoryEvent)
	}
	var cleanupErr *store.CategoryMoveCleanupError
	if (completionErr == nil || errors.As(completionErr, &cleanupErr)) &&
		saved.PendingCategoryMove == "" && saved.CategoryMoveError == "" {
		mgr.startPostDownload(postDownloadCommand(mgr.GetSettings(), saved), saved.DestPath, saved.ID)
	}
	if err := store.DeleteTasks(event.DownloadID); err != nil {
		utils.Debug("Lifecycle: Failed to delete completed tasks: %v", err)
	}
	if settings := mgr.GetSettings(); config.Resolve[bool](settings.General.DownloadCompleteNotification) {
		if filename == "" {
			filename = event.DownloadID
		}

		title := fmt.Sprintf("Download Complete: %s", filename)

		if event.Elapsed.Seconds() <= 0 {
			notify(title, "Download complete!")
		} else {
			notify(title, fmt.Sprintf("Download complete in %s (%.2f MiB/s)", event.Elapsed.Truncate(time.Second), avgSpeed/float64(utils.MiB)))
		}
	}
	event.Filename, event.DestPath = saved.Filename, saved.DestPath
	return &event
}

func artifactErrorCode(err error) string {
	if errors.Is(err, types.ErrIntegrityMismatch) {
		return "integrity_mismatch"
	}
	if errors.Is(err, types.ErrDestinationExists) || errors.Is(err, os.ErrExist) {
		return "destination_exists"
	}
	return ""
}

func finalizeArtifact(path string, policy types.ArtifactPolicy) error {
	if policy.ExpectedSHA256 != "" && (policy.Verification != "verified" || policy.SHA256 != policy.ExpectedSHA256) {
		return types.ErrIntegrityMismatch
	}
	if path == "" {
		return fmt.Errorf("missing artifact path")
	}
	if err := renameArtifactNoReplace(path+types.IncompleteSuffix, path); !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	if err := os.Link(path+types.IncompleteSuffix, path); err != nil {
		return err
	}
	// Linking publishes the artifact. Cleanup failure must not turn it back into
	// retryable working data; RunDownload also rejects retained published links.
	if err := removeCompletedWorkingFile(path + types.IncompleteSuffix); err != nil && !os.IsNotExist(err) {
		utils.Debug("Lifecycle: Published artifact at %s; working-link cleanup failed: %v", path, err)
	}
	return nil
}
