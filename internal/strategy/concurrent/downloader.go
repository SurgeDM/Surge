package concurrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"

	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// ConcurrentDownloader handles multi-connection downloads
type ConcurrentDownloader struct {
	ProgressChan      chan<- types.DownloadEvent // Channel for events (start/complete/error)
	ID                string                     // Download ID
	State             *progress.DownloadProgress // Shared state for TUI polling
	recovering        bool                       // preserve crash-recovery safeguards in pause and retry snapshots
	activeTasks       map[int]*ActiveTask
	activeMu          sync.Mutex
	URL               string // For pause/resume
	DestPath          string // For pause/resume
	Runtime           *types.RuntimeConfig
	Limiter           types.ByteLimiter
	RateLimitBps      int64
	RateLimitSet      bool
	TotalSize         int64
	bufPool           sync.Pool
	Validators        types.SourceValidators
	Headers           map[string]string // Custom HTTP headers from browser (cookies, auth, etc.)
	hostLimiter       *transport.HostRateLimiter
	workerHosts       []string
	soft403Mu         sync.Mutex
	forbiddenByMirror map[string]int
	rejectedSources   map[string]error
	soft403Progress   int64
	soft403Since      time.Time
	concurrencyGate   *adaptiveConcurrencyGate
	// completing is set when the completion monitor has decided the download
	// is done. Worker taskCtx cancel is then a completion signal, not a stall.
	completing atomic.Bool

	throttleEpisodeStart time.Time
}

// NewConcurrentDownloader creates a new concurrent downloader with all required parameters
func NewConcurrentDownloader(id string, progressCh chan<- types.DownloadEvent, progState *progress.DownloadProgress, runtime *types.RuntimeConfig) *ConcurrentDownloader {
	if runtime == nil {
		runtime = types.DefaultRuntimeConfig()
	}

	return &ConcurrentDownloader{
		ID:           id,
		ProgressChan: progressCh,
		State:        progState,
		activeTasks:  make(map[int]*ActiveTask),
		Runtime:      runtime,
		hostLimiter:  transport.DefaultHostRateLimiter,
		bufPool: sync.Pool{
			New: func() any {
				// Use configured buffer size
				size := runtime.GetWorkerBufferSize()
				buf := make([]byte, size)
				return &buf
			},
		},
	}
}

// InitialConnectionCount returns the starting number of connections based on file size.
func InitialConnectionCount(runtime *types.RuntimeConfig, fileSize int64) int {
	if runtime == nil {
		runtime = types.DefaultRuntimeConfig()
	}

	maxConns := runtime.GetMaxConnectionsPerDownload()
	minChunkSize := runtime.GetMinChunkSize() // e.g., 1MB or 5MB

	if fileSize <= 0 {
		return 1
	}

	// If caller specified exact worker count, bypass √size heuristic.
	if workers := runtime.GetWorkers(); workers > 0 {
		if workers > maxConns {
			workers = maxConns
		}
		if minChunkSize > 0 {
			maxPossibleChunks := fileSize / minChunkSize
			if maxPossibleChunks < 1 {
				maxPossibleChunks = 1
			}
			if int64(workers) > maxPossibleChunks {
				workers = int(maxPossibleChunks)
			}
		}
		return workers
	}

	// 1. Calculate ideal workers using the Square Root heuristic
	// Convert to float first to avoid integer truncation on small files
	sizeMB := float64(fileSize) / float64(utils.MiB)
	calculatedWorkers := int(math.Round(math.Sqrt(sizeMB)))

	// 2. Hard constraint: Don't create chunks smaller than MinChunkSize
	// If file is 20MB and MinChunk is 10MB, we strictly can't have more than 2 workers
	if minChunkSize > 0 {
		maxPossibleChunks := fileSize / minChunkSize
		if maxPossibleChunks < 1 {
			maxPossibleChunks = 1
		}
		if int64(calculatedWorkers) > maxPossibleChunks {
			calculatedWorkers = int(maxPossibleChunks)
		}
	}

	// 3. Safety Floors and Ceilings
	if calculatedWorkers < 1 {
		return 1
	}
	if calculatedWorkers > maxConns {
		return maxConns
	}

	return calculatedWorkers
}

