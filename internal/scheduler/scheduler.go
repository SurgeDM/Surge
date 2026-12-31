package scheduler

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// activeDownload tracks a download that's currently running
type activeDownload struct {
	config types.DownloadRecord
	cancel context.CancelFunc
	// running is true while the worker goroutine is executing RunDownload for this config.
	running atomic.Bool
	// done is closed by the worker when it stops (running becomes false).
	// Callers waiting for the worker to exit should select on this channel.
	done chan struct{}
}

// queuedTask wraps a download config with SQS-style visibility and retry state
type queuedTask struct {
	cfg      types.DownloadRecord
	retries  int
	inFlight bool
	retryAt  time.Time
}

type pendingPublication struct {
	eventType types.EventType
	stop      chan struct{}
	done      chan struct{}
	once      sync.Once
}

// Wait outside p.mu so a send that wins the race precedes removal or pause.
func (pub *pendingPublication) stopAndWait() {
	if pub != nil {
		pub.once.Do(func() { close(pub.stop) })
		<-pub.done
	}
}

// Scheduler manages the download workers and tasks.
//
// Lock Ordering:
// If a code path must acquire both the pool's main mutex (p.mu) and a limiter's internal
// mutex (limiter.mu, via limiter.SetRate() or limiter.WaitN()), it MUST acquire p.mu first.
// Examples: Add, SetDownloadRateLimit, SetDefaultDownloadRateLimit.
// Never acquire p.mu while holding a limiter's internal mutex to prevent deadlocks.
type Scheduler struct {
	taskCond       *sync.Cond
	queueOrder     []string
	progressCh     chan<- types.DownloadEvent
	progressDone   chan struct{}                  // closed when progressCh must no longer be sent to
	downloads      map[string]*activeDownload     // Track active downloads for pause/resume
	queued         map[string]*queuedTask         // Track queued downloads
	publishing     map[string]*pendingPublication // Retry and terminal error sends
	finalizing     map[string]struct{}            // nil for standalone schedulers
	mu             sync.RWMutex
	wg             sync.WaitGroup // We use this to wait for all active downloads to pause before exiting the program
	maxDownloads   int
	isShuttingDown bool

	retryTimer           *time.Timer
	retryWakeAt          time.Time
	retryTimerGeneration uint64

	globalLimiter               *transport.RateLimiter
	downloadLimiters            map[string]*transport.RateLimiter
	defaultDownloadRateLimitBps int64
	shutdownOnce                sync.Once

	// Test-only seam for pinning the post-download window: fires after
	// close(ad.done) so Cancel never waits on a parked worker. Single-entry
	// contract: at most one worker may enter an armed instance.
	workerDoneGate atomic.Pointer[func()]
}

// PauseResult reports whether the scheduler handled the pause request.
type PauseResult struct {
	Found        bool
	QueuedConfig *types.DownloadRecord
}

var (
	// gracefulShutdownPauseSoftTimeout controls when we emit a warning that
	// pausing is taking longer than expected. It is intentionally soft; shutdown
	// continues waiting for durable pause persistence.
	gracefulShutdownPauseSoftTimeout = 10 * time.Second
	// gracefulShutdownPausePollInterval controls how often shutdown rechecks pause state.
	gracefulShutdownPausePollInterval = 100 * time.Millisecond
	// gracefulShutdownPauseHardTimeout prevents indefinite shutdown hangs if a worker is stuck.
	gracefulShutdownPauseHardTimeout = 30 * time.Second
	// The timeout/poll interval vars below are kept for graceful-shutdown use only.
	// cancelStopWaitTimeout bounds how long Cancel waits for an active worker to exit.
	cancelStopWaitTimeout = 3 * time.Second
)

func New(progressCh chan<- types.DownloadEvent, maxDownloads int) *Scheduler {
	if maxDownloads < 1 {
		maxDownloads = 3 // Default to 3 if invalid
	}
	pool := &Scheduler{
		progressCh:       progressCh,
		progressDone:     make(chan struct{}),
		downloads:        make(map[string]*activeDownload),
		queued:           make(map[string]*queuedTask),
		publishing:       make(map[string]*pendingPublication),
		maxDownloads:     maxDownloads,
		globalLimiter:    transport.NewRateLimiter(0, 0),
		downloadLimiters: make(map[string]*transport.RateLimiter),
	}
	pool.taskCond = sync.NewCond(&pool.mu)
	for i := 0; i < maxDownloads; i++ {
		go pool.worker()
	}
	return pool
}

// removeQueueOrderLocked removes an ID from queueOrder preserving the order of other elements.
func (p *Scheduler) removeQueueOrderLocked(id string) {
	for i, qid := range p.queueOrder {
		if qid == id {
			p.queueOrder = append(p.queueOrder[:i], p.queueOrder[i+1:]...)
			return
		}
	}
}

// syncConfigFromState syncs Filename, DestPath, and Mirrors from the associated state.
func syncConfigFromState(cfg *types.DownloadRecord) {
	if cfg.ProgressState == nil {
		return
	}
	if fn := progress.CfgProgress(cfg).GetFilename(); fn != "" {
		cfg.Filename = fn
	}
	if dp := progress.CfgProgress(cfg).GetDestPath(); dp != "" {
		cfg.DestPath = dp
	}
	if ms := progress.CfgProgress(cfg).GetMirrors(); len(ms) > 0 {
		var urls []string
		for _, m := range ms {
			urls = append(urls, m.URL)
		}
		cfg.Mirrors = urls
	}
	if _, totalSize, _, _, _, _ := progress.CfgProgress(cfg).GetProgress(); totalSize > 0 {
		cfg.TotalSize = totalSize
	}
}

