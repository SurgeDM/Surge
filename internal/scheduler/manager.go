package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/strategy/concurrent"
	"github.com/SurgeDM/Surge/internal/strategy/single"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

const terminalSendTimeout = 3 * time.Second

var errCompletionUndelivered = errors.New("could not deliver download completion")

// safeSendProgress sends msg on ch, recovering from panics caused by sending
// on a closed channel (which can happen during shutdown).
func safeSendProgress(ch chan<- types.DownloadEvent, msg types.DownloadEvent, doneCh <-chan struct{}) (sent bool) {
	return sendProgressUntil(ch, msg, doneCh, nil)
}

func sendProgressUntil(ch chan<- types.DownloadEvent, msg types.DownloadEvent, doneCh, stop <-chan struct{}) (sent bool) {
	defer func() { _ = recover() }()
	select {
	case <-stop:
		return false
	default:
	}
	select {
	case ch <- msg:
		return true
	default:
	}
	timer := time.NewTimer(terminalSendTimeout)
	defer timer.Stop()
	select {
	case ch <- msg:
		return true
	case <-doneCh:
	case <-stop:
	case <-timer.C:
		utils.Debug("safeSendProgress: timed out delivering event %v", msg.Type)
	}
	return false
}

// The lifecycle bus drains ingress until its scheduler has stopped, so a
// managed completion can wait through backpressure without timing out.
func sendCompletion(ch chan<- types.DownloadEvent, msg types.DownloadEvent, managed bool) (sent bool) {
	if !managed {
		return safeSendProgress(ch, msg, nil)
	}
	defer func() { _ = recover() }()
	ch <- msg
	return true
}

// RunDownload is the main entry point for downloads executed by the Engine pool
func RunDownload(ctx context.Context, cfg *types.DownloadRecord) error {
	return runDownload(ctx, cfg, false, nil)
}

var errPlainGETFailed = errors.New("connection closed during size checks and the ordinary GET failed")

