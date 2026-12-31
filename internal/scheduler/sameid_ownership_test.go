package scheduler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
)

// newTestSchedulerWithoutWorkers returns a Scheduler with a pre-populated
// downloads map and no worker goroutines, so tests can drive Add and queue
// state deterministically.
func newTestSchedulerWithoutWorkers(configs map[string]types.DownloadRecord) *Scheduler {
	downloads := make(map[string]*activeDownload, len(configs))
	for id, cfg := range configs {
		downloads[id] = &activeDownload{config: cfg}
	}
	p := &Scheduler{
		downloads:        downloads,
		queued:           make(map[string]*queuedTask),
		globalLimiter:    transport.NewRateLimiter(0, 0),
		downloadLimiters: make(map[string]*transport.RateLimiter),
		publishing:       make(map[string]*pendingPublication),
		progressDone:     make(chan struct{}),
		progressCh:       make(chan types.DownloadEvent, 8),
	}
	p.taskCond = sync.NewCond(&p.mu)
	return p
}

// awaitShutdown asserts GracefulShutdown returns; a hang means a wait-group
// count leaked or was double-settled.
func awaitShutdown(t *testing.T, pool *Scheduler) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		pool.GracefulShutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("GracefulShutdown hung; a wait-group count leaked")
	}
}

// A duplicate Add for an ID that is already queued is refused outright: no
// map writes, no queueOrder append, no limiter churn, no wait-group count.
func TestScheduler_AddDuplicateQueuedRefused(t *testing.T) {
	pool := newTestSchedulerWithoutWorkers(nil)
	t.Cleanup(pool.GracefulShutdown)

	const id = "dup-queued"
	cfg1 := types.DownloadRecord{
		ID:       id,
		URL:      "http://example.com/first.bin",
		Filename: "first.bin",
	}
	cfg2 := types.DownloadRecord{
		ID:       id,
		URL:      "http://example.com/second.bin",
		Filename: "second.bin",
	}

	if !pool.Add(cfg1) {
		t.Fatal("first Add was refused")
	}

	pool.mu.RLock()
	limiterBefore := pool.downloadLimiters[id]
	pool.mu.RUnlock()

	if pool.Add(cfg2) {
		t.Fatal("duplicate Add was accepted")
	}

	pool.mu.RLock()
	qt := pool.queued[id]
	orderLen := len(pool.queueOrder)
	limiterAfter := pool.downloadLimiters[id]
	pool.mu.RUnlock()

	if qt == nil || qt.cfg.URL != cfg1.URL || qt.cfg.Filename != cfg1.Filename {
		t.Fatal("queued entry was replaced by the refused Add")
	}
	if orderLen != 1 {
		t.Fatalf("queueOrder len = %d, want 1", orderLen)
	}
	if limiterAfter != limiterBefore {
		t.Fatal("refused Add touched the per-download limiter")
	}
	if all := pool.GetAll(); len(all) != 1 {
		t.Fatalf("GetAll len = %d, want 1", len(all))
	}

	awaitShutdown(t, pool)
}

// A duplicate Add for an ID that already owns an active download is refused
// and leaves the registered entry untouched.
func TestScheduler_AddDuplicateActiveRefused(t *testing.T) {
	const id = "dup-active"
	pool := newTestSchedulerWithoutWorkers(map[string]types.DownloadRecord{
		id: {
			ID:       id,
			URL:      "http://example.com/active.bin",
			Filename: "active.bin",
		},
	})
	t.Cleanup(pool.GracefulShutdown)

	pool.mu.RLock()
	before := pool.downloads[id]
	pool.mu.RUnlock()

	if pool.Add(types.DownloadRecord{
		ID:       id,
		URL:      "http://example.com/impostor.bin",
		Filename: "impostor.bin",
	}) {
		t.Fatal("Add over an active ID was accepted")
	}

	pool.mu.RLock()
	after := pool.downloads[id]
	_, queued := pool.queued[id]
	orderLen := len(pool.queueOrder)
	pool.mu.RUnlock()

	if after != before {
		t.Fatal("active entry was replaced by the refused Add")
	}
	if queued || orderLen != 0 {
		t.Fatalf("refused Add left queue state: queued=%v orderLen=%d", queued, orderLen)
	}
}

