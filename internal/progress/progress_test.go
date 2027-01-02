package progress

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
)

func TestNew(t *testing.T) {
	ps := New("test-id", 1000)

	if ps.ID != "test-id" {
		t.Errorf("ID = %s, want test-id", ps.ID)
	}
	if ps.Bytes.TotalSize.Load() != 1000 {
		t.Errorf("TotalSize = %d, want 1000", ps.Bytes.TotalSize.Load())
	}
	if ps.Bytes.Downloaded.Load() != 0 {
		t.Errorf("Downloaded = %d, want 0", ps.Bytes.Downloaded.Load())
	}
	if ps.ActiveWorkers.Load() != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", ps.ActiveWorkers.Load())
	}
	if ps.Done.Load() {
		t.Error("Done should be false initially")
	}
	if ps.Paused.Load() {
		t.Error("Paused should be false initially")
	}
	rate, rateSet := ps.GetRateLimit()
	if rate != 0 || rateSet {
		t.Errorf("rate limit = (%d, %v), want (0, false)", rate, rateSet)
	}
}

func TestDownloadProgress_RateLimitAccessors(t *testing.T) {
	ps := New("test-id", 1000)

	ps.SetRateLimit(3*1024*1024, true)

	rate, rateSet := ps.GetRateLimit()
	if rate != 3*1024*1024 {
		t.Fatalf("rate = %d, want %d", rate, 3*1024*1024)
	}
	if !rateSet {
		t.Fatal("rateSet = false, want true")
	}

	ps.SetRateLimit(512*1024, false)
	rate, rateSet = ps.GetRateLimit()
	if rate != 512*1024 {
		t.Fatalf("inherited rate = %d, want %d", rate, 512*1024)
	}
	if rateSet {
		t.Fatal("rateSet = true, want false")
	}
}

func TestDownloadProgress_SetTotalSize(t *testing.T) {
	ps := New("test", 100)
	ps.Bytes.Downloaded.Store(50)
	ps.Bytes.VerifiedProgress.Store(40)

	ps.SetTotalSize(200)

	if ps.Bytes.TotalSize.Load() != 200 {
		t.Errorf("TotalSize = %d, want 200", ps.Bytes.TotalSize.Load())
	}
	if ps.Session.GetSessionStartBytesForTest() != 40 {
		t.Errorf("SessionStartBytes = %d, want 40", ps.Session.GetSessionStartBytesForTest())
	}
}

func TestDownloadProgress_SetTotalSize_Idempotent(t *testing.T) {
	ps := New("test-idempotent", 100)

	// Simulate a session that started 5 seconds ago
	originalStartTime := time.Now().Add(-5 * time.Second)
	ps.Session.SetStartTimeForTest(originalStartTime)

	// Call SetTotalSize with the SAME size
	ps.SetTotalSize(100)

	// Verify StartTime was NOT reset to Now
	if !ps.Session.StartTime().Equal(originalStartTime) {
		t.Errorf("StartTime was reset despite same size: got %v, want %v", ps.Session.StartTime(), originalStartTime)
	}

	// Call SetTotalSize with a DIFFERENT size
	ps.SetTotalSize(200)

	// Verify StartTime WAS reset (should be later than original)
	if !ps.Session.StartTime().After(originalStartTime) {
		t.Errorf("StartTime was NOT reset for new size: got %v, want > %v", ps.Session.StartTime(), originalStartTime)
	}
}

func TestDownloadProgress_SyncSessionStart(t *testing.T) {
	ps := New("test", 100)
	ps.Bytes.Downloaded.Store(75)
	ps.Bytes.VerifiedProgress.Store(60)

	beforeSync := time.Now()
	ps.SyncSessionStart()
	afterSync := time.Now()

	if ps.Session.GetSessionStartBytesForTest() != 60 {
		t.Errorf("SessionStartBytes = %d, want 60", ps.Session.GetSessionStartBytesForTest())
	}
	if ps.Session.StartTime().Before(beforeSync) || ps.Session.StartTime().After(afterSync) {
		t.Error("StartTime should be updated to current time")
	}
}

