package orchestrator

import (
	"errors"
	"fmt"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
)

func (mgr *LifecycleManager) SetRateLimit(id string, rate int64) error {
	return mgr.updateRateLimit(id, rate, true)
}

func (mgr *LifecycleManager) ClearRateLimit(id string) error {
	return mgr.updateRateLimit(id, 0, false)
}

func (mgr *LifecycleManager) updateRateLimit(id string, rate int64, explicit bool) error {
	unlock := mgr.lockDownload(id)
	defer unlock()
	if mgr.isRemoving(id) {
		return types.ErrRemoving
	}
	finish, err := store.BeginDownloadChange(id)
	if err != nil {
		return err
	}
	defer finish()
	if rate < 0 {
		return fmt.Errorf("rate limit must be non-negative")
	}
	if mgr.pool == nil {
		return types.ErrPoolNotInit
	}

	entry, err := store.GetDownload(id)
	if err != nil && !errors.Is(err, types.ErrNotFound) {
		return err
	}
	if mgr.pool.GetStatus(id) == nil && (entry == nil || entry.Status == "completed") {
		return fmt.Errorf("%w: %s", types.ErrNotFound, id)
	}

	if explicit {
		err = store.UpdateRateLimit(id, rate)
	} else {
		err = store.ClearRateLimit(id)
	}
	if err != nil && !errors.Is(err, types.ErrNotFound) {
		return err
	}

	var foundInPool bool
	if explicit {
		foundInPool = mgr.pool.SetDownloadRateLimit(id, rate)
	} else {
		foundInPool = mgr.pool.ClearDownloadRateLimit(id)
	}
	if err != nil && !foundInPool {
		return fmt.Errorf("%w: %s", types.ErrNotFound, id)
	}
	return nil
}