// resolveDestPath resolves the destination path consistently from config, state, and output bounds.
func resolveDestPath(cfg *types.DownloadRecord) string {
	destPath := cfg.DestPath
	if destPath == "" && cfg.ProgressState != nil {
		destPath = progress.CfgProgress(cfg).GetDestPath()
	}
	if destPath == "" && cfg.OutputPath != "" && cfg.Filename != "" {
		destPath = filepath.Join(cfg.OutputPath, cfg.Filename)
	}
	if destPath == "" {
		destPath = cfg.OutputPath // default fallback
	}
	return destPath
}

// Add queues cfg and reports whether it was accepted: an ID is owned by at
// most one queued or active entry at a time, so a same-ID add or one racing
// the shutdown sweep is refused. The caller (LifecycleManager) is responsible
// for emitting lifecycle events (e.g. DownloadQueuedMsg).
func (p *Scheduler) Add(cfg types.DownloadRecord) bool {
	accepted, _ := p.AddWithPreparation(cfg, nil)
	return accepted
}

// AddWithPreparation checks admission before preparing persistence and events,
// then makes the task runnable. prepare runs under the scheduler lock and must
// not call scheduler methods. If it fails, no task is queued.
func (p *Scheduler) AddWithPreparation(cfg types.DownloadRecord, prepare func() error) (bool, error) {
	return p.addPrepared(cfg, prepare, nil)
}

// AddWithBeforeStart reserves admission, then runs beforeStart without holding
// the scheduler mutex. Workers cannot start this task until the callback returns.
// Cancellation or shutdown during the callback prevents the task from starting.
func (p *Scheduler) AddWithBeforeStart(cfg types.DownloadRecord, beforeStart func() error) (bool, error) {
	return p.addPrepared(cfg, nil, beforeStart)
}

func (p *Scheduler) addPrepared(cfg types.DownloadRecord, prepare, beforeStart func() error) (bool, error) {
	if cfg.ProgressCh == nil {
		cfg.ProgressCh = p.progressCh
	}
	p.mu.Lock()
	if p.isShuttingDown {
		p.mu.Unlock()
		utils.Debug("Scheduler: Add refused for %s: shutting down", cfg.ID)
		return false, nil
	}
	// A queued entry owns the ID even while inFlight — the claiming worker
	// settles its wait-group count itself.
	if _, exists := p.queued[cfg.ID]; exists {
		p.mu.Unlock()
		utils.Debug("Scheduler: Add refused for %s: ID already queued", cfg.ID)
		return false, nil
	}
	if _, exists := p.downloads[cfg.ID]; exists {
		p.mu.Unlock()
		utils.Debug("Scheduler: Add refused for %s: ID already active", cfg.ID)
		return false, nil
	}
	if _, exists := p.finalizing[cfg.ID]; exists || p.publishing[cfg.ID] != nil {
		p.mu.Unlock()
		utils.Debug("Scheduler: Add refused for %s: ID still finalizing", cfg.ID)
		return false, nil
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			p.mu.Unlock()
			return false, err
		}
	}
	p.ensureLimiterForConfigLocked(&cfg)
	qt := &queuedTask{cfg: cfg, inFlight: beforeStart != nil}
	p.queued[cfg.ID] = qt
	p.queueOrder = append(p.queueOrder, cfg.ID)
	p.wg.Add(1)
	if beforeStart != nil {
		p.mu.Unlock()
		err := beforeStart()
		p.mu.Lock()
		if p.queued[cfg.ID] != qt {
			// Pause, cancellation, or shutdown removed the reservation. As with an
			// in-flight worker, the callback owner settles its own wait-group count.
			p.mu.Unlock()
			p.wg.Done()
			return false, err
		}
		if err != nil {
			delete(p.queued, cfg.ID)
			p.removeQueueOrderLocked(cfg.ID)
			delete(p.downloadLimiters, cfg.ID)
			p.mu.Unlock()
			p.wg.Done()
			return false, err
		}
		qt.inFlight = false
	}
	p.taskCond.Signal()
	p.mu.Unlock()
	return true, nil
}

func (p *Scheduler) ensureLimiterForConfigLocked(cfg *types.DownloadRecord) {
	if cfg == nil || cfg.ID == "" {
		return
	}

	if p.globalLimiter == nil {
		p.globalLimiter = transport.NewRateLimiter(0, 0)
	}
	if p.downloadLimiters == nil {
		p.downloadLimiters = make(map[string]*transport.RateLimiter)
	}

	// If state already carries an explicit rate, prefer it over cfg default.
	if cfg.ProgressState != nil {
		if stateRate, stateSet := progress.CfgProgress(cfg).GetRateLimit(); stateSet {
			cfg.RateLimit = stateRate
			cfg.RateLimitSet = true
		}
	}

	rate := cfg.RateLimit
	if !cfg.RateLimitSet {
		rate = p.defaultDownloadRateLimitBps
		cfg.RateLimit = rate
	}
	if cfg.ProgressState != nil {
		progress.CfgProgress(cfg).SetRateLimit(rate, cfg.RateLimitSet)
	}

	limiter := p.downloadLimiters[cfg.ID]
	if limiter == nil {
		limiter = transport.NewRateLimiter(rate, rateLimiterBurst(rate))
		p.downloadLimiters[cfg.ID] = limiter
	} else {
		limiter.SetRate(rate, rateLimiterBurst(rate))
	}

	if cfg.Limiter == nil {
		cfg.Limiter = transport.NewMultiLimiter(p.globalLimiter, limiter)
	}
}

func rateLimiterBurst(rate int64) int64 {
	if rate <= 0 {
		return 0
	}
	return rate
}

