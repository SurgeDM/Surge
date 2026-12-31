package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestEnqueue_RejectedAdmissionDoesNotPersistOrPublish(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1")
	}))
	defer server.Close()
	pool := scheduler.New(make(chan types.DownloadEvent, 16), 1)
	pool.GracefulShutdown()
	bus := NewEventBus()
	events, _ := bus.Subscribe()
	mgr := NewLifecycleManager(pool, bus, nil)
	defer mgr.Shutdown()
	const id = "rejected-admission"
	_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{
		URL: server.URL, Path: dir, Filename: "rejected.bin",
		Headers: map[string]string{"Authorization": "test"},
	}, id)
	if !errors.Is(err, types.ErrIDExists) {
		t.Fatalf("error=%v, want ErrIDExists", err)
	}
	master, err := store.LoadMasterList()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range master.Downloads {
		if record.ID == id {
			t.Fatal("rejected task left persisted record")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "rejected.bin") + types.IncompleteSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected working file remains: %v", err)
	}
	mgr.Shutdown() // Drain publications before inspecting the subscriber.
	for event := range events {
		if event.Type == types.EventQueued && event.DownloadID == id {
			t.Fatal("rejected task published EventQueued")
		}
	}
}

func TestEnqueue_RejectsPersistedIDWithoutOverwriting(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Length", "1") }))
	defer server.Close()
	old := types.DownloadRecord{ID: "persisted-id", URL: "https://example.com/old", Status: "completed"}
	if err := store.AddToMasterList(old); err != nil {
		t.Fatal(err)
	}
	pool := scheduler.New(make(chan types.DownloadEvent, 16), 1)
	mgr := NewLifecycleManager(pool, nil, nil)
	defer mgr.Shutdown()
	_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: server.URL, Path: dir, Filename: "new.bin"}, old.ID)
	if !errors.Is(err, types.ErrIDExists) {
		t.Fatalf("error = %v, want ErrIDExists", err)
	}
	list, err := store.LoadMasterList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Downloads) != 1 || list.Downloads[0].URL != old.URL || list.Downloads[0].Status != old.Status {
		t.Fatalf("persisted record changed: %+v", list.Downloads)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.bin") + types.IncompleteSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("working file remains: %v", err)
	}
}

func TestEnqueue_RejectsWhenQueuedRecordCannotBeSaved(t *testing.T) {
	stateDir := testutil.SetupStateDB(t)
	destdir := t.TempDir()

	if err := os.Mkdir(filepath.Join(stateDir, "master.gob"), 0o755); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(server.Close)

	bus := NewEventBus()
	pool := scheduler.New(bus.InputCh, 1)
	mgr := NewLifecycleManager(pool, bus, nil)
	t.Cleanup(mgr.Shutdown)
	const id = "failed-enqueue"
	_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{
		URL:      server.URL,
		Path:     destdir,
		Filename: "example.bin",
	}, id)

	if err == nil {
		t.Error("enqueue succeeded despite failed queued-record persistence")
	}

	workingPath := filepath.Join(destdir, "example.bin") + types.IncompleteSuffix
	_, staterr := os.Stat(workingPath)
	if staterr == nil || !errors.Is(staterr, os.ErrNotExist) {
		t.Errorf("working file %q remains after failed enqueue: %v", workingPath, staterr)
	}

}

func TestEnqueue_RejectsIDAlreadyInStore(t *testing.T) {
	testutil.SetupStateDB(t)
	destdir := t.TempDir()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(server.Close)

	id := "saved-id"
	bus := NewEventBus()
	pool := scheduler.New(bus.InputCh, 1)
	mgr := NewLifecycleManager(pool, bus, nil)
	t.Cleanup(mgr.Shutdown)

	savedrecord := types.DownloadRecord{
		ID:       id,
		Filename: "old.bin",
		DestPath: filepath.Join(destdir, "old.bin"),
		Status:   "paused",
	}
	testutil.SeedMasterList(t, savedrecord)

	_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{
		URL:      server.URL,
		Path:     destdir,
		Filename: "new.bin",
	}, id)

	if !errors.Is(err, types.ErrIDExists) {
		t.Errorf("EnqueueWithID error = %v, want ErrIDExists", err)
	}

	saved, err := store.GetDownload(id)
	if err != nil {
		t.Fatalf("GetDownload(%q): %v", id, err)
	}
	if saved == nil {
		t.Fatalf("GetDownload(%q): saved record is missing", id)
	}
	if saved.Filename != "old.bin" || saved.Status != "paused" {
		t.Errorf("saved record is %q with status %q, want %q with status %q",
			saved.Filename, saved.Status, "old.bin", "paused")
	}

}