func TestDownloadProgress_Error(t *testing.T) {
	ps := New("test", 100)

	// Initially no error
	if err := ps.GetError(); err != nil {
		t.Errorf("GetError = %v, want nil", err)
	}

	// Set error
	testErr := context.DeadlineExceeded
	ps.SetError(testErr)

	if err := ps.GetError(); !errors.Is(err, testErr) {
		t.Errorf("GetError = %v, want %v", err, testErr)
	}
}

func TestDownloadProgress_PauseResume(t *testing.T) {
	ps := New("test", 100)

	// Initially not paused
	if ps.IsPaused() {
		t.Error("Should not be paused initially")
	}

	// Pause
	ps.Pause()
	if !ps.IsPaused() {
		t.Error("Should be paused after Pause()")
	}

	// Resume
	ps.Resume()
	if ps.IsPaused() {
		t.Error("Should not be paused after Resume()")
	}
}

func TestDownloadProgress_PauseWithCancelFunc(t *testing.T) {
	ps := New("test", 100)

	ctx, cancel := context.WithCancel(context.Background())
	ps.SetCancelFunc(cancel)

	// Verify context is not cancelled
	select {
	case <-ctx.Done():
		t.Fatal("Context should not be cancelled yet")
	default:
	}

	// Pause should also cancel context
	ps.Pause()

	select {
	case <-ctx.Done():
		// Expected
	default:
		t.Error("Context should be cancelled after Pause()")
	}
}

func TestDownloadProgress_GetProgress(t *testing.T) {
	ps := New("test", 1000)
	ps.Bytes.VerifiedProgress.Store(500)
	ps.ActiveWorkers.Store(4)
	ps.Session.SetSessionStartBytesForTest(100)

	downloaded, total, totalElapsed, sessionElapsed, connections, sessionStart := ps.GetProgress()

	if downloaded != 500 {
		t.Errorf("downloaded = %d, want 500", downloaded)
	}
	if total != 1000 {
		t.Errorf("total = %d, want 1000", total)
	}
	if totalElapsed < 0 {
		t.Error("totalElapsed should not be negative")
	}
	if sessionElapsed < 0 {
		t.Error("sessionElapsed should not be negative")
	}
	if connections != 4 {
		t.Errorf("connections = %d, want 4", connections)
	}
	if sessionStart != 100 {
		t.Errorf("sessionStart = %d, want 100", sessionStart)
	}
}

func TestDownloadProgress_AtomicOperations(t *testing.T) {
	ps := New("test", 1000)

	// Test concurrent increment
	done := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func() {
			ps.Bytes.Downloaded.Add(100)
			done <- true
		}()
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	if ps.Bytes.Downloaded.Load() != 1000 {
		t.Errorf("Downloaded = %d, want 1000 after 10 concurrent adds of 100", ps.Bytes.Downloaded.Load())
	}
}

func TestDownloadProgress_ElapsedCalculation(t *testing.T) {
	ps := New("test-elapsed", 100)

	// Simulate previous session
	savedElapsed := 5 * time.Second
	ps.SetSavedElapsed(savedElapsed)

	// Simulate current session start 2 seconds ago
	ps.Session.SetStartTimeForTest(time.Now().Add(-2 * time.Second))

	_, _, totalElapsed, sessionElapsed, _, _ := ps.GetProgress()

	// Verify Session Elapsed is approx 2s
	if sessionElapsed < 1*time.Second || sessionElapsed > 3*time.Second {
		t.Errorf("SessionElapsed = %v, want ~2s", sessionElapsed)
	}

	// Verify Total Elapsed is approx 7s (5s + 2s)
	if totalElapsed < 6*time.Second || totalElapsed > 8*time.Second {
		t.Errorf("TotalElapsed = %v, want ~7s", totalElapsed)
	}
}

func TestDownloadProgress_GetProgress_PausedFreezesElapsed(t *testing.T) {
	ps := New("test-paused-elapsed", 100)
	ps.Bytes.VerifiedProgress.Store(50)
	ps.SetSavedElapsed(5 * time.Second)
	ps.Session.SetStartTimeForTest(time.Now().Add(-3 * time.Second))
	ps.Pause()

	_, _, totalElapsed, sessionElapsed, _, _ := ps.GetProgress()

	if sessionElapsed != 0 {
		t.Errorf("SessionElapsed = %v, want 0 while paused", sessionElapsed)
	}
	if totalElapsed < 5*time.Second || totalElapsed > 6*time.Second {
		t.Errorf("TotalElapsed = %v, want ~5s while paused", totalElapsed)
	}
}

