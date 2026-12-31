package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
)

// TestWorkerPool_RateLimit_QueuedUpdateHonored ensures that a per-download
// rate limit set via SetDownloadRateLimit while the download is queued is
// carried through to the limiter when the worker starts.
func TestWorkerPool_RateLimit_QueuedUpdateHonored(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	id := "queued-rate-test"
	state := progress.New(id, 0)
	cfg := types.DownloadRecord{
		ID:            id,
		URL:           "http://example.com/file.bin",
		ProgressState: state,
		RateLimit:     0,
		RateLimitSet:  false,
	}

	pool.SetDefaultDownloadRateLimit(1000)
	pool.mu.Lock()
	pool.ensureLimiterForConfigLocked(&cfg)
	pool.queued[id] = &queuedTask{cfg: cfg}
	pool.mu.Unlock()

	pool.SetDownloadRateLimit(id, 5*1024*1024)

	// Verify queued config reflects the override
	pool.mu.RLock()
	qCfg := pool.queued[id].cfg
	pool.mu.RUnlock()

	if !qCfg.RateLimitSet {
		t.Fatal("expected RateLimitSet=true after SetDownloadRateLimit")
	}
	if qCfg.RateLimit != 5*1024*1024 {
		t.Fatalf("queued RateLimitBps = %d, want %d", qCfg.RateLimit, 5*1024*1024)
	}
	rate, rateSet := state.GetRateLimit()
	if rate != 5*1024*1024 || !rateSet {
		t.Fatalf("state rate limit = (%d, %v), want (%d, true)", rate, rateSet, 5*1024*1024)
	}

	pool.mu.Lock()
	delete(pool.queued, id)
	pool.mu.Unlock()
}

// TestWorkerPool_RateLimit_ExplicitUnlimitedSurvivesDefaultChange verifies
// that a download with RateLimitSet=true and RateLimitBps=0 (explicit
// unlimited) keeps rate=0 when the default is later raised.
func TestWorkerPool_RateLimit_ExplicitUnlimitedSurvivesDefaultChange(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	id := "explicit-unlimited"
	cfg := types.DownloadRecord{
		ID:           id,
		URL:          "http://example.com/file.bin",
		RateLimit:    0,
		RateLimitSet: true,
	}

	pool.Add(cfg)

	// Verify ensureLimiterForConfigLocked respects explicit unlimited
	testCfg := cfg
	pool.mu.Lock()
	pool.ensureLimiterForConfigLocked(&testCfg)
	pool.mu.Unlock()

	if testCfg.RateLimit != 0 {
		t.Fatalf("Explicit unlimited should stay at 0, got %d", testCfg.RateLimit)
	}

	// Now raise the default
	pool.SetDefaultDownloadRateLimit(5 * 1024 * 1024)

	pool.mu.RLock()
	qTask, stillQueued := pool.queued[id]
	var qCfg types.DownloadRecord
	if stillQueued {
		qCfg = qTask.cfg
	}
	pool.mu.RUnlock()

	if stillQueued && qCfg.RateLimit != 0 {
		t.Errorf("Explicit unlimited was overridden by default change: got %d", qCfg.RateLimit)
	}

	pool.mu.Lock()
	delete(pool.queued, id)
	pool.mu.Unlock()
}

