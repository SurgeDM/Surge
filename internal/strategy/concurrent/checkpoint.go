package concurrent

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

const checkpointInterval = 5 * time.Second

// Limit concurrent flushes across downloads. Waiting helpers hold no snapshot
// or progress lock and can exit immediately on cancellation.
var checkpointSlot = make(chan struct{}, 1)

func (d *ConcurrentDownloader) runCheckpoints(ctx context.Context, file *os.File, mirrors []string, saved int64) {
	timer := time.NewTimer(checkpointInterval)
	defer timer.Stop()
	delay := checkpointInterval
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if d.State.Bytes.VerifiedProgress.Load() > saved {
			select {
			case checkpointSlot <- struct{}{}:
			case <-ctx.Done():
				return
			}
			downloaded, err := d.checkpoint(ctx, file, mirrors)
			<-checkpointSlot
			if err != nil {
				utils.Debug("Could not save crash recovery progress for %s: %v", d.ID, err)
				if delay == 2*checkpointInterval {
					select {
					case d.ProgressChan <- types.DownloadEvent{
						Type: types.EventSystem, DownloadID: d.ID,
						Message: "Cannot save recovery progress for " + filepath.Base(d.DestPath) + ". Retrying.",
					}:
					default:
					}
				}
				delay = min(2*delay, time.Minute)
			} else {
				saved = downloaded
				delay = checkpointInterval
			}
		}
		timer.Reset(delay)
	}
}

// Workers credit coverage only after WriteAt succeeds. Copy that coverage
// before syncing so writes racing with Sync are left for the next checkpoint.
func (d *ConcurrentDownloader) checkpoint(ctx context.Context, file *os.File, mirrors []string) (int64, error) {
	ranges := d.State.Bitmap.GetCompletedRanges()
	missing := make([]types.Task, 0, len(ranges)+1)
	var cursor, downloaded int64
	for _, r := range ranges {
		if cursor < r.Offset {
			missing = append(missing, types.Task{Offset: cursor, Length: r.Offset - cursor})
		}
		cursor = r.Offset + r.Length
		downloaded += r.Length
	}
	if cursor < d.TotalSize {
		missing = append(missing, types.Task{Offset: cursor, Length: d.TotalSize - cursor})
	}
	if downloaded == 0 || len(missing) == 0 {
		return downloaded, nil
	}

	_, _, elapsed, _, _, _ := d.State.GetProgress()
	record := d.resumeRecord(d.DestPath, d.TotalSize, downloaded, missing, mirrors, elapsed)
	record.Status = "downloading"
	if err := d.syncFile(file); err != nil {
		return 0, err
	}
	return downloaded, store.SaveCheckpoint(ctx, record)
}

func (d *ConcurrentDownloader) resumeRecord(destPath string, size, downloaded int64, tasks []types.Task, mirrors []string, elapsed time.Duration) *types.DownloadRecord {
	rateLimit, rateLimitSet := d.State.GetRateLimit()
	return &types.DownloadRecord{
		URL:          d.URL,
		ID:           d.ID,
		DestPath:     destPath,
		TotalSize:    size,
		Downloaded:   downloaded,
		Tasks:        tasks,
		Filename:     filepath.Base(destPath),
		Elapsed:      elapsed.Nanoseconds(),
		Mirrors:      mirrors,
		RateLimit:    rateLimit,
		RateLimitSet: rateLimitSet,
		Workers:      d.Runtime.GetWorkers(),
		MinChunkSize: d.Runtime.GetMinChunkSize(),
		Validators:   maps.Clone(d.Validators),
		Headers:      maps.Clone(d.Headers),
	}
}
