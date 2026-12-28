package orchestrator

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/utils"
)

const defaultMaxConcurrentProbes = 3

// IsNameActiveFunc lets routing treat in-flight downloads as filename conflicts within a directory.
type IsNameActiveFunc func(dir, name string) bool

type LifecycleManager struct {
	settings     *config.Settings
	settingsMu   sync.RWMutex
	pool         *scheduler.Scheduler
	eventBus     *EventBus
	aggregator   *ProgressAggregator
	isNameActive IsNameActiveFunc

	// probeSem caps the number of simultaneous server probes.
	probeSem        chan struct{}
	shutdownCtx     context.Context
	cancelAdmission context.CancelFunc
	shutdownOnce    sync.Once
	categoryMoves   atomic.Int64
	inflightMu      sync.Mutex
	inflight        map[string]*inflightEnqueue
	downloadLocksMu sync.Mutex
	downloadLocks   map[string]*downloadLock
	removals        map[string]*removalCleanup // nil while in progress, cleanup target after a file removal failure
	removalVersion  atomic.Uint64
	// Test hooks make concurrent enqueue tests deterministic without affecting
	// production behavior.
	inflightJoinHook    func()
	inflightStartHook   func()
	beforeQueuedPersist func()
	beforeQueuedPublish func()
}

func NewLifecycleManager(pool *scheduler.Scheduler, eventBus *EventBus, settings *config.Settings, isNameActive ...IsNameActiveFunc) *LifecycleManager {
	if settings == nil {
		settings = config.DefaultSettings()
	}
	settings = settings.Clone()

	var activeCheck IsNameActiveFunc
	if len(isNameActive) > 0 {
		activeCheck = isNameActive[0]
	}

	probeCap := config.Resolve[int](settings.Network.MaxConcurrentProbes)
	if probeCap <= 0 {
		probeCap = defaultMaxConcurrentProbes
	}
	sem := make(chan struct{}, probeCap)
	for i := 0; i < probeCap; i++ {
		sem <- struct{}{}
	}

	var aggregator *ProgressAggregator
	if pool != nil && eventBus != nil {
		pool.TrackFinalization()
		aggregator = NewProgressAggregator(pool, eventBus, settings)
	}

	shutdownCtx, cancelAdmission := context.WithCancel(context.Background())
	mgr := &LifecycleManager{
		pool:            pool,
		eventBus:        eventBus,
		aggregator:      aggregator,
		isNameActive:    activeCheck,
		probeSem:        sem,
		inflight:        make(map[string]*inflightEnqueue),
		removals:        make(map[string]*removalCleanup),
		shutdownCtx:     shutdownCtx,
		cancelAdmission: cancelAdmission,
	}
	mgr.publishSettingsLocked(settings)
	return mgr
}

// GetScheduler returns the underlying scheduler
func (mgr *LifecycleManager) GetScheduler() *scheduler.Scheduler {
	return mgr.pool
}

// GetEventBus returns the event bus
func (mgr *LifecycleManager) GetEventBus() *EventBus {
	return mgr.eventBus
}

func (mgr *LifecycleManager) Shutdown() {
	mgr.shutdownOnce.Do(func() {
		mgr.cancelAdmission()
		if mgr.eventBus != nil {
			// Unblock publishers before waiting for scheduler reservations. Worker
			// events can still reach ingress until the scheduler has stopped.
			mgr.eventBus.cancel()
		}
		if mgr.aggregator != nil {
			mgr.aggregator.Shutdown()
		}
		if mgr.pool != nil {
			mgr.pool.GracefulShutdown()
		}
		if mgr.eventBus != nil {
			mgr.eventBus.Shutdown()
		}
		mgr.downloadLocksMu.Lock()
		removals := mgr.removals
		mgr.removals = make(map[string]*removalCleanup)
		mgr.downloadLocksMu.Unlock()
		for _, cleanup := range removals {
			if cleanup != nil {
				cleanup.close()
			}
		}
	})
}

// HasPendingDownloads includes work that outlives the transfer worker.
func (mgr *LifecycleManager) HasPendingDownloads() bool {
	return (mgr.pool != nil && mgr.pool.ActiveCount() > 0) ||
		mgr.categoryMoves.Load() > 0 || store.HasPendingPostDownloadWork()
}

// GetSettings returns a snapshot that callers can read without holding the lock.
func (mgr *LifecycleManager) GetSettings() *config.Settings {
	mgr.settingsMu.RLock()
	defer mgr.settingsMu.RUnlock()
	if mgr.settings != nil {
		return mgr.settings.Clone()
	}
	return config.DefaultSettings()
}

// ApplySettings swaps in a new routing snapshot for future enqueue calls.
func (mgr *LifecycleManager) ApplySettings(s *config.Settings) {
	if s == nil {
		return
	}
	mgr.settingsMu.Lock()
	mgr.publishSettingsLocked(s.Clone())
	mgr.settingsMu.Unlock()
}

// publishSettingsLocked updates the live snapshot and runtime settings consumers.
// Callers hold settingsMu, except during construction before the manager is shared.
func (mgr *LifecycleManager) publishSettingsLocked(next *config.Settings) {
	var nextRate int64
	var rateChanged bool
	if mgr.pool != nil && next.Network.GlobalRateLimit != nil {
		if rate, err := utils.ParseRateLimitValue(next.Network.GlobalRateLimit.Value); err == nil {
			nextRate = rate
			rateChanged = true
			if mgr.settings != nil && mgr.settings.Network.GlobalRateLimit != nil {
				previousRate, err := utils.ParseRateLimitValue(mgr.settings.Network.GlobalRateLimit.Value)
				rateChanged = err != nil || previousRate != nextRate
			}
		}
	}
	if mgr.pool != nil && next.Network.DefaultDownloadRateLimit != nil {
		value := next.Network.DefaultDownloadRateLimit.Value
		if rate, err := utils.ParseRateLimitValue(value); err == nil &&
			(mgr.settings == nil || mgr.settings.Network.DefaultDownloadRateLimit == nil || mgr.settings.Network.DefaultDownloadRateLimit.Value != value) {
			mgr.pool.SetDefaultDownloadRateLimit(rate)
		}
	}
	if mgr.aggregator != nil {
		mgr.aggregator.SetSettings(next)
	}
	mgr.settings = next
	if rateChanged {
		mgr.pool.SetGlobalRateLimit(nextRate)
	}
}

// IsNameActive reports whether the configured active-download callback would
// treat the given directory/name pair as an in-flight conflict.
func (mgr *LifecycleManager) IsNameActive(dir, name string) bool {
	return mgr.isNameActive != nil && mgr.isNameActive(dir, name)
}