// TestWorkerPool_RateLimit_DefaultChangeUpdatesInheritedActiveLimiter verifies
// that changing the default affects already-running downloads that inherit it.
func TestWorkerPool_RateLimit_DefaultChangeUpdatesInheritedActiveLimiter(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	id := "active-inherited"
	oldRate := int64(1)
	newRate := int64(10 * 1024 * 1024)
	limiter := transport.NewRateLimiter(oldRate, rateLimiterBurst(oldRate))
	state := progress.New(id, 0)
	state.SetRateLimit(oldRate, false)

	pool.mu.Lock()
	pool.downloads[id] = &activeDownload{
		config: types.DownloadRecord{
			ID:            id,
			URL:           "http://example.com/file.bin",
			ProgressState: state,
			RateLimit:     oldRate,
			RateLimitSet:  false,
		},
	}
	pool.mu.Unlock()

	pool.mu.Lock()
	pool.downloadLimiters[id] = limiter
	pool.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- limiter.WaitN(context.Background(), 100)
	}()

	select {
	case err := <-done:
		t.Fatalf("active inherited limiter waiter should be blocked; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	pool.SetDefaultDownloadRateLimit(newRate)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("active inherited limiter was not updated by default change")
	}

	pool.mu.RLock()
	got := pool.downloads[id].config.RateLimit
	gotSet := pool.downloads[id].config.RateLimitSet
	pool.mu.RUnlock()

	if got != newRate {
		t.Fatalf("active inherited RateLimitBps = %d, want %d", got, newRate)
	}
	if gotSet {
		t.Fatal("active inherited download should remain non-explicit")
	}
	stateRate, stateRateSet := state.GetRateLimit()
	if stateRate != newRate || stateRateSet {
		t.Fatalf("state rate limit = (%d, %v), want (%d, false)", stateRate, stateRateSet, newRate)
	}
}