func (d *ConcurrentDownloader) getInitialConnections(fileSize int64) int {
	return InitialConnectionCount(d.Runtime, fileSize)
}

// ReportMirrorError marks a mirror as having an error in the state
func (d *ConcurrentDownloader) ReportMirrorError(url string) {
	if d.State == nil {
		return
	}

	mirrors := d.State.GetMirrors()
	changed := false
	for i, m := range mirrors {
		if m.URL == url && !m.Error {
			mirrors[i].Error = true
			changed = true
			break
		}
	}

	if changed {
		d.State.SetMirrors(mirrors)
	}
}

// calculateChunkSize determines optimal chunk size
func (d *ConcurrentDownloader) calculateChunkSize(fileSize int64, numConns int) int64 {
	// Safety check
	if numConns <= 0 {
		return d.Runtime.GetMinChunkSize() // Fallback
	}

	chunkSize := fileSize / int64(numConns)

	// Clamp to min from config (but not max - we want large chunks)
	minChunk := d.Runtime.GetMinChunkSize()

	if chunkSize < minChunk {
		chunkSize = minChunk
	}

	// Align to 4KB
	chunkSize = (chunkSize / types.AlignSize) * types.AlignSize
	if chunkSize == 0 {
		chunkSize = types.AlignSize
	}

	return chunkSize
}

// determineChunkSize decides the strategy (Sequential vs Parallel)
func (d *ConcurrentDownloader) determineChunkSize(fileSize int64, numConns int) int64 {
	if d.Runtime.SequentialDownload {
		// Sequential mode: Use small fixed chunks (MinChunkSize) to ensure strict ordering
		chunkSize := d.Runtime.GetMinChunkSize()
		if chunkSize <= 0 {
			chunkSize = 2 * utils.MiB // Default 2MB if not configured
		}
		// Align to 4KB
		chunkSize = (chunkSize / types.AlignSize) * types.AlignSize
		if chunkSize == 0 {
			chunkSize = types.AlignSize
		}
		return chunkSize
	}

	// Parallel mode: Use large shards
	return d.calculateChunkSize(fileSize, numConns)
}

// createTasks generates initial task queue from file size and chunk size
func createTasks(fileSize, chunkSize int64) []types.Task {
	if chunkSize <= 0 {
		return nil
	}

	// preallocate slice capacity
	count := (fileSize + chunkSize - 1) / chunkSize
	tasks := make([]types.Task, 0, int(count))

	for offset := int64(0); offset < fileSize; offset += chunkSize {
		length := chunkSize
		if offset+length > fileSize {
			length = fileSize - offset
		}
		tasks = append(tasks, types.Task{Offset: offset, Length: length})
	}
	return tasks
}

// createInitialTasks keeps parallel downloads within their worker request
// budget by assigning any alignment remainder to the last primary range.
func createInitialTasks(fileSize, chunkSize int64, maxTasks int) []types.Task {
	tasks := createTasks(fileSize, chunkSize)
	if maxTasks <= 0 || len(tasks) <= maxTasks {
		return tasks
	}

	tasks[maxTasks-1].Length = fileSize - tasks[maxTasks-1].Offset
	return tasks[:maxTasks]
}

func (d *ConcurrentDownloader) applyClientSettings(client *http.Client) {
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return types.ErrMaxRedirects
		}
		if len(via) > 0 {
			utils.CopyRedirectHeaders(req, via[0])
		}
		return nil
	}
}

