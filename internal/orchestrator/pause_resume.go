package orchestrator

import (
	"maps"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// removed EngineHooks

// Pause pauses an active download.
func (mgr *LifecycleManager) Pause(id string) error {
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

// hydrateConfigFromDisk loads the latest persisted pause snapshot from disk
// and merges it into cfg so the download resumes at the correct byte offset
// and task list even when the pool's in-memory state is stale.
func hydrateConfigFromDisk(cfg *types.DownloadRecord) {
	if cfg.URL == "" || cfg.DestPath == "" {
		return
	}
	if entry, err := store.GetDownload(cfg.ID); err == nil && entry != nil && cfg.URL != entry.URL {
		cfg.URL = entry.URL
		cfg.Headers = nil
		if cfg.ProgressState != nil {
			progress.CfgProgress(cfg).SetURL(entry.URL)
		}
	}
	saved, err := store.LoadState(cfg.URL, cfg.DestPath)
	if err != nil || saved == nil {
		return
	}
	if saved.TotalSize > 0 {
		cfg.TotalSize = saved.TotalSize
	}
	if len(saved.Tasks) > 0 {
		cfg.SupportsRange = true
		cfg.Tasks = saved.Tasks
		cfg.ChunkBitmap = saved.ChunkBitmap
		cfg.ActualChunkSize = saved.ActualChunkSize
	}
	if len(saved.Mirrors) > 0 || saved.MirrorHeaders != nil {
		cfg.Mirrors = saved.Mirrors
	}
	cfg.MirrorHeaders = maps.Clone(saved.MirrorHeaders)
	if len(cfg.Headers) == 0 && len(saved.Headers) > 0 {
		cfg.Headers = maps.Clone(saved.Headers)
	}
}

// Resume resumes a paused download.
//
// Hot path: download is still in pool memory (same session) - extract config directly.
// Cold path: download was paused in a prior session, only stored in DB.
func (mgr *LifecycleManager) Resume(id string) error {
	mgr.sourceMu.Lock()
	defer mgr.sourceMu.Unlock()
	return mgr.resume(id)
}

func (mgr *LifecycleManager) resume(id string) error {
	if store.IsMoving(id) {
		return types.ErrMoving
	}
	if mgr.pool == nil {
		return types.ErrEngineNotInit
	}

	// Guard: still transitioning to paused
	if st := mgr.pool.GetStatus(id); st != nil {
		switch st.Status {
		case "pausing":
			return types.ErrPausing
		case "downloading", "queued":
			return types.ErrAlreadyActive
		}
	}

	// Hot path: pool still holds the paused download in memory.
	if cfg := mgr.pool.ExtractPausedConfig(id); cfg != nil {
		hydrateConfigFromDisk(cfg)
		cfg.IsResume = true

		if mgr.eventBus != nil {
			cfg.ProgressCh = mgr.eventBus.InputCh
		}

		accepted, resumeErr := mgr.pool.AddWithBeforeStart(*cfg, func() error {
			if mgr.eventBus != nil {
				if err := mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventResumed, DownloadID: id, Filename: cfg.Filename}); err != nil {
					utils.Debug("Lifecycle: Failed to publish resumed event for %s: %v", id, err)
				}
			}
			return nil
		})
		if resumeErr != nil {
			return resumeErr
		}
		if !accepted {
			return types.ErrAlreadyActive
		}
		return nil
	}

	// Cold path: download from a prior session (only in DB).
	entry, err := store.GetDownload(id)
	if err != nil || entry == nil {
		return types.ErrNotFound
	}

	if entry.Status == "completed" {
		return types.ErrCompleted
	}

	settings := mgr.GetSettings()

	outputPath := config.Resolve[string](settings.General.DefaultDownloadDir)
	if outputPath == "" {
		outputPath = "."
	}

	savedState, stateErr := store.LoadState(entry.URL, entry.DestPath)
	if stateErr != nil {
		savedState = nil
	}

	cfg := buildResumeConfig(id, outputPath, entry, savedState, settings)

	if mgr.eventBus != nil {
		cfg.ProgressCh = mgr.eventBus.InputCh
	}
	accepted, resumeErr := mgr.pool.AddWithBeforeStart(cfg, func() error {
		if mgr.eventBus != nil {
			if err := mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventResumed, DownloadID: id, Filename: entry.Filename}); err != nil {
				utils.Debug("Lifecycle: Failed to publish resumed event for %s: %v", id, err)
			}
		}
		return nil
	})
	if resumeErr != nil {
		return resumeErr
	}
	if !accepted {
		return types.ErrAlreadyActive
	}
	return nil
}

