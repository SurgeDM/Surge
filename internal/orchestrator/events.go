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
	renameArtifactNoReplace     = retryRenameNoReplace
	removeCompletedWorkingFile  = retryRemove
	renameCompletedFile         = retryRenameNoReplace
	fallbackRenameCompletedFile = os.Rename
	linkCompletedFile           = os.Link
	notify                      = utils.Notify
)

// advanceRemainingTasks keeps saved chunk boundaries aligned when pause
// recovery only knows aggregate downloaded bytes, not per-task progress.
func advanceRemainingTasks(tasks []types.Task, consumed int64) []types.Task {
	if consumed <= 0 || len(tasks) == 0 {
		return tasks
	}

	out := make([]types.Task, 0, len(tasks))
	left := consumed
	for _, task := range tasks {
		if left <= 0 {
			out = append(out, task)
			continue
		}
		if task.Length <= left {
			left -= task.Length
			continue
		}
		task.Offset += left
		task.Length -= left
		left = 0
		out = append(out, task)
	}
	return out
}

// isTaskBackedResumeSnapshot reports whether rec carries a valid remaining-task
// set for Downloaded authority on EventError and EventPaused merges. Empty or
// invalid Tasks are treated as taskless; Downloaded/Tasks accounting equality is
// not required (saveStateSnapshot uses max(VerifiedProgress, TotalSize-remaining)).
func isTaskBackedResumeSnapshot(rec types.DownloadRecord) bool {
	if len(rec.Tasks) == 0 || rec.TotalSize <= 0 {
		return false
	}
	for _, task := range rec.Tasks {
		if task.Offset < 0 || task.Length <= 0 {
			return false
		}
		// Overflow-safe end check: Offset+Length <= TotalSize without wrap.
		if task.Length > rec.TotalSize || task.Offset > rec.TotalSize-task.Length {
			return false
		}
	}
	return true
}

func promoteCompletedFile(src, finalPath string, renameFn func(string, string) error, allowBestEffortFallback bool) error {
	err := renameFn(src, finalPath)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		return err
	}

	linkErr := linkCompletedFile(src, finalPath)
	if linkErr == nil {
		// Linking publishes the file. Cleanup failure must not turn it back into
		// retryable working data; RunDownload also rejects retained published links.
		if rmErr := removeCompletedWorkingFile(src); rmErr != nil && !os.IsNotExist(rmErr) {
			utils.Debug("Lifecycle: Published file at %s; working-link cleanup failed: %v", finalPath, rmErr)
		}
		return nil
	}
	if isCrossDeviceErr(linkErr) {
		return linkErr
	}
	if !isLinkUnsupportedErr(linkErr) {
		return linkErr
	}
	if !allowBestEffortFallback {
		return linkErr
	}

	// Filesystems without either atomic primitive cannot fully close the
	// check-to-rename race. The legacy path keeps that race as narrow as possible
	// rather than publishing partial bytes through a streaming final-path copy.
	if _, lerr := os.Lstat(finalPath); lerr == nil {
		return os.ErrExist
	} else if !os.IsNotExist(lerr) {
		return lerr
	}
	return fallbackRenameCompletedFile(src, finalPath)
}

func finalizePromotedFile(surgePath, finalPath string, renameFn func(string, string) error, allowBestEffortFallback bool) error {
	err := promoteCompletedFile(surgePath, finalPath, renameFn, allowBestEffortFallback)
	if err == nil {
		return nil
	}

	// Idempotent completion only when promotion reported a missing source, the
	// working file is gone, and the final file is already present.
	if errors.Is(err, os.ErrNotExist) {
		if _, sErr := os.Lstat(surgePath); os.IsNotExist(sErr) {
			if info, fErr := os.Lstat(finalPath); fErr == nil && info.Mode().IsRegular() {
				return nil
			}
		}
	}
	return err
}

func finalizeCompletedFile(finalPath string) error {
	if finalPath == "" {
		return fmt.Errorf("missing destination path for completed download")
	}

	surgePath := finalPath + types.IncompleteSuffix
	return finalizePromotedFile(surgePath, finalPath, renameCompletedFile, true)
}