// Add after shutdown is refused — a post-sweep task could never be settled
// and would leak its wait-group count.
func TestScheduler_AddAfterShutdownRefused(t *testing.T) {
	ch := make(chan types.DownloadEvent, 8)
	pool := New(ch, 1)
	pool.GracefulShutdown()

	if pool.Add(types.DownloadRecord{ID: "late", URL: "http://example.com/late.bin"}) {
		t.Fatal("Add after GracefulShutdown was accepted")
	}

	pool.mu.RLock()
	_, queued := pool.queued["late"]
	orderLen := len(pool.queueOrder)
	pool.mu.RUnlock()
	if queued || orderLen != 0 {
		t.Fatalf("post-shutdown Add left queue state: queued=%v orderLen=%d", queued, orderLen)
	}
}

func TestScheduler_CancelAfterFailureSuppressesRetryAndError(t *testing.T) {
	// An unbuffered send must be observed before the worker can settle.
	ch := make(chan types.DownloadEvent)
	pool := New(ch, 1)
	t.Cleanup(pool.GracefulShutdown)

	// A refused connection fails immediately and is retryable.
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	const id = "cancel-after-failure"
	// Cancel after the transfer exits but before the worker decides to retry.
	gate := func() {
		pool.workerDoneGate.Store(nil)
		if result := pool.Cancel(id); !result.Found || result.WasQueued {
			t.Errorf("expected to cancel the finished active download, got %+v", result)
		}
	}
	pool.workerDoneGate.Store(&gate)
	if !pool.Add(types.DownloadRecord{
		ID:            id,
		URL:           server.URL,
		OutputPath:    t.TempDir(),
		Filename:      "cancel.bin",
		ProgressState: progress.New(id, 0),
	}) {
		t.Fatal("Add was refused")
	}

	settled := make(chan struct{})
	go func() {
		pool.wg.Wait()
		close(settled)
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == types.EventQueued || ev.Type == types.EventError {
				t.Fatalf("canceled worker emitted %s", types.EventTypeToString(ev.Type))
			}
		case <-settled:
			if status := pool.GetStatus(id); status != nil {
				t.Fatalf("canceled download still tracked: %+v", status)
			}
			return
		case <-deadline:
			t.Fatal("canceled worker never settled")
		}
	}
}

func TestScheduler_StopDuringRetryPublication(t *testing.T) {
	for _, action := range []string{"cancel", "pause"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch := make(chan types.DownloadEvent)
				pool := New(ch, 1)
				defer pool.GracefulShutdown()

				// An invalid path fails before network I/O with a retryable stat error.
				const id = "blocked-retry"
				if !pool.Add(types.DownloadRecord{ID: id, Filename: "invalid\x00.bin"}) {
					t.Fatal("Add was refused")
				}
				synctest.Wait() // The worker is blocked publishing EventQueued.
				if action == "cancel" {
					if result := pool.Cancel(id); !result.WasQueued {
						t.Fatalf("expected to cancel a queued retry, got %+v", result)
					}
				} else if result := pool.Pause(id); !result.Found || result.QueuedConfig == nil {
					t.Fatalf("expected to pause a queued retry, got %+v", result)
				}
				select {
				case ev := <-ch:
					t.Fatalf("received %s after %s returned", types.EventTypeToString(ev.Type), action)
				default:
				}
			})
		})
	}
}

