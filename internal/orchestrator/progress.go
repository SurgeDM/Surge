package orchestrator

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/types"
)

const (
	SpeedSmoothingAlpha = 0.3
	ReportInterval      = 150 * time.Millisecond
)

type ProgressAggregator struct {
	pool       *scheduler.Scheduler
	eventBus   *EventBus
	settingsMu sync.RWMutex
	settings   *config.Settings
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

func NewProgressAggregator(pool *scheduler.Scheduler, eventBus *EventBus, settings *config.Settings) *ProgressAggregator {
	ctx, cancel := context.WithCancel(context.Background())
	pa := &ProgressAggregator{
		pool:     pool,
		eventBus: eventBus,
		settings: settings,
		ctx:      ctx,
		cancel:   cancel,
	}
	pa.wg.Add(1)
	go pa.reportProgressLoop()
	return pa
}

func (pa *ProgressAggregator) SetSettings(settings *config.Settings) {
	pa.settingsMu.Lock()
	pa.settings = settings
	pa.settingsMu.Unlock()
}

func (pa *ProgressAggregator) getSpeedEmaAlpha() float64 {
	pa.settingsMu.RLock()
	settings := pa.settings
	pa.settingsMu.RUnlock()

	if settings == nil {
		return SpeedSmoothingAlpha
	}

	alpha := config.Resolve[float64](settings.Performance.SpeedEmaAlpha)
	if alpha <= 0 || alpha > 1 {
		return SpeedSmoothingAlpha
	}

	return alpha
}

type progressSample struct {
	speed         float64
	chunkSnapshot time.Time
	downloaded    int64
	updatedAt     time.Time
}

func (pa *ProgressAggregator) reportProgressLoop() {
	defer pa.wg.Done()
	samples := make(map[string]progressSample)
	ticker := time.NewTicker(ReportInterval)
	defer ticker.Stop()

	for {
		select {
		case <-pa.ctx.Done():
			return
		case <-ticker.C:
		}

		if pa.pool == nil || pa.eventBus == nil {
			continue
		}
		if !pa.eventBus.HasObservers() {
			clear(samples)
			continue
		}
		alpha := pa.getSpeedEmaAlpha()

		tickStarted := time.Now()
		transfers := pa.pool.RunningTransfers()
		batch := make([]types.DownloadEvent, 0, len(transfers))

		for _, transfer := range transfers {
			state := transfer.Progress
			if state.IsPaused() || state.Done.Load() {
				continue
			}

			downloaded, total, totalElapsed, _, connections, sessionStart := state.GetProgress()
			sessionDownloaded := downloaded - sessionStart

			var instantSpeed float64
			sample := samples[transfer.ID]
			if !sample.updatedAt.IsZero() {
				deltaDownloaded := sessionDownloaded - sample.downloaded
				deltaElapsed := time.Since(sample.updatedAt).Seconds()
				if deltaElapsed > 0 && deltaDownloaded >= 0 {
					instantSpeed = float64(deltaDownloaded) / deltaElapsed
				}
			}
			sample.downloaded = sessionDownloaded
			sample.updatedAt = time.Now()

			lastSpeed := sample.speed
			var currentSpeed float64
			if lastSpeed == 0 && instantSpeed > 0 {
				currentSpeed = instantSpeed
			} else if lastSpeed > 0 {
				currentSpeed = alpha*instantSpeed + (1-alpha)*lastSpeed
			}
			sample.speed = currentSpeed

			phase := "downloading"
			if state.Verifying.Load() {
				phase = "verifying"
				currentSpeed = 0
			}
			msg := types.DownloadEvent{Phase: phase,
				Type:        types.EventProgress,
				DownloadID:  transfer.ID,
				Downloaded:  downloaded,
				Total:       total,
				Speed:       currentSpeed,
				Elapsed:     totalElapsed,
				Connections: int(connections),
				RateLimited: state.RateLimited.Load(),
			}

			if time.Since(sample.chunkSnapshot) >= 500*time.Millisecond {
				bitmap, width, _, chunkSize, chunkProgress := state.GetBitmapSnapshot(true)
				if width > 0 && len(bitmap) > 0 {
					msg.ChunkBitmap = bitmap
					msg.BitmapWidth = width
					msg.ChunkSize = chunkSize
					msg.ChunkProgress = chunkProgress
					msg.CompletedRanges = state.Bitmap.GetCompletedRanges()
					sample.chunkSnapshot = time.Now()
				}
			}

			samples[transfer.ID] = sample
			batch = append(batch, msg)
		}

		maps.DeleteFunc(samples, func(_ string, sample progressSample) bool {
			return sample.updatedAt.Before(tickStarted)
		})

		if len(batch) > 0 {
			_ = pa.eventBus.Publish(types.DownloadEvent{Type: types.EventBatchProgress, BatchEvents: batch})
		}
	}
}

func (pa *ProgressAggregator) Shutdown() {
	pa.cancel()
	pa.wg.Wait()
}
