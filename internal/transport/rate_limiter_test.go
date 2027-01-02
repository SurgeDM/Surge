package transport

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestRateLimiter_SetRateDisableWakesWaiter(t *testing.T) {
	limiter := NewRateLimiter(1, 0)
	done := make(chan error, 1)

	go func() {
		done <- limiter.WaitN(context.Background(), 10)
	}()

	select {
	case err := <-done:
		t.Fatalf("WaitN returned before rate change: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	limiter.SetRate(0, 0)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitN returned error: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("WaitN did not wake after disabling rate limit")
	}
}

func TestRateLimiter_SetRateIncreaseWakesWaiter(t *testing.T) {
	limiter := NewRateLimiter(1, 0)
	done := make(chan error, 1)

	go func() {
		done <- limiter.WaitN(context.Background(), 10)
	}()

	select {
	case err := <-done:
		t.Fatalf("WaitN returned before rate change: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	limiter.SetRate(10*1024*1024, 10*1024*1024)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitN returned error: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("WaitN did not wake after increasing rate limit")
	}
}

func TestRateLimiter_SetRateDecreaseWakesWaiter(t *testing.T) {
	// Start with enough rate to be useful but a request that exceeds the bucket
	// so the waiter actually blocks.
	limiter := NewRateLimiter(10000, 10000)
	done := make(chan error, 1)

	go func() {
		done <- limiter.WaitN(context.Background(), 20000)
	}()

	select {
	case err := <-done:
		t.Fatalf("WaitN returned before rate change: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Decrease the rate: the waiter has 10000 tokens and needs 20000.
	// SetRate wakes waiters so it re-checks. With the much slower rate it still
	// won't have enough tokens and must remain blocked.
	limiter.SetRate(100, 100)

	select {
	case err := <-done:
		t.Fatalf("WaitN returned unexpectedly after rate decrease: %v", err)
	case <-time.After(200 * time.Millisecond):
		// waiter is still blocked - expected since it still lacks tokens
	}

	// Disable to unblock and avoid goroutine leak
	limiter.SetRate(0, 0)
	select {
	case err := <-done:
		if err != nil && err != context.DeadlineExceeded && err != context.Canceled {
			t.Fatalf("WaitN returned error after disable: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("WaitN did not return after disabling rate limit")
	}
}

func TestMultiLimiterCancellationRefundsOnlyChargedBuckets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		global := NewRateLimiter(0, 0)
		download := NewRateLimiter(1, 10)
		blocked := NewRateLimiter(1, 0)
		limiter := NewMultiLimiter(global, download, blocked)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- limiter.WaitN(ctx, 10) }()
		synctest.Wait() // The request has charged download and is waiting on blocked.
		global.SetRate(1, 10)
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatalf("WaitN returned %v, want context.Canceled", err)
		}
		if global.tokens != 0 || download.tokens != 10 {
			t.Fatalf("after cancellation global=%d download=%d, want 0 and 10", global.tokens, download.tokens)
		}
	})
}

func TestMultiLimiterCancellationAfterRateChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstRate int64
		want      int64
	}{
		{"disable then re-enable", 0, 0},
		{"positive rate changes", 2, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				global := NewRateLimiter(1, 10)
				download := NewRateLimiter(1, 0)
				limiter := NewMultiLimiter(global, download)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- limiter.WaitN(ctx, 10) }()
				synctest.Wait() // The global charge is held while the download waits.
				global.SetRate(tc.firstRate, tc.firstRate*10)
				global.SetRate(3, 30)
				cancel()
				if err := <-done; err != context.Canceled {
					t.Fatalf("WaitN returned %v, want context.Canceled", err)
				}
				if global.tokens != tc.want {
					t.Fatalf("global tokens after cancellation = %d, want %d", global.tokens, tc.want)
				}
			})
		})
	}
}

func TestRateLimiterRefillAcrossRateChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewRateLimiter(10, 2)
		if err := limiter.WaitN(t.Context(), 2); err != nil {
			t.Fatal(err)
		}

		// Settle half a second at the previous rate, then use the new capacity.
		time.Sleep(500 * time.Millisecond)
		limiter.SetRate(2, 10)
		if limiter.tokens != 5 {
			t.Fatalf("after rate change got %d tokens, want 5", limiter.tokens)
		}

		// A request larger than the new bucket must still finish at the new rate.
		start := time.Now()
		if err := limiter.WaitN(t.Context(), 12); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 3500*time.Millisecond {
			t.Fatalf("waited %v, want 3.5s", elapsed)
		}
	})
}

func TestRateLimiterRefillSaturatesBeforeAdditionOverflows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity = 1 << 62
		limiter := NewRateLimiter(capacity, capacity)
		time.Sleep(time.Second)
		limiter.SetRate(capacity, capacity)
		if limiter.tokens != capacity {
			t.Fatalf("full bucket refilled to %d, want %d", limiter.tokens, capacity)
		}
	})
}