// Download downloads a file using multiple concurrent connections
// Uses pre-probed metadata (file size already known)
func (d *ConcurrentDownloader) Download(ctx context.Context, rawurl string, candidateMirrors []string, activeMirrors []string, destPath string, fileSize int64) error {
	utils.Debug("ConcurrentDownloader.Download: host %s -> %s (size: %d, mirrors: %d)", utils.URLHostForLog(rawurl), destPath, fileSize, len(activeMirrors))

	d.soft403Mu.Lock()
	d.forbiddenByMirror = make(map[string]int)
	d.rejectedSources = make(map[string]error)
	d.soft403Progress = 0
	d.soft403Since = time.Time{}
	d.soft403Mu.Unlock()
	d.completing.Store(false)

	if d.hostLimiter == nil {
		d.hostLimiter = transport.DefaultHostRateLimiter
	}

	d.initMirrorStatus(rawurl, candidateMirrors, activeMirrors, destPath)

	workingPath := destPath + types.IncompleteSuffix
	downloadCtx, cancel := context.WithCancel(ctx)
	queue := NewTaskQueue()
	stopDownload := func() {
		queue.StopDispatch()
		cancel()
	}

	if d.State != nil {
		d.State.SetCancelFunc(stopDownload)
	}

	client, httpTransport := d.setupNetwork()
	// Release transport back to the pool ONLY after all helpers and workers are joined (LIFO: runs last)
	defer transport.DefaultNetworkPool.ReleaseTransport(httpTransport)

	defer cancel()

	// Ensure we have the total file size
	if fileSize <= 0 {
		var err error
		fileSize, err = d.bootstrapMetadata(downloadCtx, client, rawurl)
		if err != nil {
			return err
		}
	}
	d.TotalSize = fileSize

	// Load saved state early to determine remaining size for connection count heuristic
	savedState, err := store.LoadStateByID(d.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("load download checkpoint: %w", err)
	}
	isResume := savedState != nil && len(savedState.Tasks) > 0
	d.recovering = isResume && savedState.IsRecoveryCheckpoint()
	if isResume && (savedState.DestPath != destPath || savedState.TotalSize != fileSize) {
		return errors.New("download checkpoint does not match destination or file size")
	}

	effectiveSizeForWorkers := d.getEffectiveSizeForWorkers(fileSize, savedState, isResume)

	numConns := d.getInitialConnections(effectiveSizeForWorkers)
	workerMirrors := d.getWorkerMirrors(activeMirrors)
	workerHosts := make([]string, len(workerMirrors))
	for i, mirror := range workerMirrors {
		workerHosts[i] = transport.MirrorHost(mirror)
	}
	d.workerHosts = workerHosts
	initialCap := numConns
	if d.Runtime.IsAdaptiveConcurrencyEnabled() {
		initialCap = d.hostLimiter.ConcurrencyCapForHosts(workerHosts, numConns)
	}
	d.concurrencyGate = newAdaptiveConcurrencyGateWithInitialCap(numConns, initialCap, d.Runtime.GetAdaptiveConcurrencyInterval())
	if d.State != nil {
		d.State.RateLimited.Store(false)
	}
	chunkSize := d.determineChunkSize(fileSize, numConns)

	// Open existing output file with .surge suffix (must be created by processing layer)
	outFile, err := os.OpenFile(workingPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("failed to open working file: %w", err)
	}
	defer func() {
		if outFile != nil {
			_ = outFile.Close()
		}
	}()

	// Initialize chunk visualization using the current connection heuristic.
	if d.State != nil {
		d.State.InitBitmap(fileSize, chunkSize)
	}

	tasks, err := d.setupTasks(destPath, fileSize, chunkSize, numConns, outFile, savedState, isResume)
	if err != nil {
		return err
	}

	queue.PushMultiple(tasks)

	// Start monitoring and balancing helpers
	var wgHelpers sync.WaitGroup
	helpersCtx, stopHelpers := context.WithCancel(downloadCtx)
	d.startHelpers(helpersCtx, &wgHelpers, queue, fileSize, numConns)
	started := time.Now()
	if d.State != nil && d.ID != "" {
		initialProgress := d.State.Bytes.VerifiedProgress.Load()
		wgHelpers.Go(func() {
			d.runCheckpoints(helpersCtx, outFile, candidateMirrors, initialProgress)
		})
	}

	// Execute download workers
	downloadErr := d.executeWorkers(downloadCtx, stopDownload, client, outFile, queue, fileSize, workerMirrors, numConns)

	// Helpers can still move work between active tasks and the queue.
	stopHelpers()
	wgHelpers.Wait()
	remainingTasks := queue.DrainRemaining()

	// A pause at the last byte wins over worker cancellation, but must
	// still pass through the same sync and verification handoff. A full disk
	// is reported instead, or the user would only see a paused download.
	if d.State != nil && d.State.IsPaused() && !types.IsInsufficientDiskSpace(downloadErr) {
		if err := d.handlePause(outFile, destPath, fileSize, remainingTasks, candidateMirrors); err != nil {
			return err
		}
	} else if downloadErr != nil {
		// Save state so that retries (like rate limit backoffs) resume from the correct progress
		// A full disk can be joined with another worker's timeout.
		interrupted := errors.Is(downloadErr, context.Canceled) || errors.Is(downloadErr, context.DeadlineExceeded)
		if d.State != nil && (!interrupted || types.IsInsufficientDiskSpace(downloadErr)) {
			if saveErr := d.saveStateSnapshot(outFile, destPath, fileSize, remainingTasks, candidateMirrors, false); saveErr != nil {
				return errors.Join(downloadErr, fmt.Errorf("save resume state: %w", saveErr))
			}
		}
		return downloadErr
	} else if err := downloadCtx.Err(); err != nil {
		return err
	}

	// Note: Download completion notifications are handled by the TUI via DownloadCompleteMsg
	if err := d.syncFile(outFile); err != nil {
		return err
	}
	// Preserve the verification boundary on long transfers without another
	// metadata flush on the short-download path.
	if d.State != nil && d.ID != "" && (isResume || time.Since(started) >= checkpointInterval) &&
		d.State.Bytes.VerifiedProgress.Load() == fileSize {
		_, _, elapsed, _, _, _ := d.State.GetProgress()
		ready := d.resumeRecord(destPath, fileSize, fileSize, nil, candidateMirrors, elapsed)
		ready.Status = "verifying"
		if err := store.SaveCheckpoint(ctx, ready); err != nil {
			utils.Debug("Could not save verification checkpoint for %s: %v", d.ID, err)
		}
	}
	return nil
}