func TestScheduler_BlockedPausePrecedesResumeOrRemoval(t *testing.T) {
	// Keep the canceled request's idle transport timer inside its synctest bubble.
	transport.DefaultNetworkPool.CloseAll()
	for _, action := range []string{"resume", "cancel"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch := make(chan types.DownloadEvent)
				pool := New(ch, 1)
				defer pool.GracefulShutdown()
				defer transport.DefaultNetworkPool.CloseAll()
				const id = "pause-delivery"
				state := progress.New(id, 1000)
				cfg := types.DownloadRecord{ID: id, URL: "http://example.com/file", Filename: "file", ProgressState: state}
				if !pool.Add(cfg) {
					t.Fatal("admission refused")
				}
				synctest.Wait() // EventStarted is blocked. Pause cancels the request before dialing.
				if !pool.Pause(id).Found {
					t.Fatal("active download missing")
				}
				synctest.Wait() // The fallback is waiting for the same channel.
				if action == "cancel" {
					if !pool.Cancel(id).Found {
						t.Fatal("cancel missed the pausing transfer")
					}
					synctest.Wait()
					select {
					case event := <-ch:
						t.Fatalf("event after cancel: %v", event.Type)
					default:
					}
					return
				}
				if got := pool.ExtractPausedConfig(id); got != nil {
					t.Fatal("resume overtook the blocked pause")
				}
				if event := <-ch; event.Type != types.EventPaused {
					t.Fatalf("expected pause, got %v", event.Type)
				}
				pool.wg.Wait()
				if pool.ExtractPausedConfig(id) == nil {
					t.Fatal("resume still blocked after delivery")
				}
			})
		})
	}
}

func blockErrorPublication(t *testing.T, pool *Scheduler, cfg types.DownloadRecord) {
	t.Helper()
	cfg.Filename = "invalid\x00.bin"
	accepted, err := pool.AddWithBeforeStart(cfg, func() error {
		pool.mu.Lock()
		pool.queued[cfg.ID].retries = 10 // Exhaust retries before the stat failure.
		pool.mu.Unlock()
		return nil
	})
	if err != nil || !accepted {
		t.Fatalf("admission failed: %v", err)
	}
	synctest.Wait() // The worker is blocked publishing EventError.
}

func TestScheduler_CancelDuringErrorPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := make(chan types.DownloadEvent)
		pool := New(ch, 1)
		defer pool.GracefulShutdown()
		const id = "blocked-error"
		blockErrorPublication(t, pool, types.DownloadRecord{ID: id})
		start := time.Now()
		pool.Cancel(id)
		select {
		case ev := <-ch:
			t.Fatalf("received %s after Cancel returned", types.EventTypeToString(ev.Type))
		default:
		}
		pool.wg.Wait()
		if time.Since(start) >= terminalSendTimeout {
			t.Fatal("worker waited for the send timeout")
		}
	})
}