func TestEnqueue_PersistsOverridesWithHeaders(t *testing.T) {
	testutil.SetupStateDB(t)
	destDir := t.TempDir()
	workerStarted := make(chan struct{}, 1)
	releaseWorker := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blocker" {
			workerStarted <- struct{}{}
			<-releaseWorker
		}
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(server.Close)

	const wantWorkers = 2
	const wantChunkSize int64 = 1 << 20
	settings := config.DefaultSettings()
	settings.Network.MaxConnectionsPerDownload.Value = wantWorkers
	bus := NewEventBus()
	pool := scheduler.New(bus.InputCh, 1)
	mgr := NewLifecycleManager(pool, bus, settings)
	t.Cleanup(mgr.Shutdown)
	t.Cleanup(func() { close(releaseWorker) })

	// Occupy the only worker so the queued job cannot change its saved state.
	if err := os.WriteFile(filepath.Join(destDir, "blocker.bin")+types.IncompleteSuffix, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !pool.Add(types.DownloadRecord{
		ID:            "blocker",
		URL:           server.URL + "/blocker",
		OutputPath:    destDir,
		Filename:      "blocker.bin",
		ProgressState: progress.New("blocker", 1),
		Runtime:       types.DefaultRuntimeConfig(),
	}) {
		t.Fatal("scheduler refused blocker download")
	}
	select {
	case <-workerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("blocker download did not start")
	}

	url := server.URL + "/queued"
	id, filename, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{
		URL:          url,
		Path:         destDir,
		Filename:     "queued.bin",
		Headers:      map[string]string{"Authorization": "test"},
		Workers:      wantWorkers + 1,
		MinChunkSize: wantChunkSize,
	}, "queued-overrides")
	if err != nil {
		t.Fatal(err)
	}

	master, err := store.GetDownload(id)
	if err != nil || master == nil {
		t.Fatalf("load master record for %q: record=%v, err=%v", id, master, err)
	}
	if master.Status != "queued" {
		t.Fatalf("master record status = %q, want queued", master.Status)
	}
	if master.Workers != wantWorkers || master.MinChunkSize != wantChunkSize {
		t.Errorf("master record overrides = (%d, %d), want (%d, %d)", master.Workers, master.MinChunkSize, wantWorkers, wantChunkSize)
	}

	detail, err := store.LoadState(url, filepath.Join(destDir, filename))
	if err != nil || detail == nil {
		t.Fatalf("load detail record for %q: record=%v, err=%v", id, detail, err)
	}
	if detail.Workers != wantWorkers || detail.MinChunkSize != wantChunkSize {
		t.Errorf("detail record overrides = (%d, %d), want (%d, %d)", detail.Workers, detail.MinChunkSize, wantWorkers, wantChunkSize)
	}
}

func TestEnqueue_PersistenceDoesNotHoldSchedulerLock(t *testing.T) {
	mgr, server, destDir := setupPrecheckTest(t, 0)
	persisting, release := make(chan struct{}), make(chan struct{})
	mgr.beforeQueuedPersist = func() { close(persisting); <-release }
	finished := make(chan struct{})
	var enqueueErr error
	go func() {
		defer close(finished)
		_, _, enqueueErr = mgr.EnqueueWithID(context.Background(), &DownloadRequest{
			URL: server.URL, Path: destDir, Filename: "queued.bin",
			Headers: map[string]string{"Authorization": "test"},
		}, "queued-id")
	}()
	defer func() {
		close(release)
		<-finished
		if enqueueErr != nil {
			t.Errorf("enqueue failed: %v", enqueueErr)
		}
	}()
	select {
	case <-persisting:
	case <-time.After(3 * time.Second):
		t.Fatal("enqueue did not reach persistence")
	}
	read := make(chan struct{})
	go func() { mgr.pool.GetStatus("unrelated-id"); close(read) }()
	select {
	case <-read:
	case <-time.After(time.Second):
		t.Fatal("queued persistence blocked an unrelated scheduler read")
	}
}