// HasDownload reports whether a download with the given URL is currently active or queued in the pool.
func (p *Scheduler) HasDownload(url string) bool {
	p.mu.RLock()
	for _, ad := range p.downloads {
		if ad.config.URL == url {
			p.mu.RUnlock()
			return true
		}
	}
	for _, qd := range p.queued {
		if qd.cfg.URL == url {
			p.mu.RUnlock()
			return true
		}
	}
	p.mu.RUnlock()

	return false
}

// TrackFinalization keeps transfers pending until the lifecycle worker settles
// their artifact. Standalone scheduler callers do not have a lifecycle worker.
func (p *Scheduler) TrackFinalization() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finalizing == nil {
		p.finalizing = make(map[string]struct{})
	}
}

func (p *Scheduler) beginFinalization(id string, owner *activeDownload) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finalizing == nil {
		return false, nil
	}
	if p.downloads[id] != owner {
		return false, context.Canceled
	}
	p.finalizing[id] = struct{}{}
	return true, nil
}

func (p *Scheduler) FinishFinalization(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.finalizing, id)
}

func (p *Scheduler) IsFinalizing(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, pending := p.finalizing[id]
	return pending
}

// ActiveCount returns the number of queued, transferring or finalizing jobs.
func (p *Scheduler) ActiveCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()

	count := len(p.finalizing)
	for id, ad := range p.downloads {
		if _, pending := p.finalizing[id]; pending {
			continue
		}
		state := progress.CfgProgress(&ad.config)
		if ad.running.Load() || (state != nil && !state.Done.Load() && !state.IsPaused()) {
			count++
		}
	}
	// Also count queued
	count += len(p.queued)
	return count
}

// GetAll returns all active download configs (for listing)
func (p *Scheduler) GetAll() []types.DownloadRecord {
	p.mu.RLock()
	defer p.mu.RUnlock()

	configs := make([]types.DownloadRecord, 0, len(p.downloads)+len(p.queued))
	for _, ad := range p.downloads {
		cfg := ad.config
		cfg.Limiter = nil
		syncConfigFromState(&cfg)
		configs = append(configs, cfg)
	}
	for _, id := range p.queueOrder {
		if qd, ok := p.queued[id]; ok {
			cfg := qd.cfg
			cfg.Limiter = nil
			configs = append(configs, cfg)
		}
	}
	return configs
}

// RunningTransfer is the state needed for progress reporting.
type RunningTransfer struct {
	ID       string
	Progress *progress.DownloadProgress
}

// RunningTransfers snapshots progress sources without copying queued records.
func (p *Scheduler) RunningTransfers() []RunningTransfer {
	p.mu.RLock()
	defer p.mu.RUnlock()

	transfers := make([]RunningTransfer, 0, min(len(p.downloads), p.maxDownloads))
	for id, active := range p.downloads {
		if active.running.Load() {
			if state := progress.CfgProgress(&active.config); state != nil {
				transfers = append(transfers, RunningTransfer{ID: id, Progress: state})
			}
		}
	}
	return transfers
}

// Pause pauses a specific download by ID. A queued download is removed before a
// worker can start it; an in-flight worker will observe its removal and balance
// the wait group itself. No lifecycle events are emitted by the scheduler.
func (p *Scheduler) Pause(downloadID string) PauseResult {
	p.mu.Lock()
	pub := p.publishing[downloadID]
	if queued, exists := p.queued[downloadID]; exists {
		queuedConfig := queued.cfg
		if queuedConfig.ProgressState != nil {
			state := progress.CfgProgress(&queuedConfig)
			queuedConfig.Downloaded, _, _, _, _, _ = state.GetProgress()
			queuedConfig.RateLimit, queuedConfig.RateLimitSet = state.GetRateLimit()
		}
		queuedConfig.Limiter = nil

		delete(p.queued, downloadID)
		p.removeQueueOrderLocked(downloadID)
		delete(p.downloadLimiters, downloadID)
		inFlight := queued.inFlight
		p.mu.Unlock()

		pub.stopAndWait()
		if !inFlight {
			p.wg.Done()
		}
		return PauseResult{Found: true, QueuedConfig: &queuedConfig}
	}

	ad, exists := p.downloads[downloadID]
	var configTotal int64
	if exists && ad != nil {
		configTotal = ad.config.TotalSize
	}
	p.mu.Unlock()

	if !exists || ad == nil {
		// A terminal error may carry the only copy of the resume snapshot.
		// Let it finish and prevent the caller from synthesizing a pause.
		if pub != nil && pub.eventType == types.EventError {
			<-pub.done
			return PauseResult{Found: true}
		}
		pub.stopAndWait()
		return PauseResult{}
	}

	// Set paused flag and cancel context
	if ad.config.ProgressState != nil {
		prog := progress.CfgProgress(&ad.config)

		// Completion boundary guard: if done or verified progress reached positive total, no-op return true.
		if prog.Done.Load() {
			return PauseResult{Found: true}
		}
		total := prog.Bytes.TotalSize.Load()
		if total <= 0 {
			total = configTotal
		}
		if total > 0 && prog.Bytes.VerifiedProgress.Load() >= total && !prog.Verifying.Load() {
			return PauseResult{Found: true}
		}

		// Idempotency: If already paused, do nothing.
		if prog.IsPaused() {
			return PauseResult{Found: true}
		}
		// If transition is already in progress, still ensure worker context is canceled.
		if prog.IsPausing() {
			if ad.cancel != nil {
				ad.cancel()
			}
			return PauseResult{Found: true}
		}
		prog.SetPausing(true) // Mark as transitioning to pause
		prog.Pause()
	}
	// Always cancel worker context as a safety net (single downloader does not set state cancel itself).
	if ad.cancel != nil {
		ad.cancel()
	}

	// Send pause message is now exclusively handled by worker return paths
	// to ensure fully synchronized byte counts.
	return PauseResult{Found: true}
}

