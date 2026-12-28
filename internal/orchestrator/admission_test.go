package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