func (d *ConcurrentDownloader) ExportThrottleState(cfg *types.DownloadRecord) {
	if cfg == nil {
		return
	}
	d.soft403Mu.Lock()
	defer d.soft403Mu.Unlock()
	cfg.ThrottleEpisodeStart = d.throttleEpisodeStart
}

func (d *ConcurrentDownloader) ImportThrottleState(cfg *types.DownloadRecord) {
	if cfg == nil {
		return
	}
	d.soft403Mu.Lock()
	defer d.soft403Mu.Unlock()
	d.throttleEpisodeStart = cfg.ThrottleEpisodeStart
}

func (d *ConcurrentDownloader) checkThrottleBudget(now time.Time, wait time.Duration) error {
	d.soft403Mu.Lock()
	defer d.soft403Mu.Unlock()
	if d.throttleEpisodeStart.IsZero() {
		d.throttleEpisodeStart = now
	}
	remaining := 10*time.Minute - now.Sub(d.throttleEpisodeStart)
	if remaining <= 0 || wait > remaining {
		return fmt.Errorf("host cooldown %v exceeds remaining throttle budget %v: %w", wait, remaining, types.ErrRetryBudgetExceeded)
	}
	return nil
}

func (d *ConcurrentDownloader) initMirrorStatus(rawurl string, candidateMirrors []string, activeMirrors []string, destPath string) {
	d.URL = rawurl
	d.DestPath = destPath

	if d.State == nil {
		return
	}

	d.State.SetURL(rawurl)
	d.State.SetDestPath(destPath)

	var statuses []types.MirrorStatus
	statuses = append(statuses, types.MirrorStatus{URL: rawurl, Active: true})

	activeMap := make(map[string]bool)
	for _, m := range activeMirrors {
		activeMap[m] = true
		if m != rawurl {
			statuses = append(statuses, types.MirrorStatus{URL: m, Active: true})
		}
	}

	for _, m := range candidateMirrors {
		if !activeMap[m] && m != rawurl {
			statuses = append(statuses, types.MirrorStatus{URL: m, Active: false, Error: true})
		}
	}

	d.State.SetMirrors(statuses)
}