// SetGlobalRateLimit updates the global rate limiter (bytes/sec). Use 0 to disable.
func (p *Scheduler) SetGlobalRateLimit(rate int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.globalLimiter == nil {
		p.globalLimiter = transport.NewRateLimiter(0, 0)
	}
	// All per-download MultiLimiters hold a pointer to this globalLimiter,
	// so updating the rate here propagates to all active downloads instantly.
	p.globalLimiter.SetRate(rate, rateLimiterBurst(rate))
}

// GlobalRateLimit returns the active global limit in bytes per second.
func (p *Scheduler) GlobalRateLimit() int64 {
	p.mu.RLock()
	limiter := p.globalLimiter
	p.mu.RUnlock()
	if limiter == nil {
		return 0
	}
	return limiter.Rate()
}

// SetDefaultDownloadRateLimit updates the default per-download rate limit (bytes/sec).
func (p *Scheduler) SetDefaultDownloadRateLimit(rate int64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.defaultDownloadRateLimitBps = rate
	if p.downloadLimiters == nil {
		p.downloadLimiters = make(map[string]*transport.RateLimiter)
	}

	for _, id := range p.queueOrder {
		if qd, ok := p.queued[id]; ok {
			cfg := qd.cfg
			if cfg.RateLimitSet {
				continue
			}
			cfg.RateLimit = rate
			qd.cfg = cfg
			if cfg.ProgressState != nil {
				progress.CfgProgress(&cfg).SetRateLimit(rate, false)
			}
			limiter := p.downloadLimiters[id]
			if limiter == nil {
				p.downloadLimiters[id] = transport.NewRateLimiter(rate, rateLimiterBurst(rate))
			} else {
				limiter.SetRate(rate, rateLimiterBurst(rate))
			}
		}
	}
	for id, ad := range p.downloads {
		if ad.config.RateLimitSet {
			continue
		}
		ad.config.RateLimit = rate
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).SetRateLimit(rate, false)
		}
		limiter := p.downloadLimiters[id]
		if limiter == nil {
			// Note: ensureLimiterForConfigLocked guarantees all active/queued downloads have a limiter.
			// This nil branch is defensive and should be unreachable in practice.
			p.downloadLimiters[id] = transport.NewRateLimiter(rate, rateLimiterBurst(rate))
		} else {
			limiter.SetRate(rate, rateLimiterBurst(rate))
		}
	}
}

// SetDownloadRateLimit updates a specific download's rate limit (bytes/sec).
func (p *Scheduler) SetDownloadRateLimit(downloadID string, rate int64) bool {
	if downloadID == "" {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	found := false
	if ad, ok := p.downloads[downloadID]; ok {
		ad.config.RateLimit = rate
		ad.config.RateLimitSet = true
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).SetRateLimit(rate, true)
		}
		found = true
	}
	if qt, ok := p.queued[downloadID]; ok {
		qt.cfg.RateLimit = rate
		qt.cfg.RateLimitSet = true
		if qt.cfg.ProgressState != nil {
			progress.CfgProgress(&qt.cfg).SetRateLimit(rate, true)
		}
		found = true
	}

	if !found {
		return false
	}

	if p.downloadLimiters == nil {
		p.downloadLimiters = make(map[string]*transport.RateLimiter)
	}
	limiter := p.downloadLimiters[downloadID]
	if limiter == nil {
		p.downloadLimiters[downloadID] = transport.NewRateLimiter(rate, rateLimiterBurst(rate))
	} else {
		limiter.SetRate(rate, rateLimiterBurst(rate))
	}
	return true
}

// ClearDownloadRateLimit removes a specific download's override so it inherits the current default.
func (p *Scheduler) ClearDownloadRateLimit(downloadID string) bool {
	if downloadID == "" {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	defaultRate := p.defaultDownloadRateLimitBps

	found := false
	if ad, ok := p.downloads[downloadID]; ok {
		ad.config.RateLimit = defaultRate
		ad.config.RateLimitSet = false
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).SetRateLimit(defaultRate, false)
		}
		found = true
	}
	if qt, ok := p.queued[downloadID]; ok {
		qt.cfg.RateLimit = defaultRate
		qt.cfg.RateLimitSet = false
		if qt.cfg.ProgressState != nil {
			progress.CfgProgress(&qt.cfg).SetRateLimit(defaultRate, false)
		}
		found = true
	}

	if !found {
		return false
	}

	if p.downloadLimiters == nil {
		p.downloadLimiters = make(map[string]*transport.RateLimiter)
	}
	limiter := p.downloadLimiters[downloadID]
	if limiter == nil {
		p.downloadLimiters[downloadID] = transport.NewRateLimiter(defaultRate, rateLimiterBurst(defaultRate))
	} else {
		limiter.SetRate(defaultRate, rateLimiterBurst(defaultRate))
	}
	return true
}

// PauseAll pauses all active downloads (for graceful shutdown)
func (p *Scheduler) PauseAll() {
	p.mu.RLock()
	ids := make([]string, 0, len(p.downloads)) // This stores the uuids of the downloads to be paused
	for id, ad := range p.downloads {
		// Only pause downloads that are actually active (not already paused or done or pausing)
		if ad != nil && ad.config.ProgressState != nil && !progress.CfgProgress(&ad.config).IsPaused() && !progress.CfgProgress(&ad.config).Done.Load() && !progress.CfgProgress(&ad.config).IsPausing() {
			ids = append(ids, id)
		}
	}
	p.mu.RUnlock()

	for _, id := range ids {
		p.Pause(id)
	}
}