// ResumeBatch resumes multiple paused downloads efficiently.
func (mgr *LifecycleManager) ResumeBatch(ids []string) []error {
	mgr.sourceMu.Lock()
	defer mgr.sourceMu.Unlock()
	errs := make([]error, len(ids))

	if mgr.pool == nil {
		for i := range errs {
			errs[i] = types.ErrEngineNotInit
		}
		return errs
	}

	settings := mgr.GetSettings()
	outputPath := config.Resolve[string](settings.General.DefaultDownloadDir)
	if outputPath == "" {
		outputPath = "."
	}

	// Partition: downloads still in pool memory (hot) vs cold (DB-only).
	var coldIDs []string
	coldIdx := make(map[string]int)

	// Only the first occurrence of a duplicated ID goes through resume.
	seen := make(map[string]struct{}, len(ids))
	for i, id := range ids {
		if store.IsMoving(id) {
			errs[i] = types.ErrMoving
			continue
		}
		if _, dup := seen[id]; dup {
			errs[i] = types.ErrAlreadyActive
			continue
		}
		seen[id] = struct{}{}

		if st := mgr.pool.GetStatus(id); st != nil {
			switch st.Status {
			case "pausing":
				errs[i] = types.ErrPausing
				continue
			case "downloading", "queued":
				errs[i] = types.ErrAlreadyActive
				continue
			}
		}

		// Try hot path first
		if cfg := mgr.pool.ExtractPausedConfig(id); cfg != nil {
			hydrateConfigFromDisk(cfg)
			cfg.IsResume = true

			if mgr.eventBus != nil {
				cfg.ProgressCh = mgr.eventBus.InputCh
			}

			accepted, resumeErr := mgr.pool.AddWithBeforeStart(*cfg, func() error {
				if mgr.eventBus != nil {
					if err := mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventResumed, DownloadID: id, Filename: cfg.Filename}); err != nil {
						utils.Debug("Lifecycle: Failed to publish resumed event for %s: %v", id, err)
					}
				}
				return nil
			})
			if resumeErr != nil {
				errs[i] = resumeErr
				continue
			}
			if !accepted {
				errs[i] = types.ErrAlreadyActive
				continue
			}
			errs[i] = nil
			continue
		}

		// Tag for cold-path batch load
		coldIDs = append(coldIDs, id)
		coldIdx[id] = i
	}

	if len(coldIDs) == 0 {
		return errs
	}

	states, _ := store.LoadStates(coldIDs)

	masterList, mErr := store.LoadMasterList()
	var masterMap map[string]*types.DownloadRecord
	if mErr == nil && masterList != nil {
		masterMap = make(map[string]*types.DownloadRecord, len(masterList.Downloads))
		for i := range masterList.Downloads {
			e := &masterList.Downloads[i]
			masterMap[e.ID] = e
		}
	}

	for _, id := range coldIDs {
		idx := coldIdx[id]
		savedState := states[id]

		var entry *types.DownloadRecord
		if masterMap != nil {
			entry = masterMap[id]
		}

		if savedState == nil && entry == nil {
			errs[idx] = types.ErrNotFound
			continue
		}

		if entry != nil && entry.Status == "completed" {
			errs[idx] = types.ErrCompleted
			continue
		}

		cfg := buildResumeConfig(id, outputPath, entry, savedState, settings)

		if mgr.eventBus != nil {
			cfg.ProgressCh = mgr.eventBus.InputCh
		}

		accepted, resumeErr := mgr.pool.AddWithBeforeStart(cfg, func() error {
			if mgr.eventBus != nil {
				if err := mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventResumed, DownloadID: id, Filename: cfg.Filename}); err != nil {
					utils.Debug("Lifecycle: Failed to publish resumed event for %s: %v", id, err)
				}
			}
			return nil
		})
		if resumeErr != nil {
			errs[idx] = resumeErr
			continue
		}
		if !accepted {
			errs[idx] = types.ErrAlreadyActive
			continue
		}
		errs[idx] = nil
	}

	return errs
}

// Cancel stops a download (both pool in-memory and DB) and emits a removal event.
// The event worker handles file cleanup and DB removal via DownloadRemovedMsg.
func (mgr *LifecycleManager) Cancel(id string) error {
	unlock := mgr.lockDownload(id)
	defer unlock()

	if store.IsMoving(id) {
		return types.ErrMoving
	}
	var filename, destPath string
	var completed bool
	var found bool

	// Mechanical cancel via pool
	if mgr.pool != nil {
		result := mgr.pool.Cancel(id)
		if result.Found {
			found = true
			filename = result.Filename
			destPath = result.DestPath
			completed = result.Completed
		}
	}

	// Supplement with DB info (covers DB-only / completed entries)
	if entry, err := store.GetDownload(id); err == nil && entry != nil {
		found = true
		if filename == "" {
			filename = entry.Filename
		}
		if destPath == "" {
			destPath = entry.DestPath
		}
		if entry.Status == "completed" {
			completed = true
		}
	}

	if !found {
		// It's safe to treat a missing download as success during cancellation
		// because it may have been deleted in a prior session or removed
		// during a race condition (e.g. TUI refresh vs engine deletion).
		utils.Debug("Cancel: download %s not found in pool or DB, treating as success", id)
		return nil
	}

	// Emit removal event - event worker handles DB deletion and file cleanup.
	if mgr.eventBus != nil {
		_ = mgr.eventBus.Publish(types.DownloadEvent{
			Type:       types.EventRemoved,
			DownloadID: id,
			Filename:   filename,
			DestPath:   destPath,
			Completed:  completed,
		})
	}
	return nil
}