func (d *ConcurrentDownloader) setupNetwork() (*http.Client, *http.Transport) {
	var proxyURL, customDNS string
	if d.Runtime != nil {
		proxyURL = d.Runtime.ProxyURL
		customDNS = d.Runtime.CustomDNS
	}

	// The worker pool enforces the per-download request budget. Keep the shared
	// transport ceiling process-wide so downloads with identical settings do not
	// accidentally share one per-download MaxConnsPerHost allowance.
	httpTransport := transport.DefaultNetworkPool.AcquireTransport(proxyURL, customDNS, 0)
	client := &http.Client{Transport: httpTransport}
	d.applyClientSettings(client)
	return client, httpTransport
}

func (d *ConcurrentDownloader) getWorkerMirrors(activeMirrors []string) []string {
	mirrors := make([]string, 0, len(activeMirrors)+1)
	mirrors = append(mirrors, d.URL)
	for _, v := range activeMirrors {
		if v != d.URL {
			mirrors = append(mirrors, v)
		}
	}
	return mirrors
}

func (d *ConcurrentDownloader) getEffectiveSizeForWorkers(fileSize int64, savedState *types.DownloadRecord, isResume bool) int64 {
	if isResume && savedState != nil && savedState.TotalSize > 0 {
		eff := savedState.TotalSize - savedState.Downloaded
		if eff < 0 {
			return 0
		}
		return eff
	}
	return fileSize
}

func (d *ConcurrentDownloader) setupTasks(destPath string, fileSize, chunkSize int64, numConns int, outFile *os.File, savedState *types.DownloadRecord, isResume bool) ([]types.Task, error) {
	if isResume {
		if savedState.Status == "downloading" {
			info, err := outFile.Stat()
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Size() != fileSize {
				return nil, errors.New("working file no longer matches checkpoint")
			}
		}
		tasks := savedState.Tasks
		if savedState.ActualChunkSize > 0 && savedState.ActualChunkSize != chunkSize && len(savedState.ChunkBitmap) > 0 {
			tasks = intersectTasks(tasks, unverifiedTasksFromBitmap(savedState.ChunkBitmap, fileSize, savedState.ActualChunkSize))
		}
		if d.State != nil {
			d.State.SetSavedElapsed(time.Duration(savedState.Elapsed))

			if len(savedState.ChunkBitmap) > 0 && savedState.ActualChunkSize == chunkSize {
				d.State.RestoreBitmap(savedState.ChunkBitmap, chunkSize)
				utils.Debug("Restored chunk map: size %d", chunkSize)
			} else {
				// The connection heuristic may change on any resume. Do not let
				// the persisted layout overwrite the newly calculated layout.
				// Clear status bits before reconstructing progress from tasks.
				chunks := (fileSize-1)/chunkSize + 1
				d.State.RestoreBitmap(make([]byte, (chunks+3)/4), chunkSize)
				utils.Debug("Rebuilt resume chunk map: old size %d, new size %d", savedState.ActualChunkSize, chunkSize)
			}
			d.State.RecalculateProgress(tasks)
			downloaded := savedState.Downloaded
			if vp := d.State.Bytes.VerifiedProgress.Load(); downloaded < vp {
				downloaded = vp
			}
			d.State.Bytes.Downloaded.Store(downloaded)
			d.State.SyncSessionStart()
		}
		utils.Debug("Resuming from saved state: %d tasks, %d bytes downloaded", len(savedState.Tasks), savedState.Downloaded)
		return tasks, nil
	}

	if err := outFile.Truncate(fileSize); err != nil {
		return nil, fmt.Errorf("failed to preallocate file: %w", err)
	}
	// Workers start at spread-out offsets, which on a regular NTFS file zero-fills
	// the gaps first. Truncate runs before this so a full disk still fails early.
	if err := utils.MarkSparse(outFile); err != nil {
		utils.Debug("Sparse file not supported, writing a regular file: %v", err)
	}
	if d.State != nil {
		d.State.ResetCoverage()
		d.State.SyncSessionStart()
	}
	if d.Runtime.SequentialDownload {
		return createTasks(fileSize, chunkSize), nil
	}
	return createInitialTasks(fileSize, chunkSize, numConns), nil
}

func (d *ConcurrentDownloader) startHelpers(ctx context.Context, wg *sync.WaitGroup, queue *TaskQueue, fileSize int64, numConns int) {
	// Balancer for dynamic chunk splitting and work stealing
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runBalancer(ctx, queue)
	}()

	// Monitor for download completion
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runCompletionMonitor(ctx, queue, fileSize, numConns)
	}()

	// Health monitor for detecting slow workers
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runHealthMonitor(ctx)
	}()
}

