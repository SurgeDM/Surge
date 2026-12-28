package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	neturl "net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/SurgeDM/Surge/internal/config"
	probing "github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"

	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/utils"
)

// IsNameActiveFunc lets routing treat in-flight downloads as filename conflicts within a directory.
type IsNameActiveFunc func(dir, name string) bool

type LifecycleManager struct {
	settings            *config.Settings
	settingsMu          sync.RWMutex
	settingsRefreshedAt time.Time
	pool                *scheduler.Scheduler
	eventBus            *EventBus
	aggregator          *ProgressAggregator
	isNameActive        IsNameActiveFunc

	// probeSem caps the number of simultaneous server probes so adding a
	// large batch of downloads does not flood the network with HEAD requests.
	probeSem        chan struct{}
	shutdownOnce    sync.Once
	categoryMoves   atomic.Int64
	inflightMu      sync.Mutex
	inflight        map[string]*inflightEnqueue
	downloadLocksMu sync.Mutex
	downloadLocks   map[string]*downloadLock
	// Test hooks make concurrent enqueue tests deterministic without affecting
	// production behavior.
	inflightJoinHook    func()
	inflightStartHook   func()
	beforeQueuedPersist func()
	beforeQueuedPublish func()
}

type inflightEnqueue struct {
	done     chan struct{}
	id       string
	filename string
	err      error
}

const (
	maxWorkingFileReservationAttempts = 100
	// defaultMaxConcurrentProbes is the fallback probe concurrency cap used when
	// no settings value is available. The live value comes from
	// NetworkSettings.MaxConcurrentProbes.
	defaultMaxConcurrentProbes = 3
)

var reserveWorkingFile = precreateWorkingFile

// freeDiskBytes is injectable so precheck tests can simulate tight disks.
var freeDiskBytes = utils.FreeDiskBytes

