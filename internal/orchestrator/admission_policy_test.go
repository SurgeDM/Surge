package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

// setupPrecheckTest creates a lifecycle manager backed by a mock HTTP server
// and a temp destination directory. The caller overrides freeDiskBytes and
// defers the restore themselves. The returned server reports the given
// contentLength (0 means no Content-Length header).
func setupPrecheckTest(t *testing.T, contentLength int64) (*LifecycleManager, *httptest.Server, string) {
	t.Helper()
	testutil.SetupStateDB(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentLength > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)

	progressCh := make(chan types.DownloadEvent, 10)
	pool := scheduler.New(progressCh, 1)
	eb := NewEventBus()
	mgr := NewLifecycleManager(pool, eb, nil)
	t.Cleanup(mgr.Shutdown)

	destDir := t.TempDir()
	return mgr, ts, destDir
}

func TestEnqueuePrecheck_Rejects(t *testing.T) {
	mgr, ts, destDir := setupPrecheckTest(t, 10*1024*1024)

	orig := freeDiskBytes
	defer func() { freeDiskBytes = orig }()
	// Free = 1 MiB, buffer default = 500 MiB → 10 MiB file rejected.
	freeDiskBytes = func(path string) (int64, error) {
		return 1 * 1024 * 1024, nil
	}

	req := &DownloadRequest{
		URL:      ts.URL + "/testfile.bin",
		Filename: "testfile.bin",
		Path:     destDir,
	}

	_, _, err := mgr.Enqueue(context.Background(), req)
	if !errors.Is(err, types.ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace, got %v", err)
	}

	// Verify no .surge orphan was left behind.
	surgePath := filepath.Join(destDir, "testfile.bin") + types.IncompleteSuffix
	if _, statErr := os.Stat(surgePath); !os.IsNotExist(statErr) {
		t.Errorf("expected no .surge orphan, but file exists at %s", surgePath)
	}
}

func TestEnqueuePrecheck_FailOpen(t *testing.T) {
	mgr, ts, destDir := setupPrecheckTest(t, 10*1024*1024)

	orig := freeDiskBytes
	defer func() { freeDiskBytes = orig }()
	// freeDiskBytes returns an error → fail-open (proceed with download).
	freeDiskBytes = func(path string) (int64, error) {
		return 0, errors.New("statfs: operation not supported")
	}

	req := &DownloadRequest{
		URL:      ts.URL + "/testfile.bin",
		Filename: "testfile.bin",
		Path:     destDir,
	}

	id, _, err := mgr.Enqueue(context.Background(), req)
	if err != nil {
		t.Fatalf("fail-open should proceed with enqueue, got error: %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty ID on fail-open enqueue")
	}
}

func TestEnqueuePrecheck_UnknownSize(t *testing.T) {
	mgr, ts, destDir := setupPrecheckTest(t, 0)

	orig := freeDiskBytes
	defer func() { freeDiskBytes = orig }()
	// Even if free is tiny, unknown size skips precheck.
	freeDiskBytes = func(path string) (int64, error) {
		return 0, nil
	}

	req := &DownloadRequest{
		URL:      ts.URL + "/testfile.bin",
		Filename: "testfile.bin",
		Path:     destDir,
	}

	id, _, err := mgr.Enqueue(context.Background(), req)
	if err != nil {
		t.Fatalf("unknown size should skip precheck and proceed, got error: %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty ID on unknown-size enqueue")
	}
}

func TestEnqueue_ReleasesProbePermitBeforePublication(t *testing.T) {
	mgr, server, dir := setupPrecheckTest(t, 0)
	mgr.beforeQueuedPublish = func() {
		if slots, total := len(mgr.probeSem), cap(mgr.probeSem); slots != total {
			t.Errorf("available probe permits at publication = %d, want %d", slots, total)
		}
	}
	if _, _, err := mgr.Enqueue(context.Background(), &DownloadRequest{URL: server.URL, Path: dir}); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueue_RejectsInvalidIDBeforeProbing(t *testing.T) {
	mgr, _, dir := setupPrecheckTest(t, 0)
	const id = "invalid/id"
	_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: "unsupported://example.test/file", Path: dir}, id)
	if err == nil || !strings.Contains(err.Error(), "invalid download ID") {
		t.Fatalf("enqueue error = %v, want invalid download ID before probing the URL", err)
	}
}