func runDownload(ctx context.Context, cfg *types.DownloadRecord, previousSizeProbeClosed bool, beforeComplete func(string) (bool, error)) error {
	start := time.Now()
	if cfg.Runtime == nil {
		cfg.Runtime = types.DefaultRuntimeConfig()
	}
	// Engine expects cfg.OutputPath and cfg.Filename to be fully resolved by the processing layer
	finalFilename := cfg.Filename
	finalDestPath := filepath.Join(cfg.OutputPath, finalFilename)
	if cfg.IsResume && cfg.DestPath != "" {
		finalDestPath = cfg.DestPath
		finalFilename = filepath.Base(finalDestPath)
		utils.Debug("Resuming download, using saved destPath: %s", finalDestPath)
	}
	// A cleanup failure or a crash can leave both published and working names
	// pointing to one inode. Never open that working name for another transfer.
	published, err := utils.SameFilePaths(finalDestPath, finalDestPath+types.IncompleteSuffix)
	if err != nil {
		return err
	}
	if published {
		return types.ErrCompleted
	}
	utils.Debug("Destination path: %s", finalDestPath)

	var progState *progress.DownloadProgress
	if cfg.ProgressState != nil {
		progState = progress.CfgProgress(cfg)
		progState.SetFilename(finalFilename)
		progState.SetDestPath(finalDestPath)
	}

	currentRateLimit := func() (int64, bool) {
		if progState != nil {
			return progState.GetRateLimit()
		}
		return cfg.RateLimit, cfg.RateLimitSet
	}

	cfg.Validators = maps.Clone(cfg.Validators)
	// A crash before the first checkpoint leaves no tasks, even on a
	// range-capable origin. Probe in the scheduled job so Resume stays quick.
	recovering := cfg.ErrorCode == types.Interrupted || (cfg.IsResume && cfg.IsRecoveryCheckpoint())
	verifyOnly := recovering && cfg.Status == "verifying"
	if recovering && !verifyOnly {
		result, err := probe.ProbePinned(ctx, cfg.URL, finalFilename, cfg.Headers, cfg.Runtime, cfg.Validators[cfg.URL].IfRange)
		if err != nil {
			return fmt.Errorf("probe interrupted download: %w", err)
		}
		if len(cfg.Tasks) > 0 && (!result.SupportsRange || result.FileSize != cfg.TotalSize) {
			return errors.New("source size or range support changed, restart the download")
		}
		cfg.Validators.Pin(cfg.URL, result.Validator)
		cfg.SupportsRange = result.SupportsRange
		cfg.TotalSize = result.FileSize
	}

	// Send download started message
	if cfg.ProgressCh != nil {
		rateLimit, rateLimitSet := currentRateLimit()
		downloaded := cfg.Downloaded
		if progState != nil {
			downloaded = max(downloaded, progState.Bytes.VerifiedProgress.Load())
		}
		safeSendProgress(cfg.ProgressCh, types.DownloadEvent{
			Type: types.EventStarted, Artifact: cfg.Artifact,
			DownloadID:   cfg.ID,
			URL:          cfg.URL,
			Filename:     finalFilename,
			Total:        cfg.TotalSize, // Relies on TotalSize from Config
			Downloaded:   downloaded,
			DestPath:     finalDestPath,
			State:        cfg,
			RateLimit:    rateLimit,
			RateLimitSet: rateLimitSet,
			Workers:      cfg.Runtime.Workers,
			MinChunkSize: cfg.Runtime.MinChunkSize,
		}, ctx.Done())
	}

	// Update shared state if we have a valid size
	if progState != nil && cfg.TotalSize > 0 {
		progState.SetTotalSize(cfg.TotalSize)
	}

	effectiveTotalSize := cfg.TotalSize
	if progState != nil && effectiveTotalSize <= 0 {
		_, stateTotal, _, _, _, _ := progState.GetProgress()
		if stateTotal > 0 {
			effectiveTotalSize = stateTotal
		}
	}

	// Choose downloader based on probe results. Range-capable transfers stay in
	// the range pipeline even with one worker so fresh downloads remain resumable.
	var downloadErr error
	useConcurrent := cfg.SupportsRange
	plainGET := false

	if !verifyOnly && useConcurrent {
		utils.Debug("Using concurrent downloader")

		// The primary has its own authenticated probe. Never refresh its
		// validator from an anonymous mirror probe.
		mirrors := slices.DeleteFunc(slices.Clone(cfg.Mirrors), func(url string) bool { return url == cfg.URL })
		var activeMirrors []string
		if len(mirrors) > 0 {
			valid, validators, errs := probe.ProbeMirrorSources(ctx, mirrors, cfg.Runtime, cfg.Validators)
			for u, e := range errs {
				utils.Debug("Mirror probe failed for %s: %v", u, e)
			}
			for _, url := range valid {
				cfg.Validators.Pin(url, validators[url])
			}
			activeMirrors = valid
		}

		d := concurrent.NewConcurrentDownloader(cfg.ID, cfg.ProgressCh, progState, cfg.Runtime)
		d.Validators = cfg.Validators
		d.ImportThrottleState(cfg)
		d.Headers = cfg.Headers // Forward custom headers from browser extension
		d.Limiter = cfg.Limiter
		d.RateLimitBps = cfg.RateLimit
		d.RateLimitSet = cfg.RateLimitSet
		utils.Debug("Calling Download with mirrors: %v", mirrors)
		// Pass effectiveTotalSize to avoid unnecessary bootstrap if state already knows the size
		downloadErr = d.Download(ctx, cfg.URL, cfg.Mirrors, activeMirrors, finalDestPath, effectiveTotalSize)
		cfg.Validators = d.Validators
		d.ExportThrottleState(cfg)
		if d.TotalSize > 0 {
			effectiveTotalSize = d.TotalSize
		}

		if previousSizeProbeClosed && !recovering && errors.Is(downloadErr, types.ErrSizeProbeClosed) && isUntouched(cfg, finalDestPath) {
			utils.Debug("Size probe closed twice for %s - trying one ordinary GET", cfg.ID)
			if err := resetForSingle(cfg, finalDestPath); err != nil {
				return err
			}
			plainGET = true
			useConcurrent = false
		}

		var downloaded int64
		if progState != nil {
			downloaded = progState.Bytes.Downloaded.Load()
		}

		if shouldFallbackToSingle(downloadErr, downloaded) {
			// A pause or cancel that arrived meanwhile must not start another request.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if progState != nil && (progState.IsPaused() || progState.IsPausing()) {
				return context.Canceled
			}
			if recovering && len(cfg.Tasks) > 0 {
				return fmt.Errorf("server rejected recovery ranges, restart the download: %w", downloadErr)
			}
			utils.Debug("Concurrent download failed: %v - falling back to single-threaded", downloadErr)
			useConcurrent = false // Trigger sequential block below
			if err := resetForSingle(cfg, finalDestPath); err != nil {
				return err
			}
		}
	}

	if !verifyOnly && !useConcurrent {
		// Fallback to single-threaded downloader
		utils.Debug("Using single-threaded downloader")
		d := single.NewSingleDownloader(cfg.ID, cfg.ProgressCh, progState, cfg.Runtime)
		d.SingleAttempt = plainGET
		d.ImportThrottleState(cfg)
		defer d.ExportThrottleState(cfg)
		d.Headers = cfg.Headers // Forward custom headers from browser extension
		d.Limiter = cfg.Limiter
		// Pass effectiveTotalSize here as well
		downloadErr = d.Download(ctx, cfg.URL, finalDestPath, effectiveTotalSize, finalFilename)
		if d.TotalSize > 0 {
			effectiveTotalSize = d.TotalSize
		}
		if downloadErr != nil {
			if plainGET {
				// A later restart must not count bytes from this attempt. A failure
				// that races with a pause is still reported as an error.
				interrupted := errors.Is(downloadErr, context.Canceled) || errors.Is(downloadErr, context.DeadlineExceeded)
				if ctx.Err() == nil || !interrupted {
					if err := resetForSingle(cfg, finalDestPath); err != nil {
						downloadErr = errors.Join(downloadErr, err)
					}
				}
				downloadErr = fmt.Errorf("%w: %w", errPlainGETFailed, downloadErr)
			}
			utils.Debug("Single-threaded download failed: %v", downloadErr)
		} else {
			utils.Debug("Single-threaded download completed: %d bytes", effectiveTotalSize)
		}
	}

	// Return typed pause error rather than normalizing to nil so callers
	// can distinguish a clean pause from successful completion or errors.
	if errors.Is(downloadErr, types.ErrPaused) {
		utils.Debug("Download paused cleanly")
		return downloadErr
	}

	// Physical download success takes precedence over late-arriving pause signals.
	if downloadErr == nil {
		// The response length may be unknown or differ from the completed file.
		// Completion is emitted before the lifecycle promotes the working file.
		if verifyOnly {
			// A queued resume may have waited since admission. The checkpoint
			// is authoritative here, even when there is no expected digest.
			info, err := os.Lstat(finalDestPath + types.IncompleteSuffix)
			if err != nil {
				return fmt.Errorf("check completed working file: %w", err)
			}
			if !info.Mode().IsRegular() || info.Size() != cfg.TotalSize {
				return errors.New("working file no longer matches verification checkpoint")
			}
		} else if info, err := os.Stat(finalDestPath + types.IncompleteSuffix); err == nil && info.Mode().IsRegular() {
			effectiveTotalSize = info.Size()
		} else if info, err := os.Stat(finalDestPath); err == nil && info.Mode().IsRegular() {
			effectiveTotalSize = info.Size()
		}
		cfg.TotalSize = effectiveTotalSize
		if cfg.Artifact.ExpectedSHA256 != "" {
			if progState != nil {
				progState.Verifying.Store(true)
			}
			cfg.Artifact.Verification = "verifying"
			if cfg.ProgressCh != nil {
				safeSendProgress(cfg.ProgressCh, types.DownloadEvent{Type: types.EventSystem, DownloadID: cfg.ID, Message: "Verifying SHA-256", Artifact: cfg.Artifact}, ctx.Done())
			}
			digest, err := hashArtifact(ctx, finalDestPath+types.IncompleteSuffix)
			if progState != nil {
				progState.Verifying.Store(false)
			}
			if err != nil {
				return err
			}
			cfg.Artifact.SHA256 = digest
			if digest != cfg.Artifact.ExpectedSHA256 {
				cfg.Artifact.Verification = "mismatch"
				// A conclusive rejection invalidates even a fully synced file.
				// An interrupted hash above leaves the checkpoint retryable.
				if err := clearRangeCheckpoint(cfg, finalDestPath); err != nil {
					return errors.Join(types.ErrIntegrityMismatch, err)
				}
				return types.ErrIntegrityMismatch
			}
			cfg.Artifact.Verification = "verified"
		}
		var elapsed time.Duration
		if progState != nil {
			_, elapsed = progState.FinalizeSession(effectiveTotalSize)
		} else {
			elapsed = time.Since(start)
		}

		// Persist to history before sending event
		// Compute average download speed in bytes/sec
		var avgSpeed float64
		if elapsed.Seconds() > 0 {
			avgSpeed = float64(effectiveTotalSize) / elapsed.Seconds()
		}

		if cfg.ProgressCh != nil {
			var managed bool
			if beforeComplete != nil {
				var err error
				managed, err = beforeComplete(cfg.ID)
				if err != nil {
					return err
				}
			}
			rateLimit, rateLimitSet := currentRateLimit()
			if !sendCompletion(cfg.ProgressCh, types.DownloadEvent{
				Type: types.EventComplete, Artifact: cfg.Artifact,
				DownloadID:   cfg.ID,
				Filename:     finalFilename,
				Elapsed:      elapsed,
				Total:        effectiveTotalSize,
				AvgSpeed:     avgSpeed,
				RateLimit:    rateLimit,
				RateLimitSet: rateLimitSet,
			}, managed) {
				return errCompletionUndelivered
			}
		}
		return nil
	}

	if errors.Is(downloadErr, context.Canceled) || errors.Is(downloadErr, context.DeadlineExceeded) {
		utils.Debug("Download canceled cleanly")
		return downloadErr
	}

	return downloadErr
}