func precreateWorkingFile(destPath, filename string) error {
	if err := os.MkdirAll(destPath, 0o755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	surgePath := filepath.Join(destPath, filename) + types.IncompleteSuffix
	// Exclusive create turns the .surge file into the reservation itself, so two
	// concurrent enqueues cannot silently target the same working path.
	file, err := os.OpenFile(surgePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("failed to pre-create working file: %w", err)
	}
	_ = file.Close()
	return nil
}

// Falls back to a no-op so enqueue callers can always consult the active-name
// hook safely, even in tests or remote contexts that do not have pool access.
func (mgr *LifecycleManager) buildIsNameActive() func(string, string) bool {
	if mgr.isNameActive != nil {
		return mgr.isNameActive
	}
	return func(string, string) bool { return false }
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

	probeCap := defaultMaxConcurrentProbes
	if settings != nil && config.Resolve[int](settings.Network.MaxConcurrentProbes) > 0 {
		probeCap = config.Resolve[int](settings.Network.MaxConcurrentProbes)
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

	mgr := &LifecycleManager{
		pool:         pool,
		eventBus:     eventBus,
		aggregator:   aggregator,
		isNameActive: activeCheck,
		probeSem:     sem,
		inflight:     make(map[string]*inflightEnqueue),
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
		if mgr.aggregator != nil {
			mgr.aggregator.Shutdown()
		}
		if mgr.pool != nil {
			mgr.pool.GracefulShutdown()
		}
		if mgr.eventBus != nil {
			mgr.eventBus.Shutdown()
		}
	})
}

// HasPendingDownloads includes work that outlives the transfer worker.
func (mgr *LifecycleManager) HasPendingDownloads() bool {
	return (mgr.pool != nil && mgr.pool.ActiveCount() > 0) ||
		mgr.categoryMoves.Load() > 0 || store.HasPendingPostDownloadWork()
}

// GetSettings returns a snapshot that callers can read without holding the lock.
func (m *LifecycleManager) GetSettings() *config.Settings {
	m.settingsMu.RLock()
	defer m.settingsMu.RUnlock()
	if m.settings != nil {
		return m.settings.Clone()
	}
	return config.DefaultSettings()
}

// ApplySettings swaps in a new routing snapshot for future enqueue calls.
func (m *LifecycleManager) ApplySettings(s *config.Settings) {
	if s == nil {
		return
	}
	m.settingsMu.Lock()
	m.publishSettingsLocked(s.Clone())
	m.settingsMu.Unlock()
}

// publishSettingsLocked updates the live snapshot and its global speed limit.
// Callers hold settingsMu, except during construction before the manager is shared.
func (m *LifecycleManager) publishSettingsLocked(next *config.Settings) {
	var nextRate int64
	var rateChanged bool
	if m.pool != nil && next.Network.GlobalRateLimit != nil {
		if rate, err := utils.ParseRateLimitValue(next.Network.GlobalRateLimit.Value); err == nil {
			nextRate = rate
			rateChanged = true
			if m.settings != nil && m.settings.Network.GlobalRateLimit != nil {
				previousRate, err := utils.ParseRateLimitValue(m.settings.Network.GlobalRateLimit.Value)
				rateChanged = err != nil || previousRate != nextRate
			}
		}
	}
	m.settings = next
	m.settingsRefreshedAt = time.Now()
	if rateChanged {
		m.pool.SetGlobalRateLimit(nextRate)
	}
}

// DownloadRequest carries the already-approved inputs needed to probe and reserve a file path.
type DownloadRequest struct {
	Artifact           types.ArtifactPolicy
	URL                string
	Filename           string
	Path               string
	Mirrors            []string
	Headers            map[string]string
	IsExplicitCategory bool
	SkipApproval       bool
	Workers            int
	MinChunkSize       int64
	EnqueueTimeout     time.Duration
}

// Enqueue probes and reserves a stable destination before dispatching to the queue layer.
func (mgr *LifecycleManager) Enqueue(ctx context.Context, req *DownloadRequest) (string, string, error) {
	if mgr.pool == nil {
		return "", "", types.ErrServiceUnavailable
	}

	utils.Debug("Lifecycle: Enqueue from host %s (Filename: %s)", utils.URLHostForLog(req.URL), req.Filename)
	return mgr.enqueueResolved(ctx, req, "")
}

// EnqueueWithID does the same lifecycle work as Enqueue while preserving a caller-owned id.
func (mgr *LifecycleManager) EnqueueWithID(ctx context.Context, req *DownloadRequest, requestID string) (string, string, error) {
	if mgr.pool == nil {
		return "", "", types.ErrServiceUnavailable
	}

	utils.Debug("Lifecycle: EnqueueWithID from host %s (%s)", utils.URLHostForLog(req.URL), requestID)
	return mgr.enqueueResolved(ctx, req, requestID)
}

func (mgr *LifecycleManager) enqueueResolved(ctx context.Context, req *DownloadRequest, requestID string) (string, string, error) {
	copyRequest := *req
	req = &copyRequest
	if err := req.Artifact.Validate(); err != nil {
		return "", "", err
	}
	req.Artifact = req.Artifact.Normalized()
	if req.URL == "" {
		return "", "", types.ErrURLRequired
	}
	if req.Path == "" {
		return "", "", types.ErrDestRequired
	}
	if requestID != "" {
		return mgr.enqueueNew(ctx, req, requestID)
	}

	key := enqueueCoalescingKey(req)
	mgr.inflightMu.Lock()
	if existing := mgr.inflight[key]; existing != nil {
		mgr.inflightMu.Unlock()
		if mgr.inflightJoinHook != nil {
			mgr.inflightJoinHook()
		}
		select {
		case <-existing.done:
			return existing.id, existing.filename, existing.err
		case <-ctx.Done():
			return "", "", fmt.Errorf("enqueue aborted while waiting for matching request: %w", ctx.Err())
		}
	}
	entry := &inflightEnqueue{done: make(chan struct{})}
	mgr.inflight[key] = entry
	mgr.inflightMu.Unlock()
	if mgr.inflightStartHook != nil {
		mgr.inflightStartHook()
	}

	entry.id, entry.filename, entry.err = mgr.enqueueNew(ctx, req, requestID)
	mgr.inflightMu.Lock()
	delete(mgr.inflight, key)
	close(entry.done)
	mgr.inflightMu.Unlock()
	return entry.id, entry.filename, entry.err
}

// enqueueCoalescingKey includes every request field that can affect the queued
// download. Requests that merely share a URL and destination may still have a
// different filename, authentication headers, or scheduling options and must
// therefore be enqueued independently.
func enqueueCoalescingKey(req *DownloadRequest) string {
	var key strings.Builder
	writeString := func(value string) {
		fmt.Fprintf(&key, "%d:%s", len(value), value)
	}
	writeString(req.URL)
	writeString(req.Filename)
	writeString(req.Path)
	writeString(req.Artifact.OnExists)
	writeString(req.Artifact.ExpectedSHA256)
	fmt.Fprintf(&key, "%d:", len(req.Mirrors))
	for _, mirror := range req.Mirrors {
		writeString(mirror)
	}

	headerNames := make([]string, 0, len(req.Headers))
	for name := range req.Headers {
		headerNames = append(headerNames, name)
	}
	sort.Strings(headerNames)
	fmt.Fprintf(&key, "%d:", len(headerNames))
	for _, name := range headerNames {
		writeString(name)
		writeString(req.Headers[name])
	}

	fmt.Fprintf(&key, "%t:%t:%d:%d:%d", req.IsExplicitCategory, req.SkipApproval, req.Workers, req.MinChunkSize, req.EnqueueTimeout)
	return key.String()
}

type probeTimeoutError struct {
	host  string
	cause error
}

func (err *probeTimeoutError) Error() string {
	return fmt.Sprintf("Download probe timed out for %s. Check the connection or DNS settings and try again.", err.host)
}

func (err *probeTimeoutError) Unwrap() error {
	return err.cause
}

func (mgr *LifecycleManager) enqueueNew(ctx context.Context, req *DownloadRequest, requestID string) (string, string, error) {
	if err := req.Artifact.Validate(); err != nil {
		return "", "", err
	}
	req.Artifact = req.Artifact.Normalized()
	settings := mgr.GetSettings()

	if req.EnqueueTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.EnqueueTimeout)
		defer cancel()
	}

	// Throttle concurrent probes — acquire a semaphore slot before probing.
	// If the context is cancelled (e.g., shutdown) we abort immediately.
	if mgr.probeSem != nil {
		select {
		case <-mgr.probeSem:
			// acquired
		case <-ctx.Done():
			return "", "", fmt.Errorf("enqueue aborted before probe: %w", ctx.Err())
		}
		defer func() { mgr.probeSem <- struct{}{} }()
	}

	probeResult, probeErr := probing.ProbeServerWithProxy(ctx, req.URL, req.Filename, req.Headers, settings.ToRuntimeConfig())
	if probeErr != nil {
		if err := ctx.Err(); err != nil {
			probeErr = err
		}
		var networkErr net.Error
		if errors.As(probeErr, &networkErr) && networkErr.Timeout() {
			return "", "", &probeTimeoutError{host: utils.URLHostForLog(req.URL), cause: probeErr}
		}
		if errors.Is(probeErr, context.Canceled) {
			return "", "", probeErr
		}

		// Distinguish malformed requests from servers that reject a probe.
		var urlErr *neturl.Error
		var isTerminal bool
		if errors.As(probeErr, &urlErr) {
			var opErr *net.OpError
			isTerminal = !errors.As(probeErr, &opErr) && // not a network-layer error
				strings.Contains(urlErr.Error(), "unsupported protocol scheme")
		}
		isTerminal = isTerminal || errors.Is(probeErr, probing.ErrProbeRequestCreation)

		if isTerminal {
			return "", "", probeErr
		}

		utils.Debug("Lifecycle: Probe failed: %v - enqueueing with optimistic fallback metadata\n", probeErr)
		// Probe failures are non-fatal for known server-side issues (403/405/500) or
		// similar responses: some servers reject lightweight probe requests but
		// still serve the actual download correctly.
		probeResult = &probing.ProbeResult{SupportsRange: true}
		if req.Filename != "" {
			probeResult.Filename = req.Filename
			probeResult.DetectedFilename = req.Filename
		}
	}

	isNameActive := mgr.buildIsNameActive()

	for attempt := 0; attempt < maxWorkingFileReservationAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", "", fmt.Errorf("enqueue aborted: %w", ctx.Err())
		}

		finalPath, finalFilename, err := resolveDestinationWithPolicy(
			req.URL,
			req.Filename,
			req.Path,
			!req.IsExplicitCategory,
			settings,
			probeResult,
			isNameActive,
			req.Artifact.OnExists,
		)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve destination: %w", err)
		}

		// Known-size disk precheck before reservation so a reject leaves no
		// exclusive .surge orphan. Resume bypasses enqueueResolved by design.
		if probeResult != nil && probeResult.FileSize > 0 {
			free, freeErr := freeDiskBytes(finalPath)
			if freeErr != nil {
				utils.Debug("Lifecycle: free-space query failed for %s: %v (fail-open)", finalPath, freeErr)
			} else {
				buffer := settings.ToRuntimeConfig().GetPrecheckSafetyBuffer()
				if !utils.HasSufficientDiskSpace(probeResult.FileSize, free, buffer) {
					utils.Debug("Lifecycle: insufficient disk for %s (size=%d free=%d buffer=%d)", finalPath, probeResult.FileSize, free, buffer)
					return "", "", types.ErrInsufficientDiskSpace
				}
			}
		}

		// Reserve the working path before dispatch so a concurrent enqueue has to
		// pick a different name instead of truncating this in-flight download.
		if err := reserveWorkingFile(finalPath, finalFilename); err != nil {
			if errors.Is(err, os.ErrExist) {
				if req.Artifact.OnExists == "fail" {
					return "", "", types.ErrDestinationExists
				}
				continue
			}
			return "", "", err
		}

		surgePath := filepath.Join(finalPath, finalFilename) + types.IncompleteSuffix

		cfg, err := mgr.buildDownloadRecord(req, requestID, finalPath, finalFilename, probeResult)
		if err != nil {
			_ = os.Remove(surgePath)
			return "", "", err
		}

		queuedEvent := types.DownloadEvent{Artifact: cfg.Artifact,
			Type:         types.EventQueued,
			DownloadID:   cfg.ID,
			Filename:     finalFilename,
			URL:          req.URL,
			DestPath:     filepath.Join(finalPath, finalFilename),
			Mirrors:      append([]string(nil), req.Mirrors...),
			RateLimit:    cfg.RateLimit,
			RateLimitSet: cfg.RateLimitSet,
			Workers:      cfg.Workers,
			MinChunkSize: cfg.MinChunkSize,
		}
		// A removal of this download must follow its queued publication. This
		// lock is per ID: event backpressure never holds the scheduler lock or
		// prevents operations on other downloads. All paths below return.
		unlock := mgr.lockDownload(cfg.ID)
		defer unlock()

		// Reject duplicates and shutdown before touching persistence or publishing.
		// Persistence runs under the scheduler lock; the queued event is
		// published only after AddWithPreparation returns so Publish
		// backpressure cannot stall the lock, and EventStarted may arrive first.
		accepted, err := mgr.pool.AddWithPreparation(*cfg, func() error {
			if mgr.beforeQueuedPersist != nil {
				mgr.beforeQueuedPersist()
			}
			if err := store.InsertToMasterList(types.DownloadRecord{Artifact: cfg.Artifact,
				ID:           queuedEvent.DownloadID,
				URL:          queuedEvent.URL,
				URLHash:      store.URLHash(queuedEvent.URL),
				DestPath:     queuedEvent.DestPath,
				Filename:     queuedEvent.Filename,
				Mirrors:      append([]string(nil), queuedEvent.Mirrors...),
				Status:       "queued",
				RateLimit:    queuedEvent.RateLimit,
				RateLimitSet: queuedEvent.RateLimitSet,
				Workers:      queuedEvent.Workers,
				MinChunkSize: queuedEvent.MinChunkSize,
			}); err != nil {
				utils.Debug("Lifecycle: Failed to persist queued download synchronously: %v", err)
				return fmt.Errorf("persist queued download: %w", err)
			}
			if len(cfg.Headers) > 0 {
				snapshot := &types.DownloadRecord{Artifact: cfg.Artifact,
					ID:           cfg.ID,
					URL:          cfg.URL,
					DestPath:     queuedEvent.DestPath,
					Filename:     cfg.Filename,
					TotalSize:    cfg.TotalSize,
					Status:       "queued",
					Mirrors:      append([]string(nil), cfg.Mirrors...),
					RateLimit:    cfg.RateLimit,
					RateLimitSet: cfg.RateLimitSet,
					Workers:      cfg.Workers,
					MinChunkSize: cfg.MinChunkSize,
					Headers:      maps.Clone(cfg.Headers),
				}
				if err := store.SaveStateWithOptions(cfg.URL, queuedEvent.DestPath, snapshot, store.SaveStateOptions{SkipFileHash: true}); err != nil {
					if rollbackErr := store.DeleteState(cfg.ID); rollbackErr != nil {
						utils.Debug("Lifecycle: Failed to roll back queued download after header persistence failure: %v", rollbackErr)
					}
					return fmt.Errorf("persist queued download headers: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			_ = os.Remove(surgePath)
			return "", "", err
		}
		if !accepted {
			_ = os.Remove(surgePath)
			return "", "", types.ErrIDExists
		}
		if mgr.eventBus != nil {
			if mgr.beforeQueuedPublish != nil {
				mgr.beforeQueuedPublish()
			}
			_ = mgr.eventBus.Publish(queuedEvent)
			if probeResult.Warning != "" {
				_ = mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventSystem, DownloadID: cfg.ID, Message: probeResult.Warning})
			}
		}

		return cfg.ID, finalFilename, nil
	}

	return "", "", fmt.Errorf("failed to reserve unique working file for %q after %d attempts", req.URL, maxWorkingFileReservationAttempts)
}

