package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestRemovalPersistsWithUnreadObserver(t *testing.T) {
	root := setupEventStateDB(t)
	bus := NewEventBus()
	_, stopObserver := bus.Subscribe()
	defer stopObserver()
	core, _ := bus.SubscribeLifecycle()
	mgr := NewLifecycleManager(nil, bus, nil)
	defer mgr.Shutdown()
	done := make(chan struct{})
	go func() { defer close(done); mgr.StartEventWorker(core) }()
	path := filepath.Join(root, "removed.bin")
	entry := types.DownloadRecord{ID: "remove-id", URL: "https://example.com/file", DestPath: path, Filename: "removed.bin", Status: "paused"}
	if err := store.AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+types.IncompleteSuffix, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStateWithOptions(entry.URL, path, &entry, store.SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	for range eventQueueCapacity * 2 {
		if err := bus.Publish(types.DownloadEvent{Type: types.EventSystem, Message: "unread observer"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.Cancel(entry.ID); err != nil {
		t.Fatal(err)
	}
	mgr.Shutdown()
	<-done
	if got, err := store.GetDownload(entry.ID); err != nil || got != nil {
		t.Fatalf("deleted record survived: %+v %v", got, err)
	}
	if saved, err := store.LoadState(entry.URL, path); !errors.Is(err, os.ErrNotExist) || saved != nil {
		t.Fatalf("resume metadata survived: %+v %v", saved, err)
	}
	if states, err := store.LoadStates([]string{entry.ID}); err != nil || states[entry.ID] != nil {
		t.Fatalf("orphaned resume detail survived: %+v %v", states, err)
	}
	if _, err := os.Stat(path + types.IncompleteSuffix); !os.IsNotExist(err) {
		t.Fatalf("partial file survived: %v", err)
	}
}

func TestRemovalWaitsForQueuedPublicationWithoutBlockingOtherDownloads(t *testing.T) {
	root := setupEventStateDB(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "3")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("abc"))
		}
	}))
	defer fixture.Close()
	bus := NewEventBus()
	pool := scheduler.New(bus.InputCh, 1)
	mgr := NewLifecycleManager(pool, bus, nil)
	core, _ := bus.SubscribeLifecycle()
	done := make(chan struct{})
	go func() { defer close(done); mgr.StartEventWorker(core) }()
	observer, stopObserver := bus.Subscribe()
	defer stopObserver()
	admitted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releasePublication := func() { releaseOnce.Do(func() { close(release) }) }
	enqueued, removed, other := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	removedStarted, otherStarted := false, false
	defer func() {
		releasePublication()
		if err := <-enqueued; err != nil {
			t.Errorf("enqueue during cleanup: %v", err)
		}
		if removedStarted {
			if err := <-removed; err != nil {
				t.Errorf("removal during cleanup: %v", err)
			}
		}
		if otherStarted {
			if err := <-other; err != nil {
				t.Errorf("unrelated removal during cleanup: %v", err)
			}
		}
		mgr.Shutdown()
		<-done
	}()
	mgr.beforeQueuedPublish = func() { close(admitted); <-release }
	const id = "publication-race"
	go func() {
		defer close(enqueued)
		_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: fixture.URL, Path: root, Filename: "race.bin"}, id)
		enqueued <- err
	}()
	select {
	case <-admitted:
	case <-time.After(3 * time.Second):
		t.Fatal("download was not admitted")
	}
	removedStarted = true
	go func() { defer close(removed); removed <- mgr.Cancel(id) }()

	// The delayed announcement for this ID must not block unrelated operations
	// or reads of the scheduler while its same-ID removal waits.
	otherStarted = true
	go func() { defer close(other); pool.GetStatus(id); other <- mgr.Cancel("unrelated-id") }()
	select {
	case err := <-other:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("publication blocked other downloads")
	}
	select {
	case err := <-removed:
		t.Fatalf("removal overtook queued publication: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	releasePublication()
	select {
	case err := <-enqueued:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("enqueue did not finish")
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("removal did not finish")
	}
	queuedSeen := false
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
observe:
	for {
		select {
		case event, ok := <-observer:
			if !ok {
				t.Fatal("observer closed before removal")
			}
			if event.DownloadID != id {
				continue
			}
			if event.Type == types.EventQueued {
				queuedSeen = true
			}
			if event.Type == types.EventRemoved {
				if !queuedSeen {
					t.Fatal("observer received removal before queued notification")
				}
				break observe
			}
		case <-deadline.C:
			t.Fatal("removal event was not delivered")
		}
	}
	mgr.Shutdown()
	<-done
	if entry, err := store.GetDownload(id); err != nil || entry != nil {
		t.Fatalf("late queue event resurrected deleted record: %+v %v", entry, err)
	}
	mgr.downloadLocksMu.Lock()
	remaining := len(mgr.downloadLocks)
	mgr.downloadLocksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("retained locks for %d finished operations", remaining)
	}
}

