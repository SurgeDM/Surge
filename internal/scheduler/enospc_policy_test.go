package scheduler

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/SurgeDM/Surge/internal/types"
)

var (
	diskFullErr      = makeDiskFullPathError()
	errWrappedDisk   = fmt.Errorf("write error: %w", diskFullErr)
	cancelErr        = context.Canceled
	deadlineErr      = context.DeadlineExceeded
	errPermanentHTTP = fmt.Errorf("status 404: %w", types.ErrPermanentHTTP)
)

func TestEnospcPolicy(t *testing.T) {
	t.Run("ExcludesENOSPC", func(t *testing.T) {
		tests := []struct {
			name      string
			err       error
			retries   int
			shutting  bool
			wantRetry bool
		}{
			{"ENOSPC excluded", errWrappedDisk, 0, false, false},
			{"raw ENOSPC errno excluded", diskFullErr, 0, false, false},
			{"permanent HTTP excluded", errPermanentHTTP, 0, false, false},
			{"cancel excluded", cancelErr, 0, false, false},
			{"published artifact excluded", types.ErrCompleted, 0, false, false},
			{"deadline excluded", deadlineErr, 0, false, false},
			{"shutdown excluded", errors.New("some error"), 0, true, false},
			{"max retries excluded", errors.New("some error"), 10, false, false},
			{"retryable error", errors.New("some transient error"), 0, false, true},
			{"retryable under limit", errors.New("some transient error"), 5, false, true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := shouldRetryFailedDownload(tt.shutting, tt.err, tt.retries)
				if got != tt.wantRetry {
					t.Fatalf("shouldRetryFailedDownload(shutting=%v, err=%v, retries=%d) = %v, want %v", tt.shutting, tt.err, tt.retries, got, tt.wantRetry)
				}
			})
		}
	})

	t.Run("NoTruncateOnENOSPC", func(t *testing.T) {
		for _, err := range []error{errWrappedDisk, types.ErrPaused, cancelErr, deadlineErr} {
			if shouldFallbackToSingle(err, 0) || shouldFallbackToSingle(errors.Join(types.ErrRangeUnsupported, err), 0) {
				t.Errorf("unsafe range fallback for %v", err)
			}
		}
		if shouldFallbackToSingle(nil, 0) || shouldFallbackToSingle(errors.New("network error"), 0) {
			t.Error("fallback requires confirmed range rejection")
		}
	})
}
