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
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/SurgeDM/Surge/internal/config"
	probing "github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

const maxWorkingFileReservationAttempts = 100

type inflightEnqueue struct {
	done     chan struct{}
	id       string
	filename string
	err      error
}

// Admission tests replace the disk space query to exercise the precheck.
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

// DownloadRequest carries the already-approved inputs needed to probe and reserve a file path.
type DownloadRequest struct {
	Artifact           types.ArtifactPolicy
	URL                string
	Filename           string
	Path               string
	Mirrors            []string
	Headers            map[string]string
	IsExplicitCategory bool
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
	if id := strings.TrimSpace(requestID); id != "" {
		if err := store.ValidateDownloadID(id); err != nil {
			return "", "", err
		}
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

	fmt.Fprintf(&key, "%d:", len(req.Headers))
	for _, name := range slices.Sorted(maps.Keys(req.Headers)) {
		writeString(name)
		writeString(req.Headers[name])
	}

	fmt.Fprintf(&key, "%t:%d:%d:%d", req.IsExplicitCategory, req.Workers, req.MinChunkSize, req.EnqueueTimeout)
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
	settings := mgr.GetSettings()
	runtime := settings.ToRuntimeConfig()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(mgr.shutdownCtx, cancel)
	defer stop()
	if err := mgr.shutdownCtx.Err(); err != nil {
		return "", "", err
	}

	if req.EnqueueTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.EnqueueTimeout)
		defer cancel()
	}

	probeResult, err := mgr.probeDownload(ctx, req, runtime)
	if err != nil {
		return "", "", err
	}
	if probeResult != nil &&
		config.Resolve[bool](settings.General.BlockWebpageDownloads) &&
		probing.LooksLikeWebpage(probeResult.Filename, probeResult.ContentType) {
		return "", "", types.ErrWebpageDownloadBlocked
	}

	for attempt := 0; attempt < maxWorkingFileReservationAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", "", fmt.Errorf("enqueue aborted: %w", err)
		}

		finalPath, finalFilename, err := resolveDestinationWithPolicy(
			req.URL,
			req.Filename,
			req.Path,
			!req.IsExplicitCategory,
			settings,
			probeResult,
			mgr.IsNameActive,
			req.Artifact.OnExists,
		)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve destination: %w", err)
		}

		// Known-size disk precheck before reservation so a reject leaves no
		// exclusive .surge orphan. Resume bypasses enqueueResolved by design.
		if probeResult.FileSize > 0 {
			free, freeErr := freeDiskBytes(finalPath)
			if freeErr != nil {
				utils.Debug("Lifecycle: free-space query failed for %s: %v (fail-open)", finalPath, freeErr)
			} else {
				buffer := runtime.GetPrecheckSafetyBuffer()
				if !utils.HasSufficientDiskSpace(probeResult.FileSize, free, buffer) {
					utils.Debug("Lifecycle: insufficient disk for %s (size=%d free=%d buffer=%d)", finalPath, probeResult.FileSize, free, buffer)
					return "", "", types.ErrInsufficientDiskSpace
				}
			}
		}

		if err := ctx.Err(); err != nil {
			return "", "", fmt.Errorf("enqueue aborted: %w", err)
		}
		// Reserve the working path before dispatch so a concurrent enqueue has to
		// pick a different name instead of truncating this in-flight download.
		if err := precreateWorkingFile(finalPath, finalFilename); err != nil {
			if errors.Is(err, os.ErrExist) {
				if req.Artifact.OnExists == "fail" {
					return "", "", types.ErrDestinationExists
				}
				continue
			}
			return "", "", err
		}
		return mgr.admitDownload(ctx, req, requestID, finalPath, finalFilename, probeResult, runtime)
	}

	return "", "", fmt.Errorf("failed to reserve unique working file for %q after %d attempts", req.URL, maxWorkingFileReservationAttempts)
}