func TestEnqueuePublicationBackpressureDoesNotHoldSchedulerLock(t *testing.T) {
	root := setupEventStateDB(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("x"))
		}
	}))
	defer fixture.Close()
	ctx, cancel := context.WithCancel(context.Background())
	// With no dispatcher, every publication blocks at ingress, as it would
	// when persistence fills its queues. Scheduler reads must still work.
	bus := &EventBus{InputCh: make(chan types.DownloadEvent), ctx: ctx, cancel: cancel, listeners: make(map[*eventSubscription]struct{})}
	pool := scheduler.New(bus.InputCh, 1)
	mgr := NewLifecycleManager(pool, bus, nil)
	admitted, enqueued := make(chan struct{}), make(chan error, 1)
	mgr.beforeQueuedPublish = func() { close(admitted) }
	var drainOnce sync.Once
	drained := make(chan struct{})
	unblock := func() {
		drainOnce.Do(func() {
			go func() {
				defer close(drained)
				for range bus.InputCh {
				}
			}()
		})
		cancel()
	}
	defer func() {
		unblock()
		if err := <-enqueued; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("enqueue during cleanup: %v", err)
		}
		mgr.Shutdown()
		<-drained
	}()
	go func() {
		defer close(enqueued)
		_, _, err := mgr.EnqueueWithID(context.Background(), &DownloadRequest{URL: fixture.URL, Path: root, Filename: "blocked.bin"}, "blocked-id")
		enqueued <- err
	}()
	select {
	case <-admitted:
	case <-time.After(3 * time.Second):
		t.Fatal("enqueue did not reach publication")
	}
	read := make(chan struct{})
	go func() { pool.GetStatus("blocked-id"); close(read) }()
	select {
	case <-read:
	case <-time.After(time.Second):
		t.Error("blocked event publisher retained the scheduler lock")
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); mgr.Shutdown() }()
	select {
	case err := <-enqueued:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not unblock enqueue")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if saved, err := store.GetDownload("blocked-id"); err != nil || saved == nil || saved.Status != "queued" {
		t.Fatalf("shutdown lost the committed queued download: %+v, %v", saved, err)
	}
	select {
	case <-read:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler read did not unblock")
	}
}