func TestDownloadProgress_FinalizeSession_AccumulatesElapsed(t *testing.T) {
	ps := New("finalize-session", 100)
	ps.Bytes.VerifiedProgress.Store(80)
	ps.Session.SetStartTimeForTest(time.Now().Add(-2 * time.Second))

	sessionElapsed, totalElapsed := ps.FinalizeSession(80)

	if sessionElapsed < 1500*time.Millisecond || sessionElapsed > 3*time.Second {
		t.Fatalf("sessionElapsed = %v, want around 2s", sessionElapsed)
	}
	if totalElapsed < 1500*time.Millisecond || totalElapsed > 3*time.Second {
		t.Fatalf("totalElapsed = %v, want around 2s", totalElapsed)
	}
	if got := ps.Session.GetSavedElapsed(); got < 1500*time.Millisecond || got > 3*time.Second {
		t.Fatalf("GetSavedElapsed = %v, want around 2s", got)
	}
	if ps.Session.GetSessionStartBytesForTest() != 80 {
		t.Fatalf("SessionStartBytes = %d, want 80", ps.Session.GetSessionStartBytesForTest())
	}
	if ps.Bytes.VerifiedProgress.Load() != 80 {
		t.Fatalf("VerifiedProgress = %d, want 80", ps.Bytes.VerifiedProgress.Load())
	}
}

func TestDownloadProgress_FinalizePauseSession_UsesVerifiedWhenDownloadedUnknown(t *testing.T) {
	ps := New("finalize-pause", 100)
	ps.Bytes.VerifiedProgress.Store(55)
	ps.Session.SetStartTimeForTest(time.Now().Add(-1200 * time.Millisecond))
	ps.Pause()

	totalElapsed := ps.FinalizePauseSession(-1)

	if totalElapsed < time.Second || totalElapsed > 2500*time.Millisecond {
		t.Fatalf("totalElapsed = %v, want around 1.2s", totalElapsed)
	}
	if ps.Session.GetSessionStartBytesForTest() != 55 {
		t.Fatalf("SessionStartBytes = %d, want 55", ps.Session.GetSessionStartBytesForTest())
	}
	if ps.Bytes.VerifiedProgress.Load() != 55 {
		t.Fatalf("VerifiedProgress = %d, want 55", ps.Bytes.VerifiedProgress.Load())
	}
}

func TestDownloadProgress_SessionReset(t *testing.T) {
	ps := New("test-reset", 1000)
	ps.Bytes.Downloaded.Store(500)
	ps.Bytes.VerifiedProgress.Store(450)
	ps.Session.SetSessionStartBytesForTest(100)
	ps.Session.SetSavedElapsed(10 * time.Second)
	ps.Done.Store(true)
	ps.ActiveWorkers.Store(8)
	ps.InitBitmap(1000, 100)

	// Simulate some activity
	ps.UpdateChunkStatus(0, 100, types.ChunkCompleted)

	ps.SessionReset()

	if ps.Bytes.Downloaded.Load() != 0 {
		t.Errorf("Downloaded = %d, want 0", ps.Bytes.Downloaded.Load())
	}
	if ps.Bytes.VerifiedProgress.Load() != 0 {
		t.Errorf("VerifiedProgress = %d, want 0", ps.Bytes.VerifiedProgress.Load())
	}
	if ps.Session.GetSessionStartBytesForTest() != 0 {
		t.Errorf("SessionStartBytes = %d, want 0", ps.Session.GetSessionStartBytesForTest())
	}
	if ps.Session.GetSavedElapsed() != 0 {
		t.Errorf("SavedElapsed = %v, want 0", ps.Session.GetSavedElapsed())
	}
	if ps.Done.Load() {
		t.Error("Done should be false after reset")
	}
	if ps.ActiveWorkers.Load() != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", ps.ActiveWorkers.Load())
	}

	// Verify bitmap was cleared
	bitmap, _, _, _, progress := ps.GetBitmap()
	for _, b := range bitmap {
		if b != 0 {
			t.Error("Bitmap should be all zeros after reset")
			break
		}
	}
	for _, p := range progress {
		if p != 0 {
			t.Error("ChunkProgress should be all zeros after reset")
			break
		}
	}
}