func TestScheduler_PausePreservesBlockedErrorSnapshot(t *testing.T) {
	const id = "pause-blocked-error"
	dir := testutil.SetupStateDB(t)
	if err := os.WriteFile(filepath.Join(dir, "details"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state := progress.New(id, 1000)
	snapshot := &types.DownloadRecord{ID: id, URL: "https://example.com/file", DestPath: filepath.Join(dir, "file"), Downloaded: 400}
	// The downloader stashes the snapshot before attempting the initial write.
	state.SetPendingResumeState(snapshot)
	if err := store.SaveStateWithOptions(snapshot.URL, snapshot.DestPath, snapshot, store.SaveStateOptions{SkipFileHash: true}); err == nil {
		t.Fatal("expected the blocked details directory to prevent the snapshot write")
	}

	synctest.Test(t, func(t *testing.T) {
		ch := make(chan types.DownloadEvent)
		pool := New(ch, 1)
		defer pool.GracefulShutdown()
		blockErrorPublication(t, pool, types.DownloadRecord{ID: id, ProgressState: state})

		paused := make(chan PauseResult, 1)
		go func() { paused <- pool.Pause(id) }()
		synctest.Wait()
		select {
		case <-paused:
			t.Fatal("Pause returned before the terminal error was delivered")
		default:
		}
		ev := <-ch
		if ev.Type != types.EventError || ev.Err == nil || ev.State != snapshot || ev.Downloaded != 400 {
			t.Fatalf("expected terminal error with the pending snapshot, got %+v", ev)
		}
		if state.TakePendingResumeState() != nil {
			t.Fatal("published error left a pending snapshot")
		}
		if result := <-paused; !result.Found || result.QueuedConfig != nil {
			t.Fatalf("Pause would synthesize a paused event: %+v", result)
		}
	})
}

// The requeue write must not clobber a same-ID queued replacement: a worker
// that returns from a failed run and finds the ID re-owned by a queued task
// settles its own wait group silently instead of overwriting it.
func TestScheduler_RequeueKeepsSameIDReplacement(t *testing.T) {
	ch := make(chan types.DownloadEvent, 16)
	pool := New(ch, 1)

	oldGate := pool.workerDoneGate.Load()
	t.Cleanup(func() { pool.workerDoneGate.Store(oldGate) })
	t.Cleanup(pool.GracefulShutdown)

	// Connection refused is a fast transport error with no HTTP status, so it
	// fails RunDownload immediately while staying retryable at the scheduler
	// level — 5xx statuses would be retried inside the strategy first and the
	// worker would not reach the done gate within the timeout.
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	serverAURL := serverA.URL
	serverA.Close()
	serverB := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("x"))
	}))
	defer serverB.Close()

	const id = "requeue-keep"
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "b.bin")+types.IncompleteSuffix, nil, 0o644); err != nil {
		t.Fatalf("failed to pre-create incomplete file: %v", err)
	}

	// Pin the worker between RunDownload return and terminal bookkeeping.
	// Inside the window: Cancel drops the finished entry and Add queues a
	// same-ID replacement (maxDownloads=1, so nothing else can claim it) that
	// the stale requeue must not overwrite.
	doneGateRan := make(chan struct{})
	gateFn := func() {
		pool.workerDoneGate.Store(nil)
		pool.Cancel(id)
		if !pool.Add(types.DownloadRecord{
			ID:            id,
			URL:           serverB.URL,
			OutputPath:    tmpDir,
			Filename:      "b.bin",
			ProgressState: progress.New(id, 0),
			Runtime:       &types.RuntimeConfig{},
		}) {
			t.Error("replacement Add was refused")
		}
		close(doneGateRan)
	}
	pool.workerDoneGate.Store(&gateFn)

	if !pool.Add(types.DownloadRecord{
		ID:            id,
		URL:           serverAURL,
		OutputPath:    tmpDir,
		Filename:      "a.bin",
		ProgressState: progress.New(id, 0),
		Runtime:       &types.RuntimeConfig{},
	}) {
		t.Fatal("initial Add was refused")
	}

	select {
	case <-doneGateRan:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached the post-download window")
	}

	// The stale worker refuses the requeue, settles its own wait group, and
	// then claims the replacement itself — serverB must start, with no stale
	// EventQueued/EventError from the dead task on the shared channel. qt1's
	// own EventStarted (serverA) is expected and skipped.
	startDeadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.DownloadID != id {
				continue
			}
			switch ev.Type {
			case types.EventStarted:
				if ev.URL == serverB.URL {
					goto started
				}
			case types.EventQueued, types.EventError:
				t.Fatalf("stale task emitted %+v into the replacement's stream", ev)
			}
		case <-startDeadline:
			t.Fatal("replacement task never started")
		}
	}
started:

	awaitShutdown(t, pool)
}