// Cancel cancels and removes a download by ID. Returns metadata about what was
// removed so the caller (LifecycleManager) can emit events and handle cleanup.
// No events are emitted by the pool itself.
func (p *Scheduler) Cancel(downloadID string) types.CancelResult {
	p.mu.Lock()
	ad, activeExists := p.downloads[downloadID]
	qCfg, queuedExists := p.queued[downloadID]
	var queuedCfg types.DownloadRecord
	if queuedExists {
		queuedCfg = qCfg.cfg
	}
	if activeExists {
		delete(p.downloads, downloadID)
	}

	var droppedQueued bool
	if queuedExists {
		delete(p.queued, downloadID)
		p.removeQueueOrderLocked(downloadID)
		if !qCfg.inFlight {
			droppedQueued = true
		}
	}
	if activeExists || queuedExists {
		delete(p.downloadLimiters, downloadID)
	}
	pub := p.publishing[downloadID]
	p.mu.Unlock()

	pub.stopAndWait()
	if droppedQueued {
		p.wg.Done()
	}

	if !activeExists && !queuedExists {
		return types.CancelResult{}
	}

	result := types.CancelResult{Found: true, WasQueued: queuedExists && !activeExists}

	if activeExists && ad != nil {
		result.Filename = ad.config.Filename
		result.DestPath = resolveDestPath(&ad.config)
		result.Completed = ad.config.ProgressState != nil && progress.CfgProgress(&ad.config).Done.Load()

		// Cancel the context to stop workers
		if ad.cancel != nil {
			ad.cancel()
		}

		// Best effort: wait for worker to exit so delete cleanup doesn't race with
		// downloader startup that can recreate the .surge file after removal.
		if ad.running.Load() {
			deadline := time.NewTimer(cancelStopWaitTimeout)
			select {
			case <-ad.done:
			case <-deadline.C:
			}
			deadline.Stop()
		}

		// Mark as done to stop polling
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).Done.Store(true)
		}
	} else if queuedExists {
		result.Filename = queuedCfg.Filename
		result.DestPath = resolveDestPath(&queuedCfg)
	}

	return result
}

// ExtractPausedConfig atomically removes a paused download from the pool and returns
// its config (with state cleared for re-enqueue) so the LifecycleManager can resume it.
// Returns nil if the download is not found, not paused, or still transitioning (pausing).
func (p *Scheduler) ExtractPausedConfig(downloadID string) *types.DownloadRecord {
	p.mu.Lock()
	ad, exists := p.downloads[downloadID]
	if !exists || ad == nil {
		p.mu.Unlock()
		return nil
	}

	// Cannot extract if still pausing or not actually paused
	if ad.config.ProgressState == nil || !progress.CfgProgress(&ad.config).IsPaused() || progress.CfgProgress(&ad.config).IsPausing() {
		p.mu.Unlock()
		return nil
	}

	// Sync latest filename/path/mirrors from live state before handing off
	syncConfigFromState(&ad.config)

	cfg := ad.config
	delete(p.downloads, downloadID)
	delete(p.downloadLimiters, downloadID)
	p.mu.Unlock()

	cfg.Limiter = nil
	if cfg.ProgressState != nil {
		progress.CfgProgress(&cfg).Resume()
	}
	return &cfg
}

// UpdateURL updates the in-memory URL of a download by ID.
// The caller (LifecycleManager) is responsible for persisting the change to the DB.
// It fails if the download is actively downloading (not paused or errored).
func (p *Scheduler) UpdateURL(downloadID string, newURL string) error {
	p.mu.Lock()
	ad, exists := p.downloads[downloadID]
	_, qExists := p.queued[downloadID]

	if qExists {
		p.mu.Unlock()
		return types.ErrQueuedUpdate
	}

	if exists && ad != nil {
		if ad.config.ProgressState != nil && !progress.CfgProgress(&ad.config).IsPaused() {
			if ad.running.Load() {
				p.mu.Unlock()
				return types.ErrActiveUpdate
			}
		}
		ad.config.URL = newURL
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).SetURL(newURL)
		}
	}
	p.mu.Unlock()

	return nil
}

func (p *Scheduler) armRetryTimerLocked(earliest time.Time) {
	if earliest.IsZero() {
		if p.retryTimer != nil {
			p.retryTimer.Stop()
			p.retryTimer = nil
		}
		p.retryWakeAt = time.Time{}
		return
	}

	if !p.retryWakeAt.IsZero() && p.retryWakeAt.Equal(earliest) {
		return
	}

	if p.retryTimer != nil {
		p.retryTimer.Stop()
	}

	p.retryTimerGeneration++
	gen := p.retryTimerGeneration
	p.retryWakeAt = earliest

	delay := time.Until(earliest)
	if delay < 0 {
		delay = 0
	}

	p.retryTimer = time.AfterFunc(delay, func() {
		p.mu.Lock()
		defer p.mu.Unlock()

		if p.isShuttingDown || gen != p.retryTimerGeneration || !p.retryWakeAt.Equal(earliest) {
			return
		}

		p.retryWakeAt = time.Time{}
		p.retryTimer = nil
		p.taskCond.Broadcast()
	})
}

// waitForTask claims the next eligible queued task with inFlight set. The
// caller must re-verify p.queued still holds this exact task: a removal
// plus same-ID re-add is indistinguishable by ID.
func (p *Scheduler) waitForTask() *queuedTask {
	p.mu.Lock()
	defer p.mu.Unlock()

	for {
		if p.isShuttingDown {
			return nil
		}
		now := time.Now()
		var earliestPending time.Time

		for _, id := range p.queueOrder {
			if qt, ok := p.queued[id]; ok && !qt.inFlight {
				if qt.retryAt.IsZero() || !now.Before(qt.retryAt) {
					qt.inFlight = true
					return qt
				}
				if earliestPending.IsZero() || qt.retryAt.Before(earliestPending) {
					earliestPending = qt.retryAt
				}
			}
		}

		p.armRetryTimerLocked(earliestPending)
		p.taskCond.Wait()
	}
}