func TestEnqueue_PublishesQueuedBeforeStarted(t *testing.T) {
	mgr, server, destDir := setupPrecheckTest(t, 0)
	events, unsubscribe := mgr.eventBus.Subscribe()
	t.Cleanup(unsubscribe)

	publishing, release := make(chan struct{}), make(chan struct{})
	releasePublication := sync.OnceFunc(func() { close(release) })
	mgr.beforeQueuedPublish = func() { close(publishing); <-release }
	const id = "queued-first"
	const otherID = "other-job"
	finished := make(chan struct{})
	var enqueueErr error
	go func() {
		defer close(finished)
		_, _, enqueueErr = mgr.EnqueueWithID(context.Background(), &DownloadRequest{
			URL: server.URL, Path: destDir, Filename: "queued.bin",
		}, id)
	}()
	defer func() {
		releasePublication()
		<-finished
		if enqueueErr != nil {
			t.Errorf("enqueue failed: %v", enqueueErr)
		}
	}()
	deadline := time.After(5 * time.Second)
	select {
	case <-publishing:
	case <-deadline:
		t.Fatal("enqueue did not reach queued publication")
	}

	// The single worker can start this later job while the first publication is gated.
	if err := precreateWorkingFile(destDir, "other.bin"); err != nil {
		t.Fatal(err)
	}
	if !mgr.pool.Add(types.DownloadRecord{
		ID: otherID, URL: server.URL + "/other", OutputPath: destDir, Filename: "other.bin",
		ProgressCh: mgr.eventBus.InputCh, ProgressState: progress.New(otherID, 0),
	}) {
		t.Fatal("scheduler refused the unrelated job")
	}
	nextEvent := func() types.DownloadEvent {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("event subscription closed")
			}
			return event
		case <-deadline:
			t.Fatal("timed out waiting for download events")
			return types.DownloadEvent{}
		}
	}
	for {
		event := nextEvent()
		if event.DownloadID == id && event.Type == types.EventStarted {
			t.Fatal("download started while its queued publication was blocked")
		}
		if event.DownloadID == otherID && event.Type == types.EventStarted {
			break
		}
	}
	releasePublication()
	for _, want := range []types.EventType{types.EventQueued, types.EventStarted} {
		for {
			event := nextEvent()
			if event.DownloadID != id || (event.Type != types.EventQueued && event.Type != types.EventStarted) {
				continue
			}
			if event.Type != want {
				t.Fatalf("got %v, want %v", event.Type, want)
			}
			break
		}
	}
}

func TestEnqueue_CancellationAtAdmissionBoundary(t *testing.T) {
	for _, stage := range []string{"disk precheck", "before persistence", "after persistence"} {
		t.Run(stage, func(t *testing.T) {
			mgr, server, destDir := setupPrecheckTest(t, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			originalFreeDiskBytes := freeDiskBytes
			t.Cleanup(func() { freeDiskBytes = originalFreeDiskBytes })
			freeDiskBytes = func(string) (int64, error) {
				if stage == "disk precheck" {
					cancel()
				}
				return 10 << 30, nil
			}
			switch stage {
			case "before persistence":
				mgr.beforeQueuedPersist = cancel
			case "after persistence":
				mgr.beforeQueuedPublish = cancel
			}

			const id = "cancel-at-admission"
			gotID, _, err := mgr.EnqueueWithID(ctx, &DownloadRequest{
				URL: server.URL, Path: destDir, Filename: "cancel.bin",
				Headers: map[string]string{"Authorization": "test"},
			}, id)
			saved, storeErr := store.GetDownload(id)
			if storeErr != nil {
				t.Fatal(storeErr)
			}
			if stage == "after persistence" {
				if err != nil || gotID != id || saved == nil {
					t.Fatalf("committed enqueue: id=%q err=%v saved=%v", gotID, err, saved != nil)
				}
				return
			}
			if !errors.Is(err, context.Canceled) || gotID != "" {
				t.Errorf("uncommitted enqueue: id=%q err=%v, want cancellation", gotID, err)
			}
			if saved != nil || mgr.pool.GetStatus(id) != nil {
				t.Error("canceled admission left a download in the store or scheduler")
			}
			if _, err := os.Stat(filepath.Join(destDir, "cancel.bin") + types.IncompleteSuffix); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("canceled admission left its working file: stat error = %v", err)
			}
		})
	}
}

func TestEnqueue_ShutdownCancelsBlockedProbe(t *testing.T) {
	probeStarted, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeStarted <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	mgr := NewLifecycleManager(scheduler.New(nil, 1), nil, nil)
	t.Cleanup(mgr.Shutdown)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	var enqueueErr error
	destDir := t.TempDir()
	go func() {
		defer close(finished)
		_, _, enqueueErr = mgr.Enqueue(ctx, &DownloadRequest{URL: server.URL, Path: destDir})
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-probeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("probe never reached the server")
	}
	mgr.Shutdown()
	select {
	case <-finished:
		if !errors.Is(enqueueErr, context.Canceled) {
			t.Fatalf("enqueue error = %v, want cancellation", enqueueErr)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown left the probe blocked")
	}
}
