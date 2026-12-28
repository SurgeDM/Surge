package orchestrator

import (
	"cmp"
	"maps"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// hydrateConfigFromDisk loads the latest persisted pause snapshot from disk
// and merges it into cfg so the download resumes at the correct byte offset
// and task list even when the pool's in-memory state is stale.
func hydrateConfigFromDisk(cfg *types.DownloadRecord) {
	if cfg.URL == "" || cfg.DestPath == "" {
		return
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
	if len(cfg.Headers) == 0 && len(saved.Headers) > 0 {
		cfg.Headers = maps.Clone(saved.Headers)
	}
}

// Resume resumes a paused download.
//
// Hot path: download is still in pool memory (same session) - extract config directly.
// Cold path: download was paused in a prior session, only stored in DB.
func (mgr *LifecycleManager) Resume(id string) error {
	if err := store.ValidateDownloadID(id); err != nil {
		return err
	}
	if store.IsMoving(id) {
		return types.ErrMoving
	}
	if mgr.pool == nil {
		return types.ErrEngineNotInit
	}

	if err := mgr.checkResumeStatus(id); err != nil {
		return err
	}
	if cfg := mgr.pool.ExtractPausedConfig(id); cfg != nil {
		return mgr.resumePausedConfig(id, cfg)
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

	outputPath := cmp.Or(config.Resolve[string](settings.General.DefaultDownloadDir), ".")

	savedState, stateErr := store.LoadState(entry.URL, entry.DestPath)
	if stateErr != nil {
		savedState = nil
	}

	cfg := buildResumeConfig(id, outputPath, entry, savedState, settings)

	return mgr.scheduleResume(id, cfg)
}

func (mgr *LifecycleManager) checkResumeStatus(id string) error {
	if st := mgr.pool.GetStatus(id); st != nil {
		switch st.Status {
		case "pausing":
			return types.ErrPausing
		case "downloading", "queued":
			return types.ErrAlreadyActive
		}
	}
	return nil
}

func (mgr *LifecycleManager) resumePausedConfig(id string, cfg *types.DownloadRecord) error {
	hydrateConfigFromDisk(cfg)
	cfg.IsResume = true
	return mgr.scheduleResume(id, *cfg)
}

func (mgr *LifecycleManager) scheduleResume(id string, cfg types.DownloadRecord) error {
	if mgr.eventBus != nil {
		cfg.ProgressCh = mgr.eventBus.InputCh
	}
	accepted, err := mgr.pool.AddWithBeforeStart(cfg, func() error {
		// A failed observer notification still allows the transfer to resume.
		if mgr.eventBus != nil {
			event := types.DownloadEvent{Type: types.EventResumed, DownloadID: id, Filename: cfg.Filename}
			if err := mgr.eventBus.Publish(event); err != nil {
				utils.Debug("Lifecycle: Failed to publish resumed event for %s: %v", id, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !accepted {
		return types.ErrAlreadyActive
	}
	return nil
}

// ResumeBatch resumes multiple paused downloads efficiently.
func (mgr *LifecycleManager) ResumeBatch(ids []string) []error {
	errs := make([]error, len(ids))

	if mgr.pool == nil {
		for i := range errs {
			errs[i] = types.ErrEngineNotInit
		}
		return errs
	}

	settings := mgr.GetSettings()
	outputPath := cmp.Or(config.Resolve[string](settings.General.DefaultDownloadDir), ".")

	// Partition: downloads still in pool memory (hot) vs cold (DB-only).
	var coldIDs []string
	coldIdx := make(map[string]int)

	// Only the first occurrence of a duplicated ID goes through resume.
	seen := make(map[string]struct{}, len(ids))
	for i, id := range ids {
		if err := store.ValidateDownloadID(id); err != nil {
			errs[i] = err
			continue
		}
		if store.IsMoving(id) {
			errs[i] = types.ErrMoving
			continue
		}
		if _, dup := seen[id]; dup {
			errs[i] = types.ErrAlreadyActive
			continue
		}
		seen[id] = struct{}{}

		if err := mgr.checkResumeStatus(id); err != nil {
			errs[i] = err
			continue
		}
		if cfg := mgr.pool.ExtractPausedConfig(id); cfg != nil {
			errs[i] = mgr.resumePausedConfig(id, cfg)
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

		entry := masterMap[id]

		if savedState == nil && entry == nil {
			errs[idx] = types.ErrNotFound
			continue
		}

		if entry != nil && entry.Status == "completed" {
			errs[idx] = types.ErrCompleted
			continue
		}

		cfg := buildResumeConfig(id, outputPath, entry, savedState, settings)

		errs[idx] = mgr.scheduleResume(id, cfg)
	}

	return errs
}

// buildResumeConfig constructs a DownloadRecord for a cold-path resume from saved state.
// When entry is non-nil it provides identity fields (URL, filename, destPath); savedState
// takes precedence for progress, elapsed time, and mirror topology. If savedState is nil,
// SupportsRange is false and the download restarts from the entry's Downloaded offset.
func buildResumeConfig(id, outputPath string, entry *types.DownloadRecord, savedState *types.DownloadRecord, settings *config.Settings) types.DownloadRecord {
	var empty types.DownloadRecord
	identity := cmp.Or(entry, savedState, &empty)
	snapshot := cmp.Or(savedState, identity)

	runtime := settings.ToRuntimeConfig()
	rateLimit := identity.RateLimit
	if !identity.RateLimitSet {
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

	state := progress.New(id, snapshot.TotalSize)
	state.Bytes.Downloaded.Store(snapshot.Downloaded)
	state.Bytes.VerifiedProgress.Store(snapshot.Downloaded)

	cfg := types.DownloadRecord{
		ID:            id,
		URL:           identity.URL,
		OutputPath:    outputPath,
		DestPath:      identity.DestPath,
		Filename:      identity.Filename,
		TotalSize:     identity.TotalSize,
		IsResume:      true,
		ProgressState: state,
		Runtime:       runtime,
		RateLimit:     rateLimit,
		RateLimitSet:  identity.RateLimitSet,
	}
	if savedState == nil {
		cfg.Mirrors = []string{identity.URL}
	} else {
		cfg.Headers = maps.Clone(savedState.Headers)
		cfg.SupportsRange = len(savedState.Tasks) > 0
		cfg.Tasks = savedState.Tasks
		cfg.ChunkBitmap = savedState.ChunkBitmap
		cfg.ActualChunkSize = savedState.ActualChunkSize
		cfg.Artifact = savedState.Artifact
		if savedState.Elapsed > 0 {
			state.SetSavedElapsed(time.Duration(savedState.Elapsed))
		}
		if len(savedState.Mirrors) > 0 {
			mirrors := make([]types.MirrorStatus, 0, len(savedState.Mirrors))
			for _, url := range savedState.Mirrors {
				mirrors = append(mirrors, types.MirrorStatus{URL: url, Active: true})
			}
			cfg.Mirrors = append([]string(nil), savedState.Mirrors...)
			state.SetMirrors(mirrors)
		}
	}
	if entry != nil && entry.Artifact != (types.ArtifactPolicy{}) {
		cfg.Artifact = entry.Artifact
	}

	state.SetDestPath(cfg.DestPath)
	state.SyncSessionStart()
	state.SetRateLimit(cfg.RateLimit, cfg.RateLimitSet)
	return cfg
}