// Terminal bookkeeping must not delete a same-ID active download that
// registered after this worker's claim; map deletes are pointer-gated. A
// follow-up task claimed by the released worker is the deterministic barrier
// that its terminal section has already run while the replacement is parked.
func TestScheduler_TerminalDeleteKeepsRegisteredReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"success", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1")
			_, _ = w.Write([]byte("x"))
		}},
		{"permanent-error", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan types.DownloadEvent, 16)
			pool := New(ch, 2)

			oldGate := pool.workerDoneGate.Load()
			t.Cleanup(func() { pool.workerDoneGate.Store(oldGate) })
			t.Cleanup(pool.GracefulShutdown)

			serverA := testutil.NewHTTPServerT(t, tc.handler)
			defer serverA.Close()
			serverB := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1")
				_, _ = w.Write([]byte("x"))
			}))
			defer serverB.Close()

			const id = "terminal-aba"
			tmpDir := t.TempDir()
			for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
				if err := os.WriteFile(filepath.Join(tmpDir, name)+types.IncompleteSuffix, nil, 0o644); err != nil {
					t.Fatalf("failed to pre-create incomplete file: %v", err)
				}
			}

			// Unbuffered: qt2's EventStarted send completing proves ad2 is
			// registered, and worker2 stays inside RunDownload — ad2 alive —
			// until the test drains the follow-up sends.
			gateCh2 := make(chan types.DownloadEvent)
			doneGateHit := make(chan struct{})
			release := make(chan struct{})
			gateFn := func() {
				pool.workerDoneGate.Store(nil)
				close(doneGateHit)
				<-release
			}
			pool.workerDoneGate.Store(&gateFn)
			var releaseOnce sync.Once
			releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseWorker()

			if !pool.Add(types.DownloadRecord{
				ID:            id,
				URL:           serverA.URL,
				OutputPath:    tmpDir,
				Filename:      "a.bin",
				ProgressState: progress.New(id, 0),
				Runtime:       &types.RuntimeConfig{},
			}) {
				t.Fatal("initial Add was refused")
			}

			select {
			case <-doneGateHit:
			case <-time.After(5 * time.Second):
				t.Fatal("worker never reached the post-download window")
			}

			// Worker1 is parked post-RunDownload. Drop the stale entry and
			// queue the same-ID replacement; the idle second worker claims it.
			pool.Cancel(id)
			if !pool.Add(types.DownloadRecord{
				ID:            id,
				URL:           serverB.URL,
				OutputPath:    tmpDir,
				Filename:      "b.bin",
				ProgressState: progress.New(id, 0),
				ProgressCh:    gateCh2,
				Runtime:       &types.RuntimeConfig{},
			}) {
				t.Fatal("replacement Add was refused")
			}

			select {
			case ev := <-gateCh2:
				if ev.Type != types.EventStarted || ev.DownloadID != id || ev.URL != serverB.URL {
					t.Fatalf("first replacement send = %+v, want EventStarted for %s at %s", ev, id, serverB.URL)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("replacement worker never sent EventStarted")
			}
			// ad2 is registered now; worker2 is (or is about to be) parked on
			// the next gateCh2 send, so ad2 stays in the map.

			// Queue a follow-up the parked worker1 will claim after its
			// terminal section — its EventStarted is the barrier proving the
			// terminal path ran while ad2 was registered.
			const id3 = "terminal-aba-barrier"
			if !pool.Add(types.DownloadRecord{
				ID:            id3,
				URL:           serverB.URL,
				OutputPath:    tmpDir,
				Filename:      "c.bin",
				ProgressState: progress.New(id3, 0),
				Runtime:       &types.RuntimeConfig{},
			}) {
				t.Fatal("barrier Add was refused")
			}
			releaseWorker()

			barrierDeadline := time.After(10 * time.Second)
			for {
				select {
				case ev := <-ch:
					if ev.Type == types.EventStarted && ev.DownloadID == id3 {
						goto barrier
					}
				case <-barrierDeadline:
					t.Fatal("released worker never claimed the barrier task")
				}
			}
		barrier:

			pool.mu.RLock()
			survivor := pool.downloads[id]
			pool.mu.RUnlock()
			if survivor == nil {
				t.Fatal("stale terminal cleanup deleted the same-ID replacement")
			}
			if survivor.config.URL != serverB.URL {
				t.Fatalf("surviving entry URL = %q, want replacement %q", survivor.config.URL, serverB.URL)
			}

			// Drain qt2's channel so worker2's sends never park, until its
			// RunDownload returns and ad.done closes.
			for {
				select {
				case <-gateCh2:
				case <-survivor.done:
					goto drained
				}
			}
		drained:

			awaitShutdown(t, pool)
		})
	}
}

func TestScheduler_AddRefusesIDUntilFinalizationSettles(t *testing.T) {
	pool := newTestSchedulerWithoutWorkers(nil)
	t.Cleanup(pool.GracefulShutdown)
	pool.TrackFinalization()
	cfg := types.DownloadRecord{ID: "finalizing"}
	owner := &activeDownload{}
	pool.downloads[cfg.ID] = owner
	if tracked, err := pool.beginFinalization(cfg.ID, owner); !tracked || err != nil {
		t.Fatalf("could not reserve finalization: %t, %v", tracked, err)
	}
	delete(pool.downloads, cfg.ID)

	if pool.Add(cfg) || pool.ActiveCount() != 1 {
		t.Fatal("pending finalization should own the ID and count as active")
	}
	pool.FinishFinalization(cfg.ID)
	if pool.ActiveCount() != 0 || !pool.Add(cfg) {
		t.Fatal("settled finalization should release the ID")
	}
}