// publishFailureLocked keeps the ID reserved while sending outside p.mu.
// Both retry and terminal failures must be visible to Cancel and Pause even
// after the active download is gone. Returns with p.mu held.
func (p *Scheduler) publishFailureLocked(ch chan<- types.DownloadEvent, event types.DownloadEvent) {
	if ch == nil {
		return
	}
	pub := &pendingPublication{eventType: event.Type, stop: make(chan struct{}), done: make(chan struct{})}
	p.publishing[event.DownloadID] = pub
	p.mu.Unlock()
	sendProgressUntil(ch, event, p.progressDone, pub.stop)
	p.mu.Lock()
	delete(p.publishing, event.DownloadID)
	close(pub.done)
}

func (p *Scheduler) worker() {
	for {
		qt := p.waitForTask()
		if qt == nil {
			return
		}

		// Create cancellable context
		ctx, cancel := context.WithCancel(context.Background())

		p.mu.Lock()
		// qt.cfg is rewritten wholesale under p.mu elsewhere; read the ID in the lock.
		id := qt.cfg.ID
		// A same-ID entry is a replacement this claim must not adopt.
		if qtNow, stillQueued := p.queued[id]; !stillQueued || qtNow != qt {
			p.mu.Unlock()
			cancel()
			p.wg.Done()
			continue
		}

		// A same-ID active entry registered during the claim window owns the
		// ID; void this claim and drop its queued entry so it cannot linger.
		if _, occupied := p.downloads[id]; occupied {
			delete(p.queued, id)
			p.removeQueueOrderLocked(id)
			p.mu.Unlock()
			cancel()
			p.wg.Done()
			utils.Debug("Scheduler: claim for %s dropped: ID already has an active download", id)
			continue
		}

		// Ensure Runtime is initialized before exposing to GetAll
		if qt.cfg.Runtime == nil {
			qt.cfg.Runtime = types.DefaultRuntimeConfig()
		}

		// Register active download
		ad := &activeDownload{
			config: qt.cfg,
			cancel: cancel,
			done:   make(chan struct{}),
		}
		if ad.config.ProgressState != nil {
			progress.CfgProgress(&ad.config).SetCancelFunc(cancel)
		}
		ad.running.Store(true)

		ad.config = qt.cfg
		delete(p.queued, id)
		p.removeQueueOrderLocked(id)
		p.downloads[id] = ad

		// Make a local copy for RunDownload to mutate safely
		localCfg := ad.config
		p.mu.Unlock()

		err := runDownload(ctx, &localCfg, func(id string) (bool, error) {
			return p.beginFinalization(id, ad)
		})
		if errors.Is(err, errCompletionUndelivered) {
			// Ingress never accepted this event, so no lifecycle worker can clear it.
			utils.Debug("Scheduler: %s: %v", localCfg.ID, err)
			p.FinishFinalization(localCfg.ID)
		}
		ad.running.Store(false)
		close(ad.done) // unblock any Cancel caller waiting for this worker to exit

		if g := p.workerDoneGate.Load(); g != nil {
			(*g)()
		}

		// Sync mutated fields back only into a slot this worker still owns.
		p.mu.Lock()
		if p.downloads[localCfg.ID] == ad {
			ad.config.TotalSize = localCfg.TotalSize
			ad.config.SupportsRange = localCfg.SupportsRange
			ad.config.Runtime = localCfg.Runtime
		}
		p.mu.Unlock()

		// Outcome priority:
		// 1. If err == nil (successful download): Clear stale pause, mark Done, remove from downloads.
		// 2. If paused (ErrPaused or pause requested with cancel): Keep in downloads for potential resume.
		// 3. If other error: Retry or emit EventError.

		isPaused := localCfg.ProgressState != nil && progress.CfgProgress(&localCfg).IsPaused()

		// Clear "Pausing" transition state now that worker has exited
		if localCfg.ProgressState != nil {
			progress.CfgProgress(&localCfg).SetPausing(false)
		}

		// A clean pause outcome only occurs on typed ErrPaused or when a pause was requested
		// and the download terminated due to context cancellation.
		isPauseResult := errors.Is(err, types.ErrPaused) || (isPaused && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)))

		if err == nil {
			// Physical success takes precedence over late-arriving pause signals.
			// Clear any stale paused flag, mark Done, and remove from tracking maps.
			if localCfg.ProgressState != nil {
				prog := progress.CfgProgress(&localCfg)
				prog.Paused.Store(false)
				prog.Done.Store(true)
			}
			p.mu.Lock()
			// A same-ID replacement registered after our claim keeps its slot.
			if p.downloads[localCfg.ID] == ad {
				delete(p.downloads, localCfg.ID)
				delete(p.downloadLimiters, localCfg.ID)
			}
			p.mu.Unlock()
		} else if isPauseResult {
			utils.Debug("Scheduler: Download %s paused cleanly", localCfg.ID)
			sendPausedFallback(localCfg.ProgressCh, &localCfg, err, p.progressDone)
		} else {
			p.mu.Lock()
			// Cancel can remove the worker after the transfer fails. Only the
			// current owner may retry or publish a failure for this ID.
			if _, queued := p.queued[id]; p.downloads[id] != ad || queued {
				p.wg.Done()
				p.taskCond.Broadcast()
				p.mu.Unlock()
				continue
			}
			delete(p.downloads, id)

			if shouldRetryFailedDownload(p.isShuttingDown, err, qt.retries) {
				qt.retries++
				retryDelay := time.Second * time.Duration(qt.retries)
				qt.retryAt = time.Now().Add(retryDelay)
				qt.inFlight = true // Keep in-flight while sending progress outside lock
				qt.cfg = localCfg
				p.queued[localCfg.ID] = qt

				p.removeQueueOrderLocked(localCfg.ID)
				p.queueOrder = append(p.queueOrder, localCfg.ID)

				p.publishFailureLocked(localCfg.ProgressCh, types.DownloadEvent{
					Type:         types.EventQueued,
					DownloadID:   localCfg.ID,
					Filename:     localCfg.Filename,
					URL:          localCfg.URL,
					DestPath:     localCfg.DestPath,
					Mirrors:      localCfg.Mirrors,
					RateLimit:    localCfg.RateLimit,
					RateLimitSet: localCfg.RateLimitSet,
					Workers:      localCfg.Runtime.GetWorkers(),
					MinChunkSize: localCfg.Runtime.GetMinChunkSize(),
				})

				// The entry must still be this task, not a same-ID replacement.
				if current, ok := p.queued[localCfg.ID]; ok && current == qt {
					qt.inFlight = false

					now := time.Now()
					var earliestPending time.Time
					for _, qid := range p.queueOrder {
						if t, ok := p.queued[qid]; ok && !t.inFlight && !t.retryAt.IsZero() {
							if t.retryAt.After(now) {
								if earliestPending.IsZero() || t.retryAt.Before(earliestPending) {
									earliestPending = t.retryAt
								}
							}
						}
					}
					p.armRetryTimerLocked(earliestPending)
				} else {
					// GracefulShutdown or Cancel removed it while we were unlocked.
					// Since we were in-flight, they didn't decrement wg, so we must.
					p.wg.Done()
				}
				p.taskCond.Broadcast()
				p.mu.Unlock()
				continue
			}

			// All retries exhausted (or error is permanent/canceled): collect event
			// metadata under the lock, then send outside it so a full progress
			// channel cannot block the scheduler mutex.
			// A transport timeout can match DeadlineExceeded while the worker context is still live.
			isCancel := ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
			var errEvent *types.DownloadEvent
			if !isCancel && localCfg.ProgressCh != nil {
				var finalDestPath string
				var finalFilename string
				if localCfg.ProgressState != nil {
					p := progress.CfgProgress(&localCfg)
					finalDestPath = p.GetDestPath()
					finalFilename = p.GetFilename()
				}
				if finalDestPath == "" {
					finalDestPath = resolveDestPath(&localCfg)
				}
				if finalFilename == "" {
					finalFilename = localCfg.Filename
				}
				errEvent = &types.DownloadEvent{Artifact: localCfg.Artifact,
					Type:       types.EventError,
					DownloadID: localCfg.ID,
					Filename:   finalFilename,
					DestPath:   finalDestPath,
					Err:        err,
				}
				if localCfg.ProgressState != nil {
					errEvent.Downloaded = progress.CfgProgress(&localCfg).Bytes.Downloaded.Load()
					if pending := progress.CfgProgress(&localCfg).TakePendingResumeState(); pending != nil {
						errEvent.State = pending
						if pending.Downloaded > 0 {
							errEvent.Downloaded = pending.Downloaded
						}
					}
				}
			}

			if !isCancel && localCfg.ProgressState != nil {
				progress.CfgProgress(&localCfg).SetError(err)
			}
			delete(p.downloadLimiters, id)
			if errEvent != nil {
				p.publishFailureLocked(localCfg.ProgressCh, *errEvent)
			}
			p.mu.Unlock()
		}
		// If paused, we keep it in downloads map for potential resume
		p.wg.Done()
	}
}