func (d *ConcurrentDownloader) runBalancer(ctx context.Context, queue *TaskQueue) {
	idleCh := queue.WorkerIdleCh()

	for {
		select {
		case <-ctx.Done():
			return
		case <-idleCh:
			// A worker just went idle. Drain: keep trying to give idle workers
			// something to do until we run out of idle workers or work to assign.
			for queue.IdleWorkers() > 0 {
				didWork := false
				if queue.Len() == 0 {
					if d.StealWork(queue) {
						didWork = true
					}
				}
				if !didWork {
					break
				}
			}
		}
	}
}

func (d *ConcurrentDownloader) runCompletionMonitor(ctx context.Context, queue *TaskQueue, fileSize int64, numConns int) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			queue.StopDispatch()
			return
		case <-ticker.C:
			if d.State != nil && d.State.Bytes.VerifiedProgress.Load() >= fileSize {
				// Mark first so a cancelled worker recognizes completion.
				d.completing.Store(true)
				d.activeMu.Lock()
				for _, at := range d.activeTasks {
					if at != nil && at.Cancel != nil {
						at.Cancel()
					}
				}
				d.activeMu.Unlock()
				queue.StopDispatch()
				return
			}
			parked := int64(0)
			if d.concurrencyGate != nil {
				parked = d.concurrencyGate.parkedWorkers()
			}
			isDone := queue.Len() == 0 && int(queue.IdleWorkers()+parked) == numConns
			if isDone && d.State != nil && d.State.Bytes.VerifiedProgress.Load() < fileSize {
				isDone = false
			}
			if isDone {
				d.completing.Store(true)
				d.activeMu.Lock()
				for _, at := range d.activeTasks {
					if at != nil && at.Cancel != nil {
						at.Cancel()
					}
				}
				d.activeMu.Unlock()
				queue.StopDispatch()
				return
			}
		}
	}
}

func (d *ConcurrentDownloader) runHealthMonitor(ctx context.Context) {
	ticker := time.NewTicker(types.HealthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.checkWorkerHealth()
		}
	}
}

func (d *ConcurrentDownloader) executeWorkers(ctx context.Context, cancel context.CancelFunc, client *http.Client, outFile *os.File, queue *TaskQueue, fileSize int64, workerMirrors []string, numConns int) error {
	var wg sync.WaitGroup
	workerErrors := make(chan error, numConns)

	// Start workers
	for i := 0; i < numConns; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			err := d.worker(ctx, workerID, workerMirrors, outFile, queue, fileSize, client)
			if err != nil && !errors.Is(err, context.Canceled) {
				workerErrors <- err
				cancel()
			}
		}(i)
	}

	// Wait for all workers to complete
	go func() {
		wg.Wait()
		close(workerErrors)
	}()

	// Check for errors or pause
	var downloadErr error
	seenErrors := make(map[string]bool)
	for err := range workerErrors {
		if err != nil {
			errStr := err.Error()
			if !seenErrors[errStr] {
				downloadErr = errors.Join(downloadErr, err)
				seenErrors[errStr] = true
			}
		}
	}
	return downloadErr
}

func (d *ConcurrentDownloader) handlePause(outFile *os.File, destPath string, fileSize int64, remainingTasks []types.Task, candidateMirrors []string) error {
	return d.saveStateSnapshot(outFile, destPath, fileSize, remainingTasks, candidateMirrors, true)
}

// intersectTasks keeps only saved work that is not already verified by the bitmap.
func intersectTasks(tasks, unverified []types.Task) []types.Task {
	var result []types.Task
	for _, task := range tasks {
		for _, remaining := range unverified {
			start := max(task.Offset, remaining.Offset)
			end := min(task.Offset+task.Length, remaining.Offset+remaining.Length)
			if start < end {
				result = append(result, types.Task{Offset: start, Length: end - start})
			}
		}
	}
	return result
}