// StartEventWorker listens to engine events and handles database persistence
// and file cleanup, ensuring the core engine remains stateless.
func (mgr *LifecycleManager) StartEventWorker(ch <-chan types.DownloadEvent) {
	for msg := range ch {
		m := msg
		switch m.Type {
		case types.EventStarted:
			// Persist the started record immediately so crash recovery and later lifecycle
			// events have a stable destination record even before the first pause snapshot.
			entry := types.DownloadRecord{Artifact: m.Artifact,
				ID:           m.DownloadID,
				URL:          m.URL,
				URLHash:      store.URLHash(m.URL),
				DestPath:     m.DestPath,
				Filename:     m.Filename,
				Status:       "downloading",
				TotalSize:    m.Total,
				Downloaded:   0,
				RateLimit:    m.RateLimit,
				RateLimitSet: m.RateLimitSet,
				Workers:      m.Workers,
				MinChunkSize: m.MinChunkSize,
			}
			if existing, _ := store.GetDownload(m.DownloadID); existing != nil {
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

		case types.EventPaused:
			// Completion wins over a late pause acknowledgment, including the
			// fallback emitted for a download no longer tracked by the pool.
			if existing, _ := store.GetDownload(m.DownloadID); existing != nil && existing.Status == "completed" {
				break
			}
			if m.State == nil {
				existing, _ := store.GetDownload(m.DownloadID)
				if existing == nil {
					utils.Debug("Lifecycle: Skipping paused fallback for %s: no persisted entry yet", m.DownloadID)
					break
				}

				entry := *existing
				entry.Status = "paused"
				if m.Downloaded > 0 {
					entry.Downloaded = m.Downloaded
				}
				if err := store.AddToMasterList(entry); err != nil {
					utils.Debug("Lifecycle: Failed to persist paused fallback entry: %v", err)
				}

				if existing.URL != "" && existing.DestPath != "" {
					saved, err := store.LoadState(existing.URL, existing.DestPath)
					if err == nil && saved != nil {
						prevDownloaded := saved.Downloaded
						prevElapsed := saved.Elapsed

						if m.Downloaded > saved.Downloaded {
							delta := m.Downloaded - saved.Downloaded
							saved.Tasks = advanceRemainingTasks(saved.Tasks, delta)
							saved.Downloaded = m.Downloaded
						}
						if existing.TimeTaken > 0 {
							candidateElapsed := existing.TimeTaken * int64(time.Millisecond)
							if candidateElapsed > saved.Elapsed {
								saved.Elapsed = candidateElapsed
							}
						}
						if saved.Downloaded > prevDownloaded && saved.Elapsed <= prevElapsed {
							saved.Elapsed = prevElapsed + int64(time.Millisecond)
						}

						if err := store.SaveStateWithOptions(existing.URL, existing.DestPath, saved, store.SaveStateOptions{SkipFileHash: true}); err != nil {
							utils.Debug("Lifecycle: Failed to persist paused fallback state: %v", err)
						}
					}
				}
				break
			}

			// Sparse EventPaused.State must not clobber master metadata or blank the
			// resume key. Field authority is pause-specific (not EventError symmetry).
			stateSnapshot := m.State
			snapshot := *stateSnapshot
			destPath := stateSnapshot.DestPath
			url := stateSnapshot.URL

			existing, _ := store.GetDownload(m.DownloadID)
			if existing != nil {
				if destPath == "" {
					destPath = existing.DestPath
				}
				if url == "" {
					url = existing.URL
				}
				candidateElapsed := existing.TimeTaken * int64(time.Millisecond)
				if candidateElapsed > snapshot.Elapsed {
					snapshot.Elapsed = candidateElapsed
				}
				if snapshot.Downloaded > existing.Downloaded && snapshot.Elapsed <= candidateElapsed {
					snapshot.Elapsed = candidateElapsed + int64(time.Millisecond)
				}
			}
			if destPath == "" {
				destPath = m.DestPath
			}
			if url == "" {
				url = m.URL
			}

			if m.Filename != "" {
				snapshot.Filename = m.Filename
			}
			if m.Workers != 0 {
				snapshot.Workers = m.Workers
			}
			if m.MinChunkSize != 0 {
				snapshot.MinChunkSize = m.MinChunkSize
			}
			if existing != nil {
				if snapshot.Filename == "" {
					snapshot.Filename = existing.Filename
				}
				if snapshot.TotalSize == 0 {
					snapshot.TotalSize = existing.TotalSize
				}
				if snapshot.Workers == 0 {
					snapshot.Workers = existing.Workers
				}
				if snapshot.MinChunkSize == 0 {
					snapshot.MinChunkSize = existing.MinChunkSize
				}
			}

			// Downloaded: task-backed keeps snapshot exactly (incl. first-pause 0);
			// taskless/invalid with master uses max so sparse zeros cannot wipe progress.
			if !isTaskBackedResumeSnapshot(snapshot) && existing != nil {
				if existing.Downloaded > snapshot.Downloaded {
					snapshot.Downloaded = existing.Downloaded
				}
			}

			// RateLimit: event RateLimitSet=false is omission vs a still-set master
			// override (intentional clear already persisted RateLimitSet=false on master).
			rateLimit := m.RateLimit
			rateLimitSet := m.RateLimitSet
			if !m.RateLimitSet && existing != nil && existing.RateLimitSet {
				rateLimit = existing.RateLimit
				rateLimitSet = existing.RateLimitSet
			}
			snapshot.RateLimit = rateLimit
			snapshot.RateLimitSet = rateLimitSet

			// Materialize identity before SaveStateWithOptions — store writes
			// state.URL/DestPath/ID, not the function args.
			if m.DownloadID != "" {
				snapshot.ID = m.DownloadID
			}
			snapshot.URL = url
			snapshot.DestPath = destPath

			entryFilename := m.Filename
			if entryFilename == "" {
				entryFilename = snapshot.Filename
			}
			if entryFilename == "" && existing != nil {
				entryFilename = existing.Filename
			}

			entry := types.DownloadRecord{
				ID:           m.DownloadID,
				Status:       "paused",
				Downloaded:   snapshot.Downloaded,
				DestPath:     destPath,
				Filename:     entryFilename,
				TotalSize:    snapshot.TotalSize,
				TimeTaken:    snapshot.Elapsed / int64(time.Millisecond),
				RateLimit:    rateLimit,
				RateLimitSet: rateLimitSet,
				Workers:      snapshot.Workers,
				MinChunkSize: snapshot.MinChunkSize,
			}
			if existing != nil {
				entry.URL = existing.URL
				entry.URLHash = existing.URLHash
			} else {
				entry.URL = url
				entry.URLHash = store.URLHash(url)
			}
			if err := store.AddToMasterList(entry); err != nil {
				utils.Debug("Lifecycle: Failed to persist paused state: %v", err)
			}

			// Persist enough chunk metadata for resume, but only once we have the same
			// destPath/url pair used everywhere else as the state DB key.
			if destPath != "" && url != "" {
				// Keep pause persistence fast so lifecycle events don't back up and get dropped.
				if err := store.SaveStateWithOptions(url, destPath, &snapshot, store.SaveStateOptions{
					SkipFileHash: true,
				}); err != nil {
					utils.Debug("Lifecycle: Failed to save pause state: %v", err)
				}
			} else {
				utils.Debug("Lifecycle: Skipping SaveState for %s: destPath=%q host=%q", m.DownloadID, destPath, utils.URLHostForLog(url))
			}

		case types.EventComplete:
			result := mgr.finalizeDownload(m)
			if mgr.pool != nil {
				mgr.pool.FinishFinalization(m.DownloadID)
			}
			if result != nil && mgr.eventBus != nil {
				mgr.eventBus.publishLifecycleResult(*result)
			}

		case types.EventError:
			existing, _ := store.GetDownload(m.DownloadID)
			if existing != nil && m.Artifact != (types.ArtifactPolicy{}) {
				existing.Artifact = m.Artifact
			}

			if m.State != nil {
				// Pause-grade snapshot: persist detail state for breakpoint resume.
				stateSnapshot := m.State
				snapshot := *stateSnapshot
				destPath := stateSnapshot.DestPath
				url := stateSnapshot.URL
				if existing != nil {
					if destPath == "" {
						destPath = existing.DestPath
					}
					if url == "" {
						url = existing.URL
					}
					candidateElapsed := existing.TimeTaken * int64(time.Millisecond)
					if candidateElapsed > snapshot.Elapsed {
						snapshot.Elapsed = candidateElapsed
					}
					if snapshot.Downloaded > existing.Downloaded && snapshot.Elapsed <= candidateElapsed {
						snapshot.Elapsed = candidateElapsed + int64(time.Millisecond)
					}
				}
				if destPath == "" {
					destPath = m.DestPath
				}
				if url == "" {
					url = m.URL
				}

				// Filename: event wins over a poorer snapshot name, then existing.
				if m.Filename != "" {
					snapshot.Filename = m.Filename
				}
				if existing != nil {
					if snapshot.Filename == "" {
						snapshot.Filename = existing.Filename
					}
					if snapshot.TotalSize == 0 {
						snapshot.TotalSize = existing.TotalSize
					}
					if snapshot.Workers == 0 {
						snapshot.Workers = existing.Workers
					}
					if snapshot.MinChunkSize == 0 {
						snapshot.MinChunkSize = existing.MinChunkSize
					}
					if !snapshot.RateLimitSet && existing.RateLimitSet {
						snapshot.RateLimit = existing.RateLimit
						snapshot.RateLimitSet = existing.RateLimitSet
					}
				}

				// Resume-authority Downloaded: task-backed keeps snapshot exactly
				// (including 0 / values below master); taskless/invalid uses max.
				if !isTaskBackedResumeSnapshot(snapshot) && existing != nil {
					if existing.Downloaded > snapshot.Downloaded {
						snapshot.Downloaded = existing.Downloaded
					}
				}

				// Materialize identity into snapshot before SaveStateWithOptions —
				// the store writes state.URL/DestPath/ID, not the function args.
				if m.DownloadID != "" {
					snapshot.ID = m.DownloadID
				}
				snapshot.URL = url
				snapshot.DestPath = destPath

				entryFilename := m.Filename
				if entryFilename == "" {
					entryFilename = snapshot.Filename
				}
				if entryFilename == "" && existing != nil {
					entryFilename = existing.Filename
				}

				entry := types.DownloadRecord{Artifact: m.Artifact, ErrorCode: artifactErrorCode(m.Err),
					ID:           m.DownloadID,
					URL:          url,
					DestPath:     destPath,
					Filename:     entryFilename,
					Status:       "error",
					TotalSize:    snapshot.TotalSize,
					Downloaded:   snapshot.Downloaded,
					Workers:      snapshot.Workers,
					MinChunkSize: snapshot.MinChunkSize,
					RateLimit:    snapshot.RateLimit,
					RateLimitSet: snapshot.RateLimitSet,
					TimeTaken:    snapshot.Elapsed / int64(time.Millisecond),
				}
				if m.Err != nil {
					entry.Error = m.Err.Error()
				}
				if existing != nil {
					entry.URLHash = existing.URLHash
					entry.Mirrors = append([]string(nil), existing.Mirrors...)
				} else {
					entry.URLHash = store.URLHash(url)
				}
				if err := store.AddToMasterList(entry); err != nil {
					utils.Debug("Lifecycle: Failed to persist error state: %v", err)
				}
				if destPath != "" && url != "" {
					if err := store.SaveStateWithOptions(url, destPath, &snapshot, store.SaveStateOptions{
						SkipFileHash: true,
					}); err != nil {
						utils.Debug("Lifecycle: Failed to persist error detail state: %v", err)
					}
				} else {
					utils.Debug("Lifecycle: Skipping SaveState on error for %s: destPath=%q host=%q", m.DownloadID, destPath, utils.URLHostForLog(url))
				}
			} else {
				if existing == nil {
					existing = &types.DownloadRecord{ID: m.DownloadID}
				}
				existing.Status = "error"
				existing.Downloaded = max(existing.Downloaded, m.Downloaded)
				existing.ErrorCode = artifactErrorCode(m.Err)
				if m.Err != nil {
					existing.Error = m.Err.Error()
				}
				if m.Filename != "" {
					existing.Filename = m.Filename
				}
				if m.DestPath != "" {
					existing.DestPath = m.DestPath
				}
				if m.URL != "" {
					existing.URL = m.URL
					existing.URLHash = store.URLHash(m.URL)
				}
				if err := store.AddToMasterList(*existing); err != nil {
					utils.Debug("Lifecycle: Failed to persist error state: %v", err)
				}
			}
			if settings := mgr.GetSettings(); settings != nil && config.Resolve[bool](settings.General.DownloadCompleteNotification) {
				filename := m.Filename
				if filename == "" && existing != nil {
					filename = existing.Filename
				}
				if filename == "" {
					filename = m.DownloadID
				}

				msg := "Download failed"
				if m.Err != nil {
					msg = m.Err.Error()
				}

				notify(fmt.Sprintf("Download failed: %s", filename), msg)
			}

		case types.EventRemoved:
			// Remove resume metadata before touching files so a deleted download does not
			// come back during startup recovery. DeleteState atomically removes both the
			// detail gob and the master list entry, so no separate RemoveFromMasterList call
			// is needed.
			if err := store.DeleteState(m.DownloadID); err != nil {
				utils.Debug("Lifecycle: Failed to delete state: %v", err)
			}

			// Only incomplete working files should be removed here; completed files have
			// already been promoted to their final name by the completion path.
			if m.DestPath != "" && !m.Completed {
				if err := RemoveIncompleteFile(m.DestPath); err != nil {
					utils.Debug("Lifecycle: Failed to remove incomplete file: %v", err)
				}
			}

		case types.EventQueued:
			// enqueueResolved already persisted this record synchronously (status="queued")
			// before pool.Add, so the entry normally exists by the time we arrive here.
			// Only write if absent to avoid regressing an already-advanced status
			// (e.g. "downloading") when EventStarted races ahead of this event.
			if existing, _ := store.GetDownload(m.DownloadID); existing == nil {
				if err := store.AddToMasterList(types.DownloadRecord{
					ID:           m.DownloadID,
					URL:          m.URL,
					URLHash:      store.URLHash(m.URL),
					DestPath:     m.DestPath,
					Filename:     m.Filename,
					Mirrors:      append([]string(nil), m.Mirrors...),
					Status:       "queued",
					RateLimit:    m.RateLimit,
					RateLimitSet: m.RateLimitSet,
					Workers:      m.Workers,
					MinChunkSize: m.MinChunkSize,
				}); err != nil {
					utils.Debug("Lifecycle: Failed to persist queued download: %v", err)
				}
			}

		case types.EventResumed, types.EventRequest, types.EventBatchRequest, types.EventSystem:
			// These events require no persistence in the lifecycle worker.

		case types.EventBatchProgress, types.EventProgress:
			// Progress ticks are intentionally transient; persisting them would add
			// file I/O churn without improving resume or history recovery.
		}
	}
}

func (mgr *LifecycleManager) finalizeDownload(m types.DownloadEvent) *types.DownloadEvent {
	if existing, _ := store.GetDownload(m.DownloadID); existing != nil && existing.Status == "completed" {
		return nil
	}
	var avgSpeed float64
	if m.Elapsed.Seconds() > 0 {
		avgSpeed = float64(m.Total) / m.Elapsed.Seconds()
	}

	destPath := ""
	// DownloadCompleteMsg does not carry destPath, so we recover the stable final
	// location from the DB entry written earlier on this same serialized event stream.
	existing, _ := store.GetDownload(m.DownloadID)
	var url, urlHash string
	filename := m.Filename
	if existing != nil {
		destPath = existing.DestPath
		url = existing.URL
		urlHash = existing.URLHash
		if filename == "" {
			filename = existing.Filename
		}
	}

	policy := m.Artifact
	if existing != nil && existing.Artifact != (types.ArtifactPolicy{}) {
		policy.OnExists = existing.Artifact.OnExists
		policy.ExpectedSHA256 = existing.Artifact.ExpectedSHA256
	}
	// Completion only becomes durable once the working file is promoted, so a
	// finalization failure must stay retryable instead of being recorded as done.
	if err := finalizeArtifact(destPath, policy); err != nil {
		utils.Debug("Lifecycle: Failed to finalize completed file at %s: %v", destPath, err)
		errEntry := types.DownloadRecord{Artifact: policy, ErrorCode: artifactErrorCode(err),
			ID:           m.DownloadID,
			URL:          url,
			URLHash:      urlHash,
			DestPath:     destPath,
			Filename:     filename,
			Error:        err.Error(),
			Status:       "error",
			TotalSize:    m.Total,
			Downloaded:   m.Total,
			TimeTaken:    m.Elapsed.Milliseconds(),
			AvgSpeed:     avgSpeed,
			RateLimit:    m.RateLimit,
			RateLimitSet: m.RateLimitSet,
		}
		if existing != nil {
			errEntry.Workers = existing.Workers
			errEntry.MinChunkSize = existing.MinChunkSize
		}
		if err := store.AddToMasterList(errEntry); err != nil {
			utils.Debug("Lifecycle: Failed to persist finalization error state: %v", err)
		}
		if filename == "" {
			filename = m.DownloadID
		}
		if settings := mgr.GetSettings(); settings != nil && config.Resolve[bool](settings.General.DownloadCompleteNotification) {
			notify(fmt.Sprintf("Download failed: %s", filename), err.Error())
		}
		return &types.DownloadEvent{
			Type: types.EventError, DownloadID: m.DownloadID, Filename: filename,
			DestPath: destPath, Downloaded: m.Total, Err: err,
		}
	}

	entry := types.DownloadRecord{Artifact: policy,
		ID:           m.DownloadID,
		URL:          url,
		URLHash:      urlHash,
		DestPath:     destPath,
		Filename:     filename,
		Status:       "completed",
		TotalSize:    m.Total,
		Downloaded:   m.Total,
		CompletedAt:  time.Now().Unix(),
		TimeTaken:    m.Elapsed.Milliseconds(),
		AvgSpeed:     avgSpeed,
		RateLimit:    m.RateLimit,
		RateLimitSet: m.RateLimitSet,
	}
	if existing != nil {
		entry.Workers = existing.Workers
		entry.MinChunkSize = existing.MinChunkSize
	}
	completionErr := store.AddToMasterList(entry, func(moving bool) {
		if mgr.eventBus != nil {
			mgr.eventBus.publishLifecycleResult(types.DownloadEvent{Type: types.EventSystem, DownloadID: entry.ID, Moving: &moving})
		}
	})
	if completionErr != nil {
		utils.Debug("Lifecycle: Failed to persist completed download: %v", completionErr)
	}

	saved, readErr := store.GetDownload(m.DownloadID)
	if readErr != nil || saved == nil || saved.Status != "completed" {
		err := completionErr
		if err == nil {
			err = fmt.Errorf("could not read committed completion: %v", readErr)
		}
		return &types.DownloadEvent{
			Type: types.EventError, DownloadID: m.DownloadID, Filename: filename,
			DestPath: destPath, Downloaded: m.Total, Err: err,
		}
	}
	if saved.CategoryOverride != nil && mgr.eventBus != nil {
		event := types.DownloadEvent{Type: types.EventSystem, DownloadID: m.DownloadID, CategoryOverride: saved.CategoryOverride, DestPath: saved.DestPath}
		if saved.CategoryMoveError != "" {
			event.Message = "Category move failed; file kept at original location: " + saved.CategoryMoveError
		} else if completionErr != nil {
			event.Message = completionErr.Error()
		}
		mgr.eventBus.publishLifecycleResult(event)
	}
	var cleanupErr *store.CategoryMoveCleanupError
	if (completionErr == nil || errors.As(completionErr, &cleanupErr)) &&
		saved.PendingCategoryMove == "" && saved.CategoryMoveError == "" {
		mgr.startPostDownload(postDownloadCommand(mgr.GetSettings(), saved), saved.DestPath, saved.ID)
	}
	if err := store.DeleteTasks(m.DownloadID); err != nil {
		utils.Debug("Lifecycle: Failed to delete completed tasks: %v", err)
	}
	if settings := mgr.GetSettings(); settings != nil && config.Resolve[bool](settings.General.DownloadCompleteNotification) {
		if filename == "" {
			filename = m.Filename
		}
		if filename == "" {
			filename = m.DownloadID
		}

		title := fmt.Sprintf("Download Complete: %s", filename)

		if m.Elapsed.Seconds() <= 0 {
			notify(title, "Download complete!")
		} else {
			notify(title, fmt.Sprintf("Download complete in %s (%.2f MiB/s)", m.Elapsed.Truncate(time.Second), avgSpeed/float64(utils.MiB)))
		}
	}
	m.Filename, m.DestPath = saved.Filename, saved.DestPath
	return &m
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
	if policy.OnExists == "" && policy.ExpectedSHA256 == "" {
		return finalizeCompletedFile(path)
	}
	if path == "" {
		return fmt.Errorf("missing artifact path")
	}
	return promoteCompletedFile(path+types.IncompleteSuffix, path, renameArtifactNoReplace, false)
}