func TestRemovalSettlesBeforeObserverNotification(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "committed"
		if fail {
			name = "store failure"
		}
		t.Run(name, func(t *testing.T) {
			root := setupEventStateDB(t)
			bus := NewEventBus()
			pool := scheduler.New(bus.InputCh, 1)
			mgr := NewLifecycleManager(pool, bus, nil)
			core, stopCore := bus.SubscribeLifecycle()
			defer mgr.Shutdown()
			defer stopCore()
			observer, stopObserver := bus.Subscribe()
			defer stopObserver()

			const id = "removal-pending"
			path := filepath.Join(root, "partial")
			partial := path + types.IncompleteSuffix
			if err := os.WriteFile(partial, []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := store.AddToMasterList(types.DownloadRecord{ID: id, URL: "https://example.test/file", DestPath: path, Status: "paused"}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Cancel(id); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Resume(id); !errors.Is(err, types.ErrRemoving) {
				t.Fatalf("resume during removal = %v", err)
			}
			if errs := mgr.ResumeBatch([]string{id}); len(errs) != 1 || !errors.Is(errs[0], types.ErrRemoving) {
				t.Fatalf("batch resume during removal = %v", errs)
			}
			if err := bus.Publish(types.DownloadEvent{Type: types.EventSystem, Message: "barrier"}); err != nil {
				t.Fatal(err)
			}
			receive := func(ch <-chan types.DownloadEvent) types.DownloadEvent {
				t.Helper()
				select {
				case event := <-ch:
					return event
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for event")
					return types.DownloadEvent{}
				}
			}
			if event := receive(observer); event.Message != "barrier" {
				t.Fatalf("observer received an unsettled removal: %+v", event)
			}
			event := receive(core)
			if fail {
				store.CloseDB()
			}
			mgr.handleRemoval(event, func(result types.DownloadEvent) {
				if pending := mgr.isRemoving(id); pending != !fail {
					t.Errorf("removal pending at publication = %t, want %t", pending, !fail)
				}
				bus.publishLifecycleResult(result)
			})
			result := receive(observer)
			if fail {
				if result.Type != types.EventSystem || !result.ResyncRequired || !strings.Contains(result.Message, "delete download state") {
					t.Fatalf("unexpected removal failure: %+v", result)
				}
				if _, err := os.Stat(partial); err != nil {
					t.Fatalf("working file lost after failed removal: %v", err)
				}
			} else {
				if result.Type != types.EventRemoved || result.DownloadID != id {
					t.Fatalf("unexpected removal result: %+v", result)
				}
				if _, err := os.Stat(partial); !os.IsNotExist(err) {
					t.Fatalf("working file survived removal: %v", err)
				}
				if err := mgr.Resume(id); !errors.Is(err, types.ErrNotFound) {
					t.Fatalf("resume after removal = %v", err)
				}
			}
			if mgr.isRemoving(id) {
				t.Fatal("removal guard was retained")
			}
		})
	}
}

func TestCancelReportsPublicationFailure(t *testing.T) {
	setupEventStateDB(t)
	bus := NewEventBus()
	mgr := NewLifecycleManager(nil, bus, nil)
	defer mgr.Shutdown()

	const id = "closed-removal-bus"
	if err := store.AddToMasterList(types.DownloadRecord{ID: id, Status: "paused"}); err != nil {
		t.Fatal(err)
	}
	bus.Shutdown()
	if err := mgr.Cancel(id); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel with a closed bus = %v", err)
	}
	if mgr.isRemoving(id) {
		t.Fatal("failed publication left the removal pending")
	}
}