func sendPausedFallback(ch chan<- types.DownloadEvent, cfg *types.DownloadRecord, runErr error, doneCh <-chan struct{}) {
	if ch == nil || cfg == nil {
		return
	}

	var pending *types.DownloadRecord
	var downloaded int64
	rateLimit, rateLimitSet := cfg.RateLimit, cfg.RateLimitSet
	if cfg.ProgressState != nil {
		state := progress.CfgProgress(cfg)
		pending = state.TakePendingResumeState()
		downloaded = state.Bytes.Downloaded.Load()
		rateLimit, rateLimitSet = state.GetRateLimit()
	}
	// A nil error (or typed ErrPaused) and no pending snapshot means the
	// concurrent downloader already queued EventPaused and consumed the delivery handshake.
	if (runErr == nil || errors.Is(runErr, types.ErrPaused)) && pending == nil {
		return
	}

	event := types.DownloadEvent{
		Type:         types.EventPaused,
		DownloadID:   cfg.ID,
		Filename:     cfg.Filename,
		Downloaded:   downloaded,
		State:        pending,
		RateLimit:    rateLimit,
		RateLimitSet: rateLimitSet,
	}
	if cfg.Runtime != nil {
		event.Workers = cfg.Runtime.GetWorkers()
		event.MinChunkSize = cfg.Runtime.GetMinChunkSize()
	}
	if pending != nil {
		event.Downloaded = pending.Downloaded
		event.DestPath = pending.DestPath
		if pending.Filename != "" {
			event.Filename = pending.Filename
		}
	}
	safeSendProgress(ch, event, doneCh)
}

// shouldRetryFailedDownload reports whether a failed download should be
// requeued for another attempt. Cancel, deadline, permanent HTTP, and
// disk-full errors are excluded — retrying them is pointless.
func shouldRetryFailedDownload(isShuttingDown bool, err error, retries int) bool {
	if isShuttingDown || errors.Is(err, errCompletionUndelivered) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, types.ErrIntegrityMismatch) || errors.Is(err, types.ErrDestinationExists) || errors.Is(err, types.ErrCompleted) {
		return false
	}
	if types.IsPermanentHTTPError(err) {
		return false
	}
	if errors.Is(err, types.ErrRetryBudgetExceeded) {
		return false
	}
	if types.IsInsufficientDiskSpace(err) {
		return false
	}
	return retries < 10
}