// UpdateURL updates the URL of a download in both the pool (in-memory) and the DB.
func (mgr *LifecycleManager) UpdateURL(id string, newURL string) error {
	if store.IsMoving(id) {
		return types.ErrMoving
	}
	// Update in-memory state via pool (validates download state too)
	if mgr.pool != nil {
		if err := mgr.pool.UpdateURL(id, newURL); err != nil {
			return err
		}
		// Pool update succeeded; persist to DB.
		return store.UpdateURL(id, newURL)
	}
	// No pool connected - DB-only update is correct (no in-memory state to sync).
	return store.UpdateURL(id, newURL)
}

// buildResumeConfig constructs a DownloadRecord for a cold-path resume from saved state.
// When entry is non-nil it provides identity fields (URL, filename, destPath); savedState
// takes precedence for progress, elapsed time, and mirror topology. If savedState is nil,
// SupportsRange is false and the download restarts from the entry's Downloaded offset.
func buildResumeConfig(id, outputPath string, entry *types.DownloadRecord, savedState *types.DownloadRecord, settings *config.Settings) types.DownloadRecord {
	var destPath, url, filename string
	var totalSize, downloaded int64
	var rateLimit int64
	var rateLimitSet bool

	if entry != nil {
		destPath = entry.DestPath
		url = entry.URL
		filename = entry.Filename
		totalSize = entry.TotalSize
		downloaded = entry.Downloaded
		rateLimit = entry.RateLimit
		rateLimitSet = entry.RateLimitSet
	} else if savedState != nil {
		destPath = savedState.DestPath
		url = savedState.URL
		filename = savedState.Filename
		totalSize = savedState.TotalSize
		downloaded = savedState.Downloaded
		rateLimit = savedState.RateLimit
		rateLimitSet = savedState.RateLimitSet
	}

	runtime := settings.ToRuntimeConfig()
	if !rateLimitSet {
		rateLimit = runtime.DefaultDownloadRateLimitBps
	}

	if savedState != nil && savedState.Workers > 0 {
		runtime.Workers = savedState.Workers
	} else if entry != nil && entry.Workers > 0 {
		runtime.Workers = entry.Workers
	}
	if savedState != nil && savedState.MinChunkSize > 0 {
		runtime.MinChunkSize = savedState.MinChunkSize
	} else if entry != nil && entry.MinChunkSize > 0 {
		runtime.MinChunkSize = entry.MinChunkSize
	}

	var mirrorURLs []string
	var headers map[string]string
	var mirrorHeaders map[string]map[string]string
	var dmState *progress.DownloadProgress

	if savedState != nil {
		headers = maps.Clone(savedState.Headers)
		mirrorHeaders = maps.Clone(savedState.MirrorHeaders)
		dmState = progress.New(id, savedState.TotalSize)
		dmState.Bytes.Downloaded.Store(savedState.Downloaded)
		dmState.Bytes.VerifiedProgress.Store(savedState.Downloaded)
		if savedState.Elapsed > 0 {
			dmState.SetSavedElapsed(time.Duration(savedState.Elapsed))
		}
		if len(savedState.Mirrors) > 0 {
			mirrors := make([]types.MirrorStatus, 0, len(savedState.Mirrors))
			for _, u := range savedState.Mirrors {
				mirrors = append(mirrors, types.MirrorStatus{URL: u, Active: true})
				mirrorURLs = append(mirrorURLs, u)
			}
			dmState.SetMirrors(mirrors)
		}
		dmState.SetDestPath(destPath)
		dmState.SyncSessionStart()
	} else {
		dmState = progress.New(id, totalSize)
		dmState.Bytes.Downloaded.Store(downloaded)
		dmState.Bytes.VerifiedProgress.Store(downloaded)
		dmState.SetDestPath(destPath)
		dmState.SyncSessionStart()
		mirrorURLs = []string{url}
	}
	dmState.SetRateLimit(rateLimit, rateLimitSet)

	var tasks []types.Task
	var chunkBitmap []byte
	var actualChunkSize int64
	if savedState != nil {
		tasks = savedState.Tasks
		chunkBitmap = savedState.ChunkBitmap
		actualChunkSize = savedState.ActualChunkSize
	}

	var artifact types.ArtifactPolicy
	if savedState != nil {
		artifact = savedState.Artifact
	}
	if entry != nil && entry.Artifact != (types.ArtifactPolicy{}) {
		artifact = entry.Artifact
	}
	return types.DownloadRecord{Artifact: artifact,
		URL:             url,
		OutputPath:      outputPath,
		DestPath:        destPath,
		ID:              id,
		Filename:        filename,
		TotalSize:       totalSize,
		SupportsRange:   savedState != nil && len(savedState.Tasks) > 0,
		IsResume:        true,
		ProgressState:   dmState,
		Runtime:         runtime,
		Mirrors:         mirrorURLs,
		Headers:         headers,
		MirrorHeaders:   mirrorHeaders,
		RateLimit:       rateLimit,
		RateLimitSet:    rateLimitSet,
		Tasks:           tasks,
		ChunkBitmap:     chunkBitmap,
		ActualChunkSize: actualChunkSize,
	}
}