func clearRangeCheckpoint(cfg *types.DownloadRecord, finalDestPath string) error {
	checkpoint, err := store.LoadState(cfg.URL, finalDestPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("load range checkpoint: %w", err)
	}
	if checkpoint != nil {
		checkpoint.Status = ""
		checkpoint.Tasks = nil
		checkpoint.ChunkBitmap = nil
		checkpoint.ActualChunkSize = 0
		checkpoint.Downloaded = 0
		checkpoint.Elapsed = 0
		checkpoint.FileHash = ""
		if err := store.SaveStateWithOptions(cfg.URL, finalDestPath, checkpoint, store.SaveStateOptions{SkipFileHash: true}); err != nil {
			return fmt.Errorf("invalidate range checkpoint: %w", err)
		}
	}
	return nil
}

// Invalidate the checkpoint before discarding any bytes it references.
// A crash between the two operations must leave a restart from byte zero.
func resetForSingle(cfg *types.DownloadRecord, finalDestPath string) error {
	if err := clearRangeCheckpoint(cfg, finalDestPath); err != nil {
		return err
	}
	surgePath := finalDestPath + types.IncompleteSuffix
	if err := os.Truncate(surgePath, 0); err != nil {
		return fmt.Errorf("reset working file for range fallback: %w", err)
	}
	cfg.SupportsRange = false
	cfg.IsResume = false
	cfg.Tasks = nil
	cfg.ChunkBitmap = nil
	cfg.Downloaded = 0
	if state := progress.CfgProgress(cfg); state != nil {
		// We are restarting the same download. SessionReset would also
		// clear a pause requested while the checkpoint was being saved.
		state.ResetCoverage()
		state.Session.SessionReset()
		state.TakePendingResumeState()
	}
	return nil
}

