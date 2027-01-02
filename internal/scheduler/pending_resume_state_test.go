package scheduler

import (
	"testing"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestPendingResumeState_Lifecycle(t *testing.T) {
	state := progress.New("state-test", 10*1024*1024)

	// Stash a pause-grade snapshot via SetPendingResumeState.
	snapshot := &types.DownloadRecord{
		URL:          "http://example.com/state.bin",
		DestPath:     "/tmp/state.bin",
		TotalSize:    10 * 1024 * 1024,
		Downloaded:   3 * 1024 * 1024,
		Workers:      4,
		MinChunkSize: 2 * 1024 * 1024,
	}
	state.SetPendingResumeState(snapshot)

	// TakePendingResumeState should return the snapshot and clear it.
	got := state.TakePendingResumeState()
	if got == nil {
		t.Fatal("expected non-nil pending resume state")
	}
	if got.Downloaded != 3*1024*1024 {
		t.Errorf("expected Downloaded=%d, got %d", 3*1024*1024, got.Downloaded)
	}
	if got.TotalSize != 10*1024*1024 {
		t.Errorf("expected TotalSize=%d, got %d", 10*1024*1024, got.TotalSize)
	}

	// Second Take should return nil (consumed).
	if got2 := state.TakePendingResumeState(); got2 != nil {
		t.Errorf("expected nil on second Take, got %+v", got2)
	}

	// SessionReset should clear pending resume state.
	state.SetPendingResumeState(snapshot)
	state.SessionReset()
	if got3 := state.TakePendingResumeState(); got3 != nil {
		t.Errorf("expected nil after SessionReset, got %+v", got3)
	}
}