func TestCancelStopsQueuedTransferWhenStoreReadFails(t *testing.T) {
	root := setupEventStateDB(t)
	if err := os.WriteFile(filepath.Join(root, "master.gob"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	pool := scheduler.New(nil, 1)
	mgr := NewLifecycleManager(pool, nil, nil)
	defer mgr.Shutdown()

	const id = "cancel-corrupt-store"
	// Keep the transfer reserved but unrunnable until Cancel has been checked.
	accepted, err := pool.AddWithBeforeStart(types.DownloadRecord{ID: id}, func() error {
		cancelErr := mgr.Cancel(id)
		if status := pool.GetStatus(id); status != nil {
			t.Errorf("transfer survived failed store read: %+v", status)
		}
		return cancelErr
	})
	if accepted || err == nil {
		t.Fatalf("accepted = %t, error = %v; want a store read error", accepted, err)
	}
}

func TestPurgeRetriesBlockedDetailCleanupAfterRestart(t *testing.T) {
	root := setupEventStateDB(t)
	mgr := NewLifecycleManager(nil, nil, nil)
	t.Cleanup(mgr.Shutdown)
	entry := types.DownloadRecord{ID: "retry-detail", DestPath: filepath.Join(root, "file"), Status: "completed"}
	if err := store.AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry.DestPath, []byte("artifact"), 0600); err != nil {
		t.Fatal(err)
	}
	detail := filepath.Join(root, "details", entry.ID+".gob")
	if err := os.Mkdir(detail, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(detail, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.PurgeAndWait(entry.ID); err == nil {
		t.Fatal("purge succeeded while detail cleanup was blocked")
	}
	mgr.Shutdown()
	store.CloseDB()
	store.Configure(filepath.Join(root, "surge.db"))
	mgr = NewLifecycleManager(nil, nil, nil)
	defer mgr.Shutdown()
	if err := mgr.PurgeAndWait(entry.ID); err == nil {
		t.Fatal("retry after restart lost the blocked purge")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := mgr.PurgeAndWait(entry.ID); err != nil {
		t.Fatal(err)
	}
	if record, err := store.GetDownload(entry.ID); err != nil || record != nil {
		t.Fatalf("record after purge = %+v, %v", record, err)
	}
	for _, path := range []string{detail, entry.DestPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("cleanup left %s: %v", path, err)
		}
	}
}

func TestCancelRetriesPartialCleanupAfterStateDeletion(t *testing.T) {
	for _, name := range []string{"original", "replacement", "shutdown"} {
		t.Run(name, func(t *testing.T) {
			root := setupEventStateDB(t)
			bus := NewEventBus()
			mgr := NewLifecycleManager(nil, bus, nil)
			defer mgr.Shutdown()
			core, stopCore := bus.SubscribeLifecycle()
			defer stopCore()
			observer, stopObserver := bus.Subscribe()
			defer stopObserver()

			const id = "retry-partial-cleanup"
			path := filepath.Join(root, "file.bin")
			partial := path + types.IncompleteSuffix
			// Removing a nonempty directory fails even when tests run as root.
			if err := os.Mkdir(partial, 0700); err != nil {
				t.Fatal(err)
			}
			child := filepath.Join(partial, "blocker")
			if err := os.WriteFile(child, []byte("blocker"), 0600); err != nil {
				t.Fatal(err)
			}
			entry := types.DownloadRecord{ID: id, DestPath: path, Filename: "file.bin", Status: "paused"}
			if err := store.AddToMasterList(entry); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Cancel(id); err != nil {
				t.Fatal(err)
			}
			select {
			case event := <-core:
				mgr.handleRemoval(event, func(result types.DownloadEvent) {
					if result.Type != types.EventSystem || !strings.Contains(result.Message, "remove incomplete file") {
						t.Fatalf("unexpected cleanup result: %+v", result)
					}
				})
			case <-time.After(3 * time.Second):
				t.Fatal("removal request was not delivered")
			}
			if saved, err := store.GetDownload(id); err != nil || saved != nil {
				t.Fatalf("metadata survived the cleanup failure: %+v, %v", saved, err)
			}
			state, pending := mgr.pendingRemoval(id)
			cleanup := state.cleanup
			if !pending || cleanup == nil || len(cleanup.files) != 1 || cleanup.files[0].identity == nil {
				t.Fatal("failed removal did not retain an open file handle")
			}
			handle, ok := cleanup.files[0].identity.(*os.File)
			if !ok {
				t.Skip("platform uses a hard-link identity")
			}
			if name == "shutdown" {
				mgr.Shutdown()
				if handle.Fd() != ^uintptr(0) {
					t.Fatal("file handle remained open after shutdown")
				}
				lateCleanup := prepareTestPartialCleanup(t, path)
				lateHandle := lateCleanup.files[0].identity.(*os.File)
				mgr.finishRemoval(id, lateCleanup, os.ErrPermission)
				if lateHandle.Fd() != ^uintptr(0) {
					t.Fatal("cleanup completing after shutdown left its file handle open")
				}
				if mgr.isRemoving(id) {
					t.Fatal("late cleanup was retained after shutdown")
				}
				return
			}
			if err := mgr.Cancel(id); err == nil || !strings.Contains(err.Error(), "remove incomplete file") {
				t.Fatalf("retry with the blocker still present = %v", err)
			}
			if name == "replacement" {
				if runtime.GOOS == "windows" {
					// Windows can keep a deleted name reserved while its handle is open.
					if err := os.Rename(partial, filepath.Join(root, "old-partial")); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Remove(child); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(partial); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(partial, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(child); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Cancel(id); err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-observer:
				if result.Type != types.EventRemoved || result.DownloadID != id || result.DestPath != path {
					t.Fatalf("unexpected retry result: %+v", result)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("successful retry did not publish removal")
			}
			if mgr.isRemoving(id) {
				t.Fatal("successful retry retained its cleanup target")
			}
			if handle.Fd() != ^uintptr(0) {
				t.Fatal("file handle remained open after successful cleanup")
			}
			if name == "replacement" {
				if data, err := os.ReadFile(partial); err != nil || string(data) != "replacement" {
					t.Fatalf("replacement file = %q, %v", data, err)
				}
			} else if _, err := os.Stat(partial); !os.IsNotExist(err) {
				t.Fatalf("partial file survived retry: %v", err)
			}
		})
	}
}

func prepareTestPartialCleanup(t *testing.T, destPath string) *removalCleanup {
	t.Helper()
	cleanup := &removalCleanup{event: types.DownloadEvent{DestPath: destPath}, metadataDeleted: true}
	t.Cleanup(cleanup.close)
	if err := cleanup.prepare(); err != nil {
		t.Fatalf("open cleanup target: %v", err)
	}
	if len(cleanup.files) != 1 {
		t.Fatalf("expected one cleanup file, got %d", len(cleanup.files))
	}
	return cleanup
}

func TestPartialCleanupRechecksIdentityOnEachAttempt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	partial := path + types.IncompleteSuffix
	if err := os.Mkdir(partial, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "blocker"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cleanup := prepareTestPartialCleanup(t, path)
	err := cleanup.remove(func(path string, attempt func(string) error) error {
		if err := attempt(path); err == nil {
			t.Fatal("first attempt removed a nonempty directory")
		}
		// Replace the path while the remover is between attempts.
		if err := os.Rename(path, filepath.Join(root, "old-partial")); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
			return err
		}
		return attempt(path)
	})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(partial); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement after retry = %q, %v", data, err)
	}
}

func TestCancelRemovesPartialWithoutReadingContents(t *testing.T) {
	for _, kind := range []string{"unreadable", "symlink", "dangling symlink"} {
		t.Run(kind, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("requires Unix permission bits and symlink creation")
			}
			root := setupEventStateDB(t)
			mgr := NewLifecycleManager(nil, nil, nil)
			defer mgr.Shutdown()

			path := filepath.Join(root, "file")
			partial := path + types.IncompleteSuffix
			target := filepath.Join(root, "target")
			switch kind {
			case "unreadable":
				if err := os.WriteFile(partial, []byte("partial"), 0000); err != nil {
					t.Fatal(err)
				}
			case "symlink", "dangling symlink":
				if kind == "symlink" {
					if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, partial); err != nil {
					t.Fatal(err)
				}
			}

			const id = "cancel-without-read"
			if err := store.AddToMasterList(types.DownloadRecord{ID: id, DestPath: path, Status: "paused"}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Cancel(id); err != nil {
				t.Fatalf("cancel %s partial: %v", kind, err)
			}
			if _, err := os.Lstat(partial); !os.IsNotExist(err) {
				t.Fatalf("partial remains after cancel: %v", err)
			}
			if saved, err := store.GetDownload(id); err != nil || saved != nil {
				t.Fatalf("download state after cancel: %+v, %v", saved, err)
			}
			if kind == "symlink" {
				if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
					t.Fatalf("symlink target = %q, %v", data, err)
				}
			}
		})
	}
}

func TestCancelAndWaitUnblocksWhenEventBusCloses(t *testing.T) {
	setupEventStateDB(t)
	bus := NewEventBus()
	mgr := NewLifecycleManager(nil, bus, nil)
	defer mgr.Shutdown()
	core, stopCore := bus.SubscribeLifecycle()
	defer stopCore()
	const id = "interrupted-removal"
	if err := store.AddToMasterList(types.DownloadRecord{ID: id, Status: "paused"}); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() { result <- mgr.CancelAndWait(id) }()
	select {
	case event := <-core:
		if event.Type != types.EventRemoved || event.DownloadID != id {
			t.Fatalf("unexpected queued removal: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("removal request was not published")
	}
	// No worker can settle the request after the bus closes.
	bus.Shutdown()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted removal returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting caller was left blocked")
	}
}