// IsNameActive reports whether the configured active-download callback would
// treat the given directory/name pair as an in-flight conflict.
func (mgr *LifecycleManager) IsNameActive(dir, name string) bool {
	return mgr.buildIsNameActive()(dir, name)
}

func (mgr *LifecycleManager) buildDownloadRecord(req *DownloadRequest, requestID string, finalPath string, finalFilename string, probeResult *probing.ProbeResult) (*types.DownloadRecord, error) {
	if mgr.pool == nil {
		return nil, types.ErrPoolNotInit
	}

	settings := mgr.GetSettings()
	id := strings.TrimSpace(requestID)
	if id == "" {
		id = uuid.New().String()
	}

	if st := mgr.pool.GetStatus(id); st != nil {
		return nil, types.ErrIDExists
	}

	state := progress.New(id, 0)
	state.SetDestPath(filepath.Join(finalPath, finalFilename))

	runtime := settings.ToRuntimeConfig()
	workers := max(0, req.Workers)
	if workers > 0 {
		workers = min(workers, runtime.GetMaxConnectionsPerDownload())
		runtime.Workers = workers
	}
	minChunkSize := max(0, req.MinChunkSize)
	if minChunkSize > 0 {
		runtime.MinChunkSize = minChunkSize
	}

	var rateLimit int64
	var rateLimitSet bool
	if settings.Network.DefaultDownloadRateLimit != nil {
		if parsed, err := utils.ParseRateLimitValue(settings.Network.DefaultDownloadRateLimit.Value); err == nil {
			rateLimit = parsed
			rateLimitSet = true
		}
	}

	cfg := types.DownloadRecord{Artifact: req.Artifact,
		URL:                req.URL,
		Mirrors:            req.Mirrors,
		OutputPath:         finalPath,
		ID:                 id,
		Filename:           finalFilename,
		ProgressState:      state,
		Runtime:            runtime,
		Headers:            req.Headers,
		IsExplicitCategory: req.IsExplicitCategory,
		TotalSize:          probeResult.FileSize,
		SupportsRange:      probeResult.SupportsRange,
		RateLimit:          rateLimit,
		RateLimitSet:       rateLimitSet,
		Workers:            workers,
		MinChunkSize:       minChunkSize,
	}

	if mgr.eventBus != nil {
		cfg.ProgressCh = mgr.eventBus.InputCh
	}

	return &cfg, nil
}