// TestWorkerPool_RateLimit_DefaultChangeLeavesExplicitActiveLimiter verifies
// that default changes do not alter active downloads with explicit overrides.
func TestWorkerPool_RateLimit_DefaultChangeLeavesExplicitActiveLimiter(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	id := "active-explicit"
	explicitRate := int64(1)
	newDefaultRate := int64(10 * 1024 * 1024)
	limiter := transport.NewRateLimiter(explicitRate, rateLimiterBurst(explicitRate))
	state := progress.New(id, 0)
	state.SetRateLimit(explicitRate, true)

	pool.mu.Lock()
	pool.downloads[id] = &activeDownload{
		config: types.DownloadRecord{
			ID:            id,
			URL:           "http://example.com/file.bin",
			ProgressState: state,
			RateLimit:     explicitRate,
			RateLimitSet:  true,
		},
	}
	pool.mu.Unlock()

	pool.mu.Lock()
	pool.downloadLimiters[id] = limiter
	pool.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- limiter.WaitN(context.Background(), 100)
	}()

	select {
	case err := <-done:
		t.Fatalf("active explicit limiter waiter should be blocked; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	pool.SetDefaultDownloadRateLimit(newDefaultRate)

	select {
	case err := <-done:
		t.Fatalf("active explicit limiter should not be updated by default change; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	pool.mu.RLock()
	got := pool.downloads[id].config.RateLimit
	gotSet := pool.downloads[id].config.RateLimitSet
	pool.mu.RUnlock()

	if got != explicitRate {
		t.Fatalf("active explicit RateLimitBps = %d, want %d", got, explicitRate)
	}
	if !gotSet {
		t.Fatal("active explicit download should remain explicit")
	}
	stateRate, stateRateSet := state.GetRateLimit()
	if stateRate != explicitRate || !stateRateSet {
		t.Fatalf("state rate limit = (%d, %v), want (%d, true)", stateRate, stateRateSet, explicitRate)
	}

	pool.SetDownloadRateLimit(id, newDefaultRate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected no error after explicit limiter update, got: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("active explicit limiter waiter was not released during cleanup")
	}
}

func TestWorkerPool_RateLimit_UnknownDownloadDoesNotCreateLimiter(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	if ok := pool.SetDownloadRateLimit("missing", 1024); ok {
		t.Fatal("expected SetDownloadRateLimit to report missing download")
	}
	if ok := pool.ClearDownloadRateLimit("missing"); ok {
		t.Fatal("expected ClearDownloadRateLimit to report missing download")
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if _, ok := pool.downloadLimiters["missing"]; ok {
		t.Fatal("missing download should not create a limiter")
	}
}

// TestWorkerPool_RateLimit_SetGlobalHonorsWaiter verifies that
// SetGlobalRateLimit wakes any goroutine blocked on the global limiter.
func TestWorkerPool_RateLimit_SetGlobalHonorsWaiter(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	// 1 byte/s so WaitN blocks on a 100-byte request
	pool.SetGlobalRateLimit(1)

	done := make(chan error, 1)
	go func() {
		done <- pool.globalLimiter.WaitN(context.Background(), 100)
	}()

	select {
	case err := <-done:
		t.Fatalf("global limiter waiter should be blocked; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	// Disabling should wake the waiter
	pool.SetGlobalRateLimit(0)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("global limiter waiter was not woken on disable")
	}
}

// TestWorkerPool_RateLimit_SetDownloadHonorsWaiter verifies that
// SetDownloadRateLimit wakes any waiter blocked on the per-download limiter.
func TestWorkerPool_RateLimit_SetDownloadHonorsWaiter(t *testing.T) {
	ch := make(chan types.DownloadEvent, 10)
	pool := New(ch, 1)

	id := "dl-waiter-test"
	cfg := types.DownloadRecord{
		ID:           id,
		URL:          "http://example.com/file.bin",
		RateLimit:    10000,
		RateLimitSet: true,
	}
	pool.ensureLimiterForConfigLocked(&cfg)
	pool.mu.Lock()
	pool.queued[id] = &queuedTask{cfg: cfg}
	pool.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- cfg.Limiter.WaitN(context.Background(), 20000)
	}()

	select {
	case err := <-done:
		t.Fatalf("per-download limiter waiter should be blocked; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	// Increasing the rate should wake the waiter
	pool.SetDownloadRateLimit(id, 10*1024*1024)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("per-download limiter waiter was not woken on rate increase")
	}

	pool.mu.Lock()
	delete(pool.queued, id)
	pool.mu.Unlock()
}

// TestWorkerPool_RateLimit_MultiLimiterComposition verifies that the
// MultiLimiter blocks until all component limiters are satisfied.
func TestWorkerPool_RateLimit_MultiLimiterComposition(t *testing.T) {
	global := transport.NewRateLimiter(10000, 10000)
	perDl := transport.NewRateLimiter(10000, 10000)
	ml := transport.NewMultiLimiter(global, perDl)

	// Both limiters have 10000 tokens; requesting 20000 should block
	done := make(chan error, 1)
	go func() {
		done <- ml.WaitN(context.Background(), 20000)
	}()

	select {
	case err := <-done:
		t.Fatalf("multi limiter waiter should be blocked; returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	// Satisfy the global limiter but not per-download
	global.SetRate(20000, 20000)

	select {
	case err := <-done:
		t.Fatalf("multi limiter should still be blocked (per-dl not satisfied); returned %v", err)
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	// Now satisfy both
	perDl.SetRate(20000, 20000)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("multi limiter waiter was not woken when all limiters satisfied")
	}
}

func TestRateLimitChangesSurviveWorkerRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override bool
		rate     int64
	}{
		{"explicit", true, 4096},
		{"unlimited", true, 0},
		{"cleared", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch := make(chan types.DownloadEvent, 2)
				pool := New(ch, 1)
				defer pool.GracefulShutdown()
				const id = "rate-retry"
				pool.SetDefaultDownloadRateLimit(1024)
				// Change the rate while this attempt still owns the active slot.
				gate := func() {
					if tc.override {
						pool.SetDownloadRateLimit(id, tc.rate)
					} else {
						pool.ClearDownloadRateLimit(id)
					}
				}
				pool.workerDoneGate.Store(&gate)
				if !pool.Add(types.DownloadRecord{
					ID: id, Filename: "invalid\x00.bin", ProgressState: progress.New(id, 0),
					RateLimit: 512, RateLimitSet: !tc.override,
				}) {
					t.Fatal("admission refused")
				}
				synctest.Wait()
				event := <-ch
				want := tc.rate
				if !tc.override {
					want = 1024
				}
				if event.Type != types.EventQueued || event.RateLimit != want || event.RateLimitSet != tc.override {
					t.Fatalf("retry event: rate=%d explicit=%v type=%v", event.RateLimit, event.RateLimitSet, event.Type)
				}
				pool.SetDefaultDownloadRateLimit(8192)
				if !tc.override {
					want = 8192
				}
				status := pool.GetStatus(id)
				if status == nil || status.RateLimit != want || status.RateLimitSet != tc.override || pool.downloadLimiters[id].Rate() != want {
					t.Fatalf("retry after default update: %+v, want rate=%d explicit=%v", status, want, tc.override)
				}
			})
		})
	}
}