// GetStatus returns the status of an active download
func (p *Scheduler) GetStatus(id string) *types.DownloadStatus {
	var adURL, adFilename, adDestPath string
	var adRateLimitBps int64
	var adRateLimitSet bool
	var adState *progress.DownloadProgress
	var capacity int
	var retryAt time.Time
	var queuedCfg types.DownloadRecord

	p.mu.RLock()
	ad, exists := p.downloads[id]
	qCfg, qExists := p.queued[id]
	if qExists {
		queuedCfg = qCfg.cfg
		retryAt = qCfg.retryAt
	}
	if exists {
		if ad.config.Runtime != nil {
			capacity = ad.config.Runtime.GetMaxConnectionsPerDownload()
		}
		adURL = ad.config.URL
		adFilename = ad.config.Filename
		adDestPath = ad.config.DestPath
		adRateLimitBps = ad.config.RateLimit
		adRateLimitSet = ad.config.RateLimitSet
		adState = progress.CfgProgress(&ad.config)
	}
	p.mu.RUnlock()

	if !exists && !qExists {
		return nil
	}

	if qExists {
		phase := "queued"
		if retryAt.After(time.Now()) {
			phase = "retrying"
		}
		return &types.DownloadStatus{Phase: phase,
			ID:           id,
			URL:          queuedCfg.URL,
			Filename:     queuedCfg.Filename,
			DestPath:     resolveDestPath(&queuedCfg),
			Status:       "queued",
			Downloaded:   0,
			TotalSize:    0, // Metadata not yet fetched
			RateLimit:    queuedCfg.RateLimit,
			RateLimitSet: queuedCfg.RateLimitSet,
		}
	}

	state := adState
	if state == nil {
		return nil
	}

	// Use state filename/destpath if available (thread-safe)
	filename := adFilename
	if str := state.GetFilename(); str != "" {
		filename = str
	}

	// Calculate progress and speed (thread-safe)
	downloaded, totalSize, _, sessionElapsed, connections, sessionStart := state.GetProgress()

	status := &types.DownloadStatus{MaxConnections: capacity, Connections: int(connections),
		ID:           id,
		URL:          adURL,
		Filename:     filename,
		TotalSize:    totalSize,
		Downloaded:   downloaded,
		Status:       "downloading",
		RateLimit:    adRateLimitBps,
		RateLimitSet: adRateLimitSet,
	}
	if dp := state.GetDestPath(); dp != "" {
		status.DestPath = dp
	} else {
		status.DestPath = adDestPath
	}

	if state.Verifying.Load() {
		status.Status = "verifying"
	}
	if state.IsPausing() {
		status.Status = "pausing"
	} else if state.IsPaused() {
		status.Status = "paused"
	} else if state.Done.Load() {
		status.Status = "completed"
	}

	if err := state.GetError(); err != nil {
		status.Status = "error"
		status.Error = err.Error()
	}

	// Calculate progress
	if status.TotalSize > 0 {
		status.Progress = float64(status.Downloaded) * 100 / float64(status.TotalSize)
	}

	// Calculate speed (bytes/s) only for active downloads.
	if status.Status == "downloading" {
		sessionDownloaded := downloaded - sessionStart
		if sessionElapsed.Seconds() > 0 && sessionDownloaded > 0 {
			bytesPerSec := float64(sessionDownloaded) / sessionElapsed.Seconds()
			status.Speed = bytesPerSec
		}
	}

	return status
}

// GracefulShutdown pauses all downloads and waits for them to save state
func (p *Scheduler) GracefulShutdown() {
	p.shutdownOnce.Do(func() {
		p.PauseAll()

		// Discard all queued-but-not-yet-started downloads so that idle workers
		// do not pick them up and begin downloading after shutdown is initiated.
		// Workers already guard against this with the p.queued check at loop entry,
		// so clearing the map here is sufficient; draining taskChan is belt-and-suspenders.
		p.mu.Lock()
		p.armRetryTimerLocked(time.Time{})
		for id, qt := range p.queued {
			delete(p.queued, id)
			if !qt.inFlight {
				p.wg.Done()
			}
		}
		p.queueOrder = nil
		p.isShuttingDown = true
		p.taskCond.Broadcast()
		p.mu.Unlock()

		// Wait for any downloads in "Pausing" state to finish transitioning
		// This ensures we don't exit while a database write is pending/active
		ticker := time.NewTicker(gracefulShutdownPausePollInterval)
		defer ticker.Stop()
		start := time.Now()
		warned := false

		for {
			p.mu.Lock()
			stillPausing := false
			for _, ad := range p.downloads {
				if ad.config.ProgressState != nil && progress.CfgProgress(&ad.config).IsPausing() {
					// If no worker is running this download anymore, pausing is stale.
					// Normalize it so shutdown can proceed.
					if !ad.running.Load() {
						progress.CfgProgress(&ad.config).SetPausing(false)
						continue
					}
					stillPausing = true
					break
				}
			}
			p.mu.Unlock()

			if !stillPausing {
				break
			}

			if !warned && time.Since(start) >= gracefulShutdownPauseSoftTimeout {
				utils.Debug("GracefulShutdown: downloads still pausing after %v, continuing to wait for durable pause", gracefulShutdownPauseSoftTimeout)
				warned = true
			}
			if time.Since(start) >= gracefulShutdownPauseHardTimeout {
				utils.Debug("GracefulShutdown: forcing exit from pausing wait after hard timeout %v", gracefulShutdownPauseHardTimeout)
				break
			}
			<-ticker.C
		}

		// Signal that progressCh must no longer be sent to, so that
		// safeSendProgress calls in workers can abort if the channel is full.
		// This must happen before wg.Wait() to break deadlocks where a worker
		// is blocked on a full channel and preventing wg from completing.
		close(p.progressDone)

		p.wg.Wait() // Blocks until all workers call Done()
	})
}
