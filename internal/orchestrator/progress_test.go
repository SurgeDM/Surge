package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestProgressAggregator_Loop(t *testing.T) {
	// 1. Setup a test server that blocks so the download stays active
	blockCh := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		<-blockCh // block the download
	}))
	defer ts.Close()
	defer close(blockCh)

	// 2. Setup Pool and EventBus
	progressCh := make(chan types.DownloadEvent, 10)
	pool := scheduler.New(progressCh, 1)
	defer pool.GracefulShutdown()
	eb := NewEventBus()
	defer eb.Shutdown()

	// 3. Start Aggregator
	settings := config.DefaultSettings()
	agg := NewProgressAggregator(pool, eb, settings)
	defer agg.Shutdown()

	// 4. Start Download
	state := progress.New("agg-test", 1024)
	tmpDir := t.TempDir()
	cfg := types.DownloadRecord{
		ID:            "agg-test",
		URL:           ts.URL,
		OutputPath:    tmpDir,
		Filename:      "test.txt",
		ProgressState: state,
		TotalSize:     1024,
		Runtime:       types.DefaultRuntimeConfig(),
	}
	if !pool.Add(cfg) {
		t.Fatal("scheduler refused active fixture")
	}
	queued := cfg
	queued.ID = "queued"
	queued.Filename = "queued.txt"
	queued.ProgressState = progress.New(queued.ID, queued.TotalSize)
	if !pool.Add(queued) {
		t.Fatal("scheduler refused queued fixture")
	}

	// Simulate the interval between crediting a write and publishing the counter.
	state.InitBitmap(1024, 512)
	state.Bitmap.UpdateChunkStatus(0, 512, types.ChunkCompleted)
	state.Bytes.Downloaded.Store(512)

	// 5. Subscribe and check for BatchProgressMsg
	sub, cleanup := eb.Subscribe()
	defer cleanup()

	timeout := time.After(2 * time.Second)
	for {
		select {
		case msg := <-sub:
			if msg.Type != types.EventBatchProgress {
				continue
			}
			if len(msg.BatchEvents) != 1 || msg.BatchEvents[0].DownloadID != cfg.ID {
				t.Fatalf("progress included a non-running transfer: %+v", msg.BatchEvents)
			}
			event := msg.BatchEvents[0]
			if event.BitmapWidth == 0 {
				continue
			}
			if event.Downloaded != 512 || event.ChunkProgress[0] != 512 ||
				len(event.CompletedRanges) != 1 || event.CompletedRanges[0].Length != 512 {
				t.Fatalf("inconsistent progress event: %+v", event)
			}
			return
		case <-timeout:
			t.Fatal("timed out waiting for BatchProgressMsg with 512 bytes downloaded")
		}
	}
}

func TestProgressAggregator_Settings(t *testing.T) {
	agg := NewProgressAggregator(nil, nil, nil)
	defer agg.Shutdown()

	if agg.getSpeedEmaAlpha() != SpeedSmoothingAlpha {
		t.Errorf("expected default alpha, got %v", agg.getSpeedEmaAlpha())
	}

	settings := config.DefaultSettings()
	settings.Performance.SpeedEmaAlpha.Value = 0.5
	agg.SetSettings(settings)

	if agg.getSpeedEmaAlpha() != 0.5 {
		t.Errorf("expected 0.5 alpha, got %v", agg.getSpeedEmaAlpha())
	}
}
