package orchestrator

import (
	"cmp"
	"errors"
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
	if cfg.ID == "" {
		return
	}
	saved, err := store.LoadStateByID(cfg.ID)
	if err != nil || saved == nil {
		return
	}
	if saved.IsRecoveryCheckpoint() {
		cfg.Status = saved.Status
	}
	if saved.TotalSize > 0 {
		cfg.TotalSize = saved.TotalSize
	}
	if len(saved.Validators) > 0 {
		cfg.Validators = maps.Clone(saved.Validators)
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

	unlock := mgr.lockDownload(id)
	defer unlock()
	if handled, err := mgr.resumeInMemory(id); handled {
		return err
	}
	return mgr.resumeFromStore(id, mgr.GetSettings())
}

func (mgr *LifecycleManager) resumeFromStore(id string, settings *config.Settings) error {
	entry, err := store.GetDownload(id)
	if err != nil {
		return err
	}
	if entry == nil {
		return types.ErrNotFound
	}
	if entry.Status == "completed" {
		return types.ErrCompleted
	}

	savedState, _ := store.LoadStateByID(id)
	return mgr.resumeFromRecords(id, entry, savedState, settings)
}

// The caller holds the per-download lock through scheduling.
func (mgr *LifecycleManager) resumeInMemory(id string) (bool, error) {
	if mgr.isRemoving(id) {
		return true, types.ErrRemoving
	}
	if err := mgr.checkResumeStatus(id); err != nil {
		return true, err
	}
	if cfg := mgr.pool.ExtractPausedConfig(id); cfg != nil {
		return true, mgr.resumePausedConfig(id, cfg)
	}
	return false, nil
}

func (mgr *LifecycleManager) resumeFromRecords(id string, entry, snapshot *types.DownloadRecord, settings *config.Settings) error {
	if entry == nil && snapshot == nil {
		return types.ErrNotFound
	}
	if entry != nil && entry.Status == "completed" {
		return types.ErrCompleted
	}
	if entry != nil && (entry.ErrorCode == types.Interrupted || snapshot.IsRecoveryCheckpoint()) {
		if err := store.ValidateRecovery(entry, snapshot); err != nil {
			return err
		}
	}
	outputPath := cmp.Or(config.Resolve[string](settings.General.DefaultDownloadDir), ".")
	cfg := buildResumeConfig(id, outputPath, entry, snapshot, settings)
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

	// Partition: downloads still in pool memory (hot) vs cold (DB-only).
	var coldIDs []string
	var coldIndices []int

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

		unlock := mgr.lockDownload(id)
		handled, err := mgr.resumeInMemory(id)
		unlock()
		if handled {
			errs[i] = err
			continue
		}
		coldIDs = append(coldIDs, id)
		coldIndices = append(coldIndices, i)
	}

	if len(coldIDs) == 0 {
		return errs
	}

	removalVersion := mgr.removalVersion.Load()
	downloads, masterErr := store.ListAllDownloads()
	// A readable detail cannot authorize writes to an incompatible history.
	if _, unsupported := errors.AsType[*store.UnsupportedMasterVersionError](masterErr); unsupported {
		for _, index := range coldIndices {
			errs[index] = masterErr
		}
		return errs
	}
	states, _ := store.LoadStates(coldIDs)
	var masterMap map[string]*types.DownloadRecord
	if masterErr == nil {
		masterMap = make(map[string]*types.DownloadRecord, len(downloads))
		for i := range downloads {
			e := &downloads[i]
			masterMap[e.ID] = e
		}
	}

	for i, id := range coldIDs {
		unlock := mgr.lockDownload(id)
		handled, err := mgr.resumeInMemory(id)
		if !handled {
			// A removal may have finished since the batch snapshot was loaded.
			if removalVersion != mgr.removalVersion.Load() {
				err = mgr.resumeFromStore(id, settings)
			} else if masterErr != nil && states[id] == nil {
				// Without a detail snapshot, only a successful index read can establish absence.
				err = masterErr
			} else {
				err = mgr.resumeFromRecords(id, masterMap[id], states[id], settings)
			}
		}
		unlock()
		errs[coldIndices[i]] = err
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
		ErrorCode:     identity.ErrorCode,
		ProgressState: state,
		Runtime:       runtime,
		RateLimit:     rateLimit,
		RateLimitSet:  identity.RateLimitSet,
	}
	if savedState == nil {
		cfg.Mirrors = []string{identity.URL}
	} else {
		cfg.Validators = maps.Clone(savedState.Validators)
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
	if identity.ErrorCode == types.Interrupted || savedState.IsRecoveryCheckpoint() {
		cfg.Status = snapshot.Status
		cfg.TotalSize = cmp.Or(snapshot.TotalSize, identity.TotalSize)
		if len(snapshot.Mirrors) == 0 {
			cfg.Mirrors = append([]string(nil), identity.Mirrors...)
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