// isUntouched reports whether nothing has been downloaded yet, so that an
// ordinary GET cannot discard resumable data.
func isUntouched(cfg *types.DownloadRecord, finalDestPath string) bool {
	if cfg.IsResume || cfg.Downloaded != 0 || len(cfg.Tasks) > 0 || len(cfg.ChunkBitmap) > 0 {
		return false
	}
	if state := progress.CfgProgress(cfg); state != nil && state.Bytes.Downloaded.Load() != 0 {
		return false
	}
	info, err := os.Lstat(finalDestPath + types.IncompleteSuffix)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

// shouldFallbackToSingle permits a restart only for confirmed range rejection,
// or for an unknown total size before any bytes are written.
// Pause, cancellation and disk-full errors take precedence in joined errors.
func shouldFallbackToSingle(err error, downloaded int64) bool {
	unknownSize := downloaded == 0 && errors.Is(err, types.ErrUnknownSize)
	return (unknownSize || errors.Is(err, types.ErrRangeUnsupported)) &&
		!errors.Is(err, types.ErrInvalidContentRange) &&
		!errors.Is(err, types.ErrFileIdentityChanged) &&
		!errors.Is(err, types.ErrPaused) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!types.IsInsufficientDiskSpace(err)
}

// Download is the CLI entry point (non-TUI) - convenience wrapper
func Download(ctx context.Context, url string, outPath string, progressCh chan<- types.DownloadEvent, id string) error {
	cfg := types.DownloadRecord{
		URL:           url,
		OutputPath:    outPath,
		ID:            id,
		ProgressCh:    progressCh,
		ProgressState: nil,
	}
	// Default runtime config
	cfg.Runtime = types.DefaultRuntimeConfig()
	return RunDownload(ctx, &cfg)
}