// unverifiedTasksFromBitmap rebuilds resumable work from the persisted bitmap.
func unverifiedTasksFromBitmap(bitmap []byte, fileSize, chunkSize int64) []types.Task {
	if fileSize <= 0 || chunkSize <= 0 {
		return nil
	}

	numChunks := (fileSize + chunkSize - 1) / chunkSize
	tasks := make([]types.Task, 0)
	var start int64 = -1
	for i := int64(0); i < numChunks; i++ {
		status := types.ChunkPending
		if byteIndex := i / 4; byteIndex < int64(len(bitmap)) {
			status = types.ChunkStatus((bitmap[byteIndex] >> ((i % 4) * 2)) & 3)
		}
		if status != types.ChunkCompleted {
			if start < 0 {
				start = i * chunkSize
			}
			continue
		}
		if start >= 0 {
			tasks = append(tasks, types.Task{Offset: start, Length: i*chunkSize - start})
			start = -1
		}
	}
	if start >= 0 {
		tasks = append(tasks, types.Task{Offset: start, Length: fileSize - start})
	}
	return tasks
}

func (d *ConcurrentDownloader) saveStateSnapshot(outFile *os.File, destPath string, fileSize int64, remainingTasks []types.Task, candidateMirrors []string, emitPauseEvent bool) error {
	if d.State == nil {
		if len(remainingTasks) == 0 {
			return nil
		}
		if emitPauseEvent {
			return types.ErrPaused
		}
		return nil
	}

	vp := d.State.Bytes.VerifiedProgress.Load()
	if vp >= fileSize {
		utils.Debug("Download state save requested at completion boundary; finalizing as completed")
		d.State.Resume()
		_, _ = d.State.FinalizeSession(fileSize)
		return nil
	}

	// Snapshot bitmap for state persistence and possible gap task reconstruction
	bitmap, _, _, chunkSize, _ := d.State.GetBitmapSnapshot(false)

	var remainingBytes int64
	for _, task := range remainingTasks {
		remainingBytes += task.Length
	}

	if remainingBytes == 0 {
		// If tasks drained before chunks were verified, rebuild remaining tasks from bitmap
		// so the record stays resumable.
		if len(bitmap) > 0 && chunkSize > 0 {
			if unverified := unverifiedTasksFromBitmap(bitmap, fileSize, chunkSize); len(unverified) > 0 {
				remainingTasks = unverified
				for _, task := range remainingTasks {
					remainingBytes += task.Length
				}
			} else {
				// All chunks are completed in the bitmap; finalize directly.
				utils.Debug("Download pause at remainingBytes=0 with complete bitmap; finalizing as completed")
				d.State.Resume()
				_, _ = d.State.FinalizeSession(fileSize)
				return nil
			}
		}

		if remainingBytes == 0 {
			// Skip saving if no resumable ranges exist to avoid persisting an unresumable record.
			utils.Debug("Download pause with VP=%d < fileSize=%d and no resumable ranges; skipping state save", vp, fileSize)
			if emitPauseEvent {
				return types.ErrPaused
			}
			return nil
		}
	}

	// A resumed transfer will skip every byte this record claims.
	if err := d.syncFile(outFile); err != nil {
		return err
	}
	computedDownloaded := fileSize - remainingBytes
	// Never report less progress than physically verified on disk.
	if vp > computedDownloaded {
		computedDownloaded = vp
	}
	// Calculate total elapsed time
	totalElapsed := d.State.FinalizePauseSession(computedDownloaded)

	s := d.resumeRecord(destPath, fileSize, computedDownloaded, remainingTasks, candidateMirrors, totalElapsed)
	// A worker failure replaces the periodic detail and clears the history
	// error code. The saved ranges must still require a probe on every retry.
	if d.recovering {
		s.Status = "downloading"
	}
	s.ChunkBitmap = bitmap
	s.ActualChunkSize = chunkSize

	d.State.SetPendingResumeState(s)
	if err := store.SaveStateWithOptions(d.URL, destPath, s, store.SaveStateOptions{SkipFileHash: true}); err != nil {
		return fmt.Errorf("save state snapshot: %w", err)
	}
	utils.Debug("Saved progress state snapshot (Downloaded=%d, RemainingTasks=%d)", s.Downloaded, len(s.Tasks))

	if emitPauseEvent {
		if d.ProgressChan != nil {
			event := types.DownloadEvent{
				Type:         types.EventPaused,
				DownloadID:   d.ID,
				Filename:     filepath.Base(destPath),
				Downloaded:   computedDownloaded,
				State:        s,
				RateLimit:    s.RateLimit,
				RateLimitSet: s.RateLimitSet,
				Workers:      d.Runtime.GetWorkers(),
				MinChunkSize: d.Runtime.GetMinChunkSize(),
			}
			select {
			case d.ProgressChan <- event:
				// A consumed pending snapshot is the delivery handshake used by the
				// scheduler to avoid sending a duplicate fallback event.
				d.State.TakePendingResumeState()
			default:
				utils.Debug("Pause event queue full; scheduler will deliver saved state")
			}
		}
		utils.Debug("Download paused, state saved (Downloaded=%d, RemainingTasks=%d, RemainingBytes=%d)",
			computedDownloaded, len(remainingTasks), remainingBytes)
		return types.ErrPaused
	}

	return nil
}