func (mgr *LifecycleManager) probeDownload(ctx context.Context, req *DownloadRequest, runtime *types.RuntimeConfig) (*probing.ProbeResult, error) {
	probeResult, probeErr := probing.ProbeServerWithLimit(ctx, req.URL, req.Filename, req.Headers, runtime, mgr.probeSem)
	if probeErr != nil {
		if err := ctx.Err(); err != nil {
			probeErr = err
		}
		var networkErr net.Error
		if errors.As(probeErr, &networkErr) && networkErr.Timeout() {
			return nil, &probeTimeoutError{host: utils.URLHostForLog(req.URL), cause: probeErr}
		}
		if errors.Is(probeErr, context.Canceled) {
			return nil, probeErr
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

		if isTerminal || errors.Is(probeErr, types.ErrInvalidContentRange) {
			return nil, probeErr
		}

		utils.Debug("Lifecycle: Probe failed: %v - enqueueing with optimistic fallback metadata\n", probeErr)
		// Probe failures are non-fatal for known server-side issues (403/405/500) or
		// similar responses: some servers reject lightweight probe requests but
		// still serve the actual download correctly.
		probeResult = &probing.ProbeResult{SupportsRange: true}
	}
	return probeResult, nil
}

func (mgr *LifecycleManager) admitDownload(ctx context.Context, req *DownloadRequest, requestID, finalPath, finalFilename string, probeResult *probing.ProbeResult, runtime *types.RuntimeConfig) (string, string, error) {
	surgePath := filepath.Join(finalPath, finalFilename) + types.IncompleteSuffix

	cfg, err := mgr.buildDownloadRecord(req, requestID, finalPath, finalFilename, probeResult, runtime)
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
		Workers:      cfg.Workers,
		MinChunkSize: cfg.MinChunkSize,
	}
	// A removal of this download must follow its queued publication. This
	// lock is per ID: event backpressure never holds the scheduler lock or
	// prevents operations on other downloads. All paths below return.
	unlock := mgr.lockDownload(cfg.ID)
	defer unlock()
	if mgr.isRemoving(cfg.ID) {
		_ = os.Remove(surgePath)
		return "", "", types.ErrRemoving
	}

	var committed bool
	accepted, err := mgr.pool.AddWithBeforeStart(*cfg, func() error {
		if mgr.beforeQueuedPersist != nil {
			mgr.beforeQueuedPersist()
		}
		state := progress.CfgProgress(cfg)
		if err := store.InsertToMasterList(ctx, types.DownloadRecord{Artifact: cfg.Artifact,
			ID:           queuedEvent.DownloadID,
			URL:          queuedEvent.URL,
			URLHash:      store.URLHash(queuedEvent.URL),
			DestPath:     queuedEvent.DestPath,
			Filename:     queuedEvent.Filename,
			Mirrors:      queuedEvent.Mirrors,
			Status:       "queued",
			TotalSize:    cfg.TotalSize,
			Workers:      queuedEvent.Workers,
			MinChunkSize: queuedEvent.MinChunkSize,
			Validators:   cfg.Validators,
			Headers:      cfg.Headers,
		}, state.GetRateLimit); err != nil {
			utils.Debug("Lifecycle: Failed to persist queued download synchronously: %v", err)
			return fmt.Errorf("persist queued download: %w", err)
		}
		committed = true
		if mgr.eventBus != nil {
			if mgr.beforeQueuedPublish != nil {
				mgr.beforeQueuedPublish()
			}
			queuedEvent.RateLimit, queuedEvent.RateLimitSet = state.GetRateLimit()
			return mgr.eventBus.Publish(queuedEvent)
		}
		return nil
	})
	if committed {
		// An unpublished job remains queued on disk for the next session.
		if accepted && mgr.eventBus != nil && probeResult.Warning != "" {
			_ = mgr.eventBus.Publish(types.DownloadEvent{Type: types.EventSystem, DownloadID: cfg.ID, Message: probeResult.Warning})
		}
		return cfg.ID, finalFilename, nil
	}
	_ = os.Remove(surgePath)
	if err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("enqueue aborted: %w", err)
	}
	return "", "", types.ErrIDExists
}

func (mgr *LifecycleManager) buildDownloadRecord(req *DownloadRequest, requestID string, finalPath string, finalFilename string, probeResult *probing.ProbeResult, runtime *types.RuntimeConfig) (*types.DownloadRecord, error) {
	id := strings.TrimSpace(requestID)
	if id == "" {
		id = uuid.New().String()
	}

	if st := mgr.pool.GetStatus(id); st != nil {
		return nil, types.ErrIDExists
	}

	state := progress.New(id, 0)
	state.SetDestPath(filepath.Join(finalPath, finalFilename))

	workers := max(0, req.Workers)
	if workers > 0 {
		workers = min(workers, runtime.GetMaxConnectionsPerDownload())
		runtime.Workers = workers
	}
	minChunkSize := max(0, req.MinChunkSize)
	if minChunkSize > 0 {
		runtime.MinChunkSize = minChunkSize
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
		Workers:            workers,
		MinChunkSize:       minChunkSize,
	}

	cfg.Validators.Pin(req.URL, probeResult.Validator)
	if mgr.eventBus != nil {
		cfg.ProgressCh = mgr.eventBus.InputCh
	}

	return &cfg, nil
}
