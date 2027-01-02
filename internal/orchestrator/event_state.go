package orchestrator

import (
	"cmp"
	"time"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

func persistPaused(event types.DownloadEvent) {
	// Completion wins over a late pause acknowledgment, including the
	// fallback emitted for a download no longer tracked by the pool.
	existing, _ := store.GetDownload(event.DownloadID)
	if existing != nil && existing.Status == "completed" {
		return
	}
	if event.State == nil {
		persistPausedWithoutSnapshot(event, existing)
		return
	}

	snapshot := mergeResumeSnapshot(event, existing)
	snapshot.RateLimit = event.RateLimit
	snapshot.RateLimitSet = event.RateLimitSet
	// A still-set master override makes RateLimitSet=false on the pause event
	// an omission. An intentional clear has already updated the master record.
	if !event.RateLimitSet && existing != nil && existing.RateLimitSet {
		snapshot.RateLimit = existing.RateLimit
		snapshot.RateLimitSet = true
	}

	entry := types.DownloadRecord{
		ID:           event.DownloadID,
		Status:       "paused",
		Downloaded:   snapshot.Downloaded,
		DestPath:     snapshot.DestPath,
		Filename:     snapshot.Filename,
		TotalSize:    snapshot.TotalSize,
		TimeTaken:    snapshot.Elapsed / int64(time.Millisecond),
		RateLimit:    snapshot.RateLimit,
		RateLimitSet: snapshot.RateLimitSet,
		Workers:      snapshot.Workers,
		MinChunkSize: snapshot.MinChunkSize,
	}
	if existing != nil {
		entry.URL = existing.URL
		entry.URLHash = existing.URLHash
	} else {
		entry.URL = snapshot.URL
		entry.URLHash = store.URLHash(snapshot.URL)
	}
	if err := store.AddToMasterList(entry); err != nil {
		utils.Debug("Lifecycle: Failed to persist paused state: %v", err)
	}

	if snapshot.DestPath == "" || snapshot.URL == "" {
		utils.Debug("Lifecycle: Skipping SaveState for %s: destPath=%q host=%q", event.DownloadID, snapshot.DestPath, utils.URLHostForLog(snapshot.URL))
		return
	}
	if err := store.SaveStateWithOptions(snapshot.URL, snapshot.DestPath, &snapshot, store.SaveStateOptions{SkipFileHash: true}); err != nil {
		utils.Debug("Lifecycle: Failed to save pause state: %v", err)
	}
}

func persistPausedWithoutSnapshot(event types.DownloadEvent, existing *types.DownloadRecord) {
	if existing == nil {
		utils.Debug("Lifecycle: Skipping paused fallback for %s: no persisted entry yet", event.DownloadID)
		return
	}

	entry := *existing
	entry.Status = "paused"
	if event.Downloaded > 0 {
		entry.Downloaded = event.Downloaded
	}
	if err := store.AddToMasterList(entry); err != nil {
		utils.Debug("Lifecycle: Failed to persist paused fallback entry: %v", err)
	}

	if existing.URL == "" || existing.DestPath == "" {
		return
	}
	saved, err := store.LoadStateByID(event.DownloadID)
	if err != nil || saved == nil {
		return
	}
	// A periodic checkpoint contains out-of-order writes. A scalar byte
	// count cannot identify which gap the workers filled after that sync.
	if saved.Status == "downloading" || saved.Status == "verifying" {
		return
	}
	prevDownloaded := saved.Downloaded
	prevElapsed := saved.Elapsed

	if event.Downloaded > saved.Downloaded {
		delta := event.Downloaded - saved.Downloaded
		saved.Tasks = advanceRemainingTasks(saved.Tasks, delta)
		saved.Downloaded = event.Downloaded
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

func persistErrorSnapshot(event types.DownloadEvent, existing *types.DownloadRecord) {
	snapshot := mergeResumeSnapshot(event, existing)
	if existing != nil && !snapshot.RateLimitSet && existing.RateLimitSet {
		snapshot.RateLimit = existing.RateLimit
		snapshot.RateLimitSet = true
	}

	entry := types.DownloadRecord{Artifact: event.Artifact, ErrorCode: artifactErrorCode(event.Err),
		ID:           event.DownloadID,
		URL:          snapshot.URL,
		DestPath:     snapshot.DestPath,
		Filename:     snapshot.Filename,
		Status:       "error",
		TotalSize:    snapshot.TotalSize,
		Downloaded:   snapshot.Downloaded,
		Workers:      snapshot.Workers,
		MinChunkSize: snapshot.MinChunkSize,
		RateLimit:    snapshot.RateLimit,
		RateLimitSet: snapshot.RateLimitSet,
		TimeTaken:    snapshot.Elapsed / int64(time.Millisecond),
	}
	if event.Err != nil {
		entry.Error = event.Err.Error()
	}
	if existing != nil {
		entry.URLHash = existing.URLHash
		entry.Mirrors = append([]string(nil), existing.Mirrors...)
	} else {
		entry.URLHash = store.URLHash(snapshot.URL)
	}
	if err := store.AddToMasterList(entry); err != nil {
		utils.Debug("Lifecycle: Failed to persist error state: %v", err)
	}
	if snapshot.DestPath != "" && snapshot.URL != "" {
		if err := store.SaveStateWithOptions(snapshot.URL, snapshot.DestPath, &snapshot, store.SaveStateOptions{SkipFileHash: true}); err != nil {
			utils.Debug("Lifecycle: Failed to persist error detail state: %v", err)
		}
	} else {
		utils.Debug("Lifecycle: Skipping SaveState on error for %s: destPath=%q host=%q", event.DownloadID, snapshot.DestPath, utils.URLHostForLog(snapshot.URL))
	}
}

func persistErrorWithoutSnapshot(event types.DownloadEvent, existing *types.DownloadRecord) {
	if existing == nil {
		existing = &types.DownloadRecord{ID: event.DownloadID}
	}
	existing.Status = "error"
	existing.Downloaded = max(existing.Downloaded, event.Downloaded)
	existing.ErrorCode = artifactErrorCode(event.Err)
	if event.Err != nil {
		existing.Error = event.Err.Error()
	}
	if event.Filename != "" {
		existing.Filename = event.Filename
	}
	if event.DestPath != "" {
		existing.DestPath = event.DestPath
	}
	if event.URL != "" {
		existing.URL = event.URL
		existing.URLHash = store.URLHash(event.URL)
	}
	if err := store.AddToMasterList(*existing); err != nil {
		utils.Debug("Lifecycle: Failed to persist error state: %v", err)
	}
}

// mergeResumeSnapshot fills missing metadata from the master record and event.
// Pause and error apply their rate-limit precedence separately.
func mergeResumeSnapshot(event types.DownloadEvent, existing *types.DownloadRecord) types.DownloadRecord {
	snapshot := *event.State
	snapshot.ID = cmp.Or(event.DownloadID, snapshot.ID)
	snapshot.Filename = cmp.Or(event.Filename, snapshot.Filename)
	if event.Type == types.EventPaused {
		snapshot.Workers = cmp.Or(event.Workers, snapshot.Workers)
		snapshot.MinChunkSize = cmp.Or(event.MinChunkSize, snapshot.MinChunkSize)
	}
	if existing != nil {
		snapshot.DestPath = cmp.Or(snapshot.DestPath, existing.DestPath)
		snapshot.URL = cmp.Or(snapshot.URL, existing.URL)
		snapshot.Filename = cmp.Or(snapshot.Filename, existing.Filename)
		snapshot.TotalSize = cmp.Or(snapshot.TotalSize, existing.TotalSize)
		snapshot.Workers = cmp.Or(snapshot.Workers, existing.Workers)
		snapshot.MinChunkSize = cmp.Or(snapshot.MinChunkSize, existing.MinChunkSize)

		elapsed := existing.TimeTaken * int64(time.Millisecond)
		snapshot.Elapsed = max(snapshot.Elapsed, elapsed)
		if snapshot.Downloaded > existing.Downloaded && snapshot.Elapsed <= elapsed {
			snapshot.Elapsed = elapsed + int64(time.Millisecond)
		}
		if !isTaskBackedResumeSnapshot(snapshot) {
			snapshot.Downloaded = max(snapshot.Downloaded, existing.Downloaded)
		}
	}
	snapshot.DestPath = cmp.Or(snapshot.DestPath, event.DestPath)
	snapshot.URL = cmp.Or(snapshot.URL, event.URL)
	return snapshot
}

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