func (d *ConcurrentDownloader) syncFile(outFile *os.File) error {
	if outFile == nil {
		return nil
	}
	if err := outFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync file: %w", err)
	}
	return nil
}

func (d *ConcurrentDownloader) bootstrapMetadata(ctx context.Context, client *http.Client, rawurl string) (int64, error) {
	host := transport.MirrorHost(rawurl)
	for {
		until := d.hostLimiter.BlockedUntil(host, time.Now())
		if until.IsZero() {
			break
		}
		wait := time.Until(until)
		if err := d.checkThrottleBudget(time.Now(), wait); err != nil {
			return 0, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(wait):
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create concurrent bootstrap request: %w", err)
	}

	// Preserve auth/session cookies from the browser across the bootstrap request;
	// the server may reject unauthenticated probes with 401/403.
	for key, val := range d.Headers {
		if !strings.EqualFold(key, "Range") && !strings.EqualFold(key, "Accept-Encoding") {
			req.Header.Set(key, val)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", d.Runtime.GetUserAgent())
	}
	// Range must come after custom headers so a caller-supplied Range can't override the probe byte
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	pin := d.Validators[rawurl].IfRange
	transport.SetIfRange(req, pin)

	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, fmt.Errorf("%w: %w", types.ErrSizeProbeClosed, err)
		}
		return 0, fmt.Errorf("could not determine download size: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32*utils.KiB))
		_ = resp.Body.Close()
	}()

	// Respect an in-flight pause/cancel before classifying status or Content-Range
	// errors so RunDownload does not fall back and reset pause state.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}

	if err := transport.CheckIfRange(resp, pin); err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			now := time.Now()
			ra, explicit := transport.ParseRetryAfter(resp.Header.Get("Retry-After"), now)
			d.soft403Mu.Lock()
			if d.throttleEpisodeStart.IsZero() {
				d.throttleEpisodeStart = now
			}
			remainingBudget := 10*time.Minute - now.Sub(d.throttleEpisodeStart)
			d.soft403Mu.Unlock()
			d.hostLimiter.Penalize(host, ra, explicit, now)
			if remainingBudget <= 0 || (explicit && ra > remainingBudget) {
				return 0, types.ErrRetryBudgetExceeded
			}
			return 0, &rateLimitError{retryAfter: ra, explicit: explicit}
		}
		if resp.StatusCode == http.StatusOK {
			return 0, types.ErrRangeUnsupported
		}
		if types.IsPermanentHTTPStatus(resp.StatusCode) {
			return 0, fmt.Errorf("concurrent bootstrap requires 206 response, got %d: %w", resp.StatusCode, types.ErrPermanentHTTP)
		}
		return 0, fmt.Errorf("concurrent bootstrap requires 206 response, got %d", resp.StatusCode)
	}

	fileSize, _, err := transport.ValidateContentRange(resp, 0, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("concurrent bootstrap: %w", err)
	}
	if d.State != nil {
		d.State.SetTotalSize(fileSize)
	}
	d.Validators.Pin(rawurl, transport.HTTPValidator(resp.Header))
	return fileSize, nil
}
