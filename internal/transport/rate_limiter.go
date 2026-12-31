package transport

import (
	"context"
	"math/bits"
	"sync"
	"time"
)

const maxInt64 = int64(^uint64(0) >> 1)

// RateLimiter is a custom token-bucket rate limiter.
// We use a custom implementation instead of golang.org/x/time/rate because
// x/time/rate's SetLimit does not wake up already-blocked WaitN calls. For a
// download manager with interactive UX, we need WaitN to instantly react to
// a rate increase (via wakeCh) so the user doesn't experience "stuck"
// downloads after lifting a heavy throttle.
type RateLimiter struct {
	rate       int64
	tokens     int64
	bucketSize int64
	lastRefill time.Time
	generation uint64
	mu         sync.Mutex
	wakeCh     chan struct{}
}

func NewRateLimiter(rate int64, bucketSize int64) *RateLimiter {
	if bucketSize < 0 {
		bucketSize = 0
	}
	return &RateLimiter{
		rate:       rate,
		bucketSize: bucketSize,
		tokens:     bucketSize,
		lastRefill: time.Now(),
		wakeCh:     make(chan struct{}),
	}
}

func (r *RateLimiter) WaitN(ctx context.Context, n int64) error {
	_, err := r.waitN(ctx, n)
	return err
}

// A charge can be refunded while the same bucket remains enabled.
type tokenCharge struct {
	limiter    *RateLimiter
	generation uint64
}

func (r *RateLimiter) waitN(ctx context.Context, n int64) (tokenCharge, error) {
	if n <= 0 {
		return tokenCharge{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	firstLoop := true
	for {
		r.mu.Lock()

		if r.rate <= 0 {
			r.mu.Unlock()
			return tokenCharge{}, nil
		}

		bucketCap := r.bucketSize
		// Note: Expanding the bucketCap to 'n' on subsequent iterations couples
		// the effective burst size to the caller's read buffer. For a single-file
		// downloader reading 32 KB at a time with a 10 KB/s limit, tokens can build
		// up to 32 KB during a slow disk write, producing a 3.2x instantaneous burst
		// on the next loop. This burst-then-pause pattern is an accepted design
		// trade-off to avoid penalising bursty readers while bounding average throughput.
		if !firstLoop && bucketCap < n {
			bucketCap = n
		}

		r.refillLocked(time.Now(), bucketCap)
		r.tokens = min(r.tokens, bucketCap)
		if r.tokens >= n {
			r.tokens -= n
			charge := tokenCharge{limiter: r, generation: r.generation}
			r.mu.Unlock()
			return charge, nil
		}

		firstLoop = false
		missing := n - r.tokens
		wakeCh := r.wakeCh

		hi, lo := bits.Mul64(uint64(missing), uint64(time.Second))
		waitNs, rem := bits.Div64(hi, lo, uint64(r.rate))
		if rem > 0 {
			waitNs++
		}

		r.mu.Unlock()

		if waitNs == 0 {
			continue
		}
		if waitNs > uint64(maxInt64) {
			waitNs = uint64(maxInt64)
		}

		timer := time.NewTimer(time.Duration(int64(waitNs)))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return tokenCharge{}, ctx.Err()
		case <-wakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

// refillLocked advances the clock only when whole tokens accrue.
// The caller applies its own capacity limit after the refill.
func (r *RateLimiter) refillLocked(now time.Time, overflowCap int64) {
	if r.lastRefill.IsZero() {
		r.lastRefill = now
		return
	}
	elapsed := now.Sub(r.lastRefill)
	if elapsed <= 0 || r.rate <= 0 {
		return
	}

	hi, lo := bits.Mul64(uint64(elapsed), uint64(r.rate))
	if hi >= uint64(time.Second) {
		// The quotient would overflow bits.Div64.
		r.tokens = overflowCap
		r.lastRefill = now
		return
	}
	add, _ := bits.Div64(hi, lo, uint64(time.Second))
	if add == 0 {
		return
	}
	if add > uint64(maxInt64-r.tokens) {
		r.tokens = maxInt64
	} else {
		r.tokens += int64(add)
	}
	r.lastRefill = now
}

func (r *RateLimiter) SetRate(rate int64, bucketSize int64) {
	if bucketSize < 0 {
		bucketSize = 0
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()

	// Settle at the old rate before applying the new bucket size.
	r.refillLocked(now, r.bucketSize)

	r.rate = rate
	r.bucketSize = bucketSize

	if rate <= 0 {
		// Disabling clears outstanding charges even if the limit is re-enabled.
		r.generation++
		r.tokens = 0
	} else if r.tokens > bucketSize {
		r.tokens = bucketSize
	}
	r.lastRefill = now
	r.wakeWaitersLocked()
}

// Rate returns the current rate in bytes per second; zero means unlimited.
func (r *RateLimiter) Rate() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rate
}

func (r *RateLimiter) wakeWaitersLocked() {
	if r.wakeCh == nil {
		r.wakeCh = make(chan struct{})
		return
	}
	close(r.wakeCh)
	r.wakeCh = make(chan struct{})
}

// Refund returns tokens directly to the current bucket.
func (r *RateLimiter) Refund(n int64) {
	r.refund(n, nil)
}

func (r *RateLimiter) refund(n int64, generation *uint64) {
	if n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rate <= 0 || (generation != nil && *generation != r.generation) {
		return
	}
	r.tokens += n
	if r.tokens > r.bucketSize {
		r.tokens = r.bucketSize
	}
	r.wakeWaitersLocked()
}