func TestEnqueue_InheritsDefaultRateLimit(t *testing.T) {
	for _, tc := range []struct {
		setting string
		rate    int64
	}{{"0", 0}, {"2048 B/s", 2048}} {
		t.Run(tc.setting, func(t *testing.T) {
			mgr, server, dir := setupPrecheckTest(t, 0)
			settings := mgr.GetSettings()
			settings.Network.DefaultDownloadRateLimit.Value = tc.setting
			mgr.ApplySettings(settings)
			const id, nextRate = "inherited-rate", 4096
			mgr.beforeQueuedPublish = func() {
				if status := mgr.pool.GetStatus(id); status == nil || status.RateLimitSet || status.RateLimit != tc.rate {
					t.Errorf("initial queued status = %+v; want inherited rate %d", status, tc.rate)
				}
				next := mgr.GetSettings()
				next.Network.DefaultDownloadRateLimit.Value = "4096 B/s"
				mgr.ApplySettings(next)
				if status := mgr.pool.GetStatus(id); status == nil || status.RateLimitSet || status.RateLimit != nextRate {
					t.Errorf("queued status after changing the default = %+v", status)
				}
			}
			if _, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: server.URL, Path: dir}, id); err != nil {
				t.Fatal(err)
			}
			saved, err := store.GetDownload(id)
			if err != nil || saved == nil || saved.RateLimitSet {
				t.Errorf("expected a saved record with an inherited rate: %+v, %v", saved, err)
			}
		})
	}
}

func TestEnqueue_UsesOneSettingsSnapshot(t *testing.T) {
	mgr, server, dir := setupPrecheckTest(t, 1)
	settings := mgr.GetSettings()
	settings.Network.MaxConnectionsPerDownload.Value = 8
	mgr.ApplySettings(settings)
	changed := settings.Clone()
	changed.Network.MaxConnectionsPerDownload.Value = 2
	changed.Performance.SpeedEmaAlpha.Value = 0.8
	previous := freeDiskBytes
	t.Cleanup(func() { freeDiskBytes = previous })
	freeDiskBytes = func(string) (int64, error) {
		mgr.ApplySettings(changed)
		return 10 << 30, nil
	}
	id, _, err := mgr.Enqueue(context.Background(), &DownloadRequest{URL: server.URL, Path: dir, Workers: 4})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.GetDownload(id)
	if err != nil || saved == nil || saved.Workers != 4 {
		t.Errorf("saved worker override = %+v, %v; want 4 from the original snapshot", saved, err)
	}
	if got := mgr.aggregator.getSpeedEmaAlpha(); got != 0.8 {
		t.Errorf("aggregator smoothing = %v, want 0.8 after reload", got)
	}
}

func TestEnqueue_SerializesExplicitRateWithPersistence(t *testing.T) {
	mgr, server, dir := setupPrecheckTest(t, 0)
	const id, rate = "queued-rate-edit", 8192
	persisting, release := make(chan struct{}), make(chan struct{})
	releasePersistence := sync.OnceFunc(func() { close(release) })
	mgr.beforeQueuedPersist = func() { close(persisting); <-release }
	enqueued := make(chan error, 1)
	go func() {
		_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: server.URL, Path: dir}, id)
		enqueued <- err
		close(enqueued)
	}()
	defer func() {
		releasePersistence()
		if err := <-enqueued; err != nil {
			t.Errorf("enqueue during cleanup: %v", err)
		}
	}()
	select {
	case <-persisting:
	case <-time.After(3 * time.Second):
		t.Fatal("enqueue did not reach persistence")
	}
	updated := make(chan error, 1)
	go func() { updated <- mgr.SetRateLimit(id, rate); close(updated) }()
	defer func() {
		releasePersistence()
		if err := <-updated; err != nil {
			t.Errorf("rate edit during cleanup: %v", err)
		}
	}()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		mgr.downloadLocksMu.Lock()
		waiting := mgr.downloadLocks[id].users == 2
		mgr.downloadLocksMu.Unlock()
		if waiting {
			break
		}
		select {
		case err := <-updated:
			t.Fatalf("rate edit finished before admission: %v", err)
		case <-deadline:
			t.Fatal("rate edit never waited for admission")
		case <-ticker.C:
		}
	}
	releasePersistence()
	if err := <-enqueued; err != nil {
		t.Fatal(err)
	}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	if saved, err := store.GetDownload(id); err != nil || saved == nil || !saved.RateLimitSet || saved.RateLimit != rate {
		t.Fatalf("explicit rate did not survive admission: %+v, %v", saved, err)
	}
}
