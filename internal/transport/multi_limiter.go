package transport

import "context"

type MultiLimiter struct {
	limiters []*RateLimiter
}

func NewMultiLimiter(limiters ...*RateLimiter) *MultiLimiter {
	filtered := make([]*RateLimiter, 0, len(limiters))
	for _, l := range limiters {
		if l != nil {
			filtered = append(filtered, l)
		}
	}
	return &MultiLimiter{limiters: filtered}
}

func (m *MultiLimiter) WaitN(ctx context.Context, n int64) error {
	if m == nil {
		return nil
	}
	// Keep the scheduler's global and per-download charges on the stack.
	var pair [2]tokenCharge
	charged := pair[:0]
	for _, l := range m.limiters {
		charge, err := l.waitN(ctx, n)
		if err != nil {
			for _, previous := range charged {
				previous.limiter.refund(n, &previous.generation)
			}
			return err
		}
		if charge.limiter != nil {
			charged = append(charged, charge)
		}
	}
	return nil
}
