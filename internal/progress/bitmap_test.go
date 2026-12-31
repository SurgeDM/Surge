package progress

import (
	"math/rand"
	"reflect"
	"sync"
	"testing"

	"github.com/SurgeDM/Surge/internal/types"
)

func TestBitmapTracker_InitAndSnapshot(t *testing.T) {
	bt := &BitmapTracker{}
	totalSize := int64(1024 * 1024)
	chunkSize := int64(256 * 1024)

	bt.InitBitmap(totalSize, chunkSize)

	bitmap, width, ts, acs, prog := bt.GetBitmapSnapshot(true)

	if width != 4 {
		t.Errorf("expected width 4, got %d", width)
	}
	if ts != totalSize {
		t.Errorf("expected totalSize %d, got %d", totalSize, ts)
	}
	if acs != chunkSize {
		t.Errorf("expected actualChunkSize %d, got %d", chunkSize, acs)
	}
	if len(bitmap) != 1 {
		t.Errorf("expected bitmap length 1, got %d", len(bitmap))
	}
	if len(prog) != 4 {
		t.Errorf("expected prog length 4, got %d", len(prog))
	}
}

func TestRestoreBitmapDropsPreviousChunkProgress(t *testing.T) {
	var tracker BitmapTracker
	tracker.InitBitmap(100, 100)
	tracker.UpdateChunkStatus(0, 60, types.ChunkCompleted)

	// A legacy snapshot can omit byte counts even when the layout is unchanged.
	tracker.RestoreBitmap(100, []byte{0}, 100)
	_, _, _, _, counts := tracker.GetBitmapSnapshot(true)
	if counts[0] != 0 || tracker.GetCompletedRanges() != nil {
		t.Fatalf("restored pending chunk retained counts %v or exact ranges", counts)
	}
}

func TestBitmapTracker_UpdateChunkStatus(t *testing.T) {
	bt := &BitmapTracker{}
	totalSize := int64(1000)
	chunkSize := int64(250)
	bt.InitBitmap(totalSize, chunkSize) // 4 chunks

	// Update first half of chunk 0
	inc := bt.UpdateChunkStatus(0, 125, types.ChunkCompleted)
	if inc != 125 {
		t.Errorf("expected increment 125, got %d", inc)
	}

	state := bt.GetChunkState(0)
	if state != types.ChunkDownloading {
		t.Errorf("expected state ChunkDownloading, got %v", state)
	}

	// Update second half of chunk 0
	inc = bt.UpdateChunkStatus(125, 125, types.ChunkCompleted)
	if inc != 125 {
		t.Errorf("expected increment 125, got %d", inc)
	}

	state = bt.GetChunkState(0)
	if state != types.ChunkCompleted {
		t.Errorf("expected state ChunkCompleted, got %v", state)
	}

	// Try to update chunk 0 again, should return 0 increment
	inc = bt.UpdateChunkStatus(0, 250, types.ChunkCompleted)
	if inc != 0 {
		t.Errorf("expected increment 0, got %d", inc)
	}
}

func TestBitmapTracker_ConcurrentUpdates(t *testing.T) {
	bt := &BitmapTracker{}
	totalSize := int64(10 * 1024 * 1024) // 10 MB
	chunkSize := int64(1024 * 1024)      // 1 MB
	bt.InitBitmap(totalSize, chunkSize)  // 10 chunks

	var wg sync.WaitGroup
	// Simulate 100 workers hammering the same chunks
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(workerID)))
			for j := 0; j < 1000; j++ {
				offset := rng.Int63n(totalSize)
				length := int64(1024) // 1 KB writes
				bt.UpdateChunkStatus(offset, length, types.ChunkCompleted)
			}
		}(i)
	}
	wg.Wait()

	// Each covered byte contributes once, regardless of worker order.
	_, _, _, _, prog := bt.GetBitmapSnapshot(true)
	var counted, covered int64
	for i, p := range prog {
		if p > chunkSize {
			t.Errorf("chunk %d has progress %d exceeding chunk size %d", i, p, chunkSize)
		}
		counted += p
	}
	for _, span := range bt.GetCompletedRanges() {
		covered += span.Length
	}
	if counted != covered {
		t.Fatalf("chunks counted %d bytes, exact ranges cover %d", counted, covered)
	}
}

func TestBitmapTracker_RecalculateProgress(t *testing.T) {
	bt := &BitmapTracker{}
	totalSize := int64(1000)
	chunkSize := int64(250)
	bt.InitBitmap(totalSize, chunkSize)

	// remaining tasks
	tasks := []types.Task{
		{Offset: 0, Length: 250},   // Chunk 0 completely missing
		{Offset: 250, Length: 125}, // Chunk 1 half missing
	}

	totalVerified := bt.RecalculateProgress(tasks)
	// total = 1000, missing = 375, verified should be 625
	if totalVerified != 625 {
		t.Errorf("expected totalVerified 625, got %d", totalVerified)
	}

	if bt.GetChunkState(0) != types.ChunkPending {
		t.Errorf("chunk 0 should be pending")
	}
	if bt.GetChunkState(1) != types.ChunkDownloading {
		t.Errorf("chunk 1 should be downloading")
	}
	if bt.GetChunkState(2) != types.ChunkCompleted {
		t.Errorf("chunk 2 should be completed")
	}
	if bt.GetChunkState(3) != types.ChunkCompleted {
		t.Errorf("chunk 3 should be completed")
	}
}

func TestBitmapTracker_RecalculateProgress_RestoredCompletedStaysFull(t *testing.T) {
	bt := &BitmapTracker{}
	totalSize := int64(1000)
	chunkSize := int64(250)
	bt.InitBitmap(totalSize, chunkSize)

	// Restore marked chunk 1 complete; remaining still covers it and half of chunk 2.
	bt.SetChunkState(1, types.ChunkCompleted)
	tasks := []types.Task{
		{Offset: 250, Length: 250}, // chunk 1 fully covered
		{Offset: 500, Length: 125}, // chunk 2 half remaining
	}

	totalVerified := bt.RecalculateProgress(tasks)
	// full-minus-remaining would be 1000-375=625; restoring chunk 1 adds 250 → 875.
	if totalVerified != 875 {
		t.Errorf("expected totalVerified 875, got %d", totalVerified)
	}

	if bt.GetChunkState(0) != types.ChunkCompleted {
		t.Errorf("chunk 0 should stay completed (no remaining)")
	}
	if bt.GetChunkState(1) != types.ChunkCompleted {
		t.Errorf("chunk 1 restored Completed must stay Completed")
	}
	if bt.GetChunkState(2) != types.ChunkDownloading {
		t.Errorf("chunk 2 partial must not be starved")
	}
	if bt.GetChunkState(3) != types.ChunkCompleted {
		t.Errorf("chunk 3 should stay completed")
	}

	_, _, _, _, prog := bt.GetBitmapSnapshot(true)
	if len(prog) != 4 {
		t.Fatalf("expected 4 chunk progress entries, got %d", len(prog))
	}
	if prog[1] != chunkSize {
		t.Errorf("chunk 1 progress = %d, want full %d", prog[1], chunkSize)
	}
	if prog[2] != 125 {
		t.Errorf("chunk 2 progress = %d, want 125 (partial not zeroed)", prog[2])
	}
}

func TestLegacyBitmapCapsProgressWithoutInferringRanges(t *testing.T) {
	var b BitmapTracker
	b.RestoreBitmap(150, []byte{0}, 100)
	b.SetChunkProgress([]int64{90, 25})
	if got := b.UpdateChunkStatus(50, 100, types.ChunkCompleted); got != 35 {
		t.Fatalf("increment = %d, want 35", got)
	}
	if b.GetCompletedRanges() != nil {
		t.Fatal("legacy counts cannot identify exact file positions")
	}
	event := types.DownloadEvent{Downloaded: 123}
	b.FillChunkSnapshot(&event)
	if event.Downloaded != 123 || event.CompletedRanges != nil {
		t.Fatalf("legacy snapshot changed verified bytes or inferred ranges: %+v", event)
	}
}

func TestReplayCreditsOnlyNewBytes(t *testing.T) {
	state := New("replay", 550)
	state.InitBitmap(550, 200)
	state.UpdateChunkStatus(50, 100, types.ChunkCompleted)
	state.UpdateChunkStatus(50, 100, types.ChunkCompleted)
	if got := state.Bytes.VerifiedProgress.Load(); got != 100 {
		t.Fatalf("verified after replay = %d, want 100", got)
	}

	// Bridge disjoint writes across chunks, including the short final chunk.
	state.UpdateChunkStatus(250, 50, types.ChunkCompleted)
	state.UpdateChunkStatus(425, 50, types.ChunkCompleted)
	state.UpdateChunkStatus(100, 400, types.ChunkCompleted)
	if got := state.Bytes.VerifiedProgress.Load(); got != 450 {
		t.Fatalf("verified after overlap = %d, want 450", got)
	}
	_, _, _, _, counts := state.GetBitmap()
	if !reflect.DeepEqual(counts, []int64{150, 200, 100}) {
		t.Fatalf("counts = %v, want [150 200 100]", counts)
	}
}

func TestResumeWithOverlappingTasks(t *testing.T) {
	state := New("resume", 1000)
	state.InitBitmap(1000, 250)
	state.RecalculateProgress([]types.Task{{Offset: 200, Length: 300}, {Offset: 100, Length: 300}})
	if got := state.Bytes.VerifiedProgress.Load(); got != 600 {
		t.Fatalf("verified on resume = %d, want 600", got)
	}
	state.UpdateChunkStatus(0, 400, types.ChunkCompleted)
	if got := state.Bytes.VerifiedProgress.Load(); got != 900 {
		t.Fatalf("verified after replay = %d, want 900", got)
	}
	if state.GetChunkState(1) != types.ChunkDownloading {
		t.Fatal("bytes 400 through 499 are still missing")
	}
}

func TestCompletedRangesPreserveFilePositions(t *testing.T) {
	var b BitmapTracker
	b.InitBitmap(1000, 1000)
	b.UpdateChunkStatus(100, 100, types.ChunkCompleted)
	b.UpdateChunkStatus(700, 100, types.ChunkCompleted)
	b.UpdateChunkStatus(150, 100, types.ChunkCompleted)
	want := []types.Task{{Offset: 100, Length: 150}, {Offset: 700, Length: 100}}
	got := b.GetCompletedRanges()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("completed ranges = %v, want %v", got, want)
	}
	got[0].Offset = 999
	if b.GetCompletedRanges()[0].Offset != 100 {
		t.Fatal("snapshot aliases live ranges")
	}
}

func TestCompletedRangesReconstructedAfterResume(t *testing.T) {
	var b BitmapTracker
	b.InitBitmap(1000, 250)
	remaining := []types.Task{{Offset: 800, Length: 200}, {Offset: 250, Length: 450}, {Offset: 0, Length: 100}}
	if got := b.RecalculateProgress(remaining); got != 250 {
		t.Fatalf("verified = %d, want 250", got)
	}
	want := []types.Task{{Offset: 100, Length: 150}, {Offset: 700, Length: 100}}
	if got := b.GetCompletedRanges(); !reflect.DeepEqual(got, want) {
		t.Fatalf("completed ranges = %v, want %v", got, want)
	}
	b.UpdateChunkStatus(250, 450, types.ChunkCompleted)
	want = []types.Task{{Offset: 100, Length: 700}}
	if got := b.GetCompletedRanges(); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged ranges = %v, want %v", got, want)
	}
}

func BenchmarkBitmap_UpdateChunkStatus(b *testing.B) {
	totalSize := int64(100 * 1024 * 1024)
	chunkSize := int64(1024 * 1024)
	bt := &BitmapTracker{}
	bt.InitBitmap(totalSize, chunkSize)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var i int64
		for pb.Next() {
			offset := (i * 1024) % totalSize
			bt.UpdateChunkStatus(offset, 1024, types.ChunkCompleted)
			i++
		}
	})
}

func BenchmarkBitmap_GetSnapshot(b *testing.B) {
	totalSize := int64(100 * 1024 * 1024)
	chunkSize := int64(1024 * 1024)
	bt := &BitmapTracker{}
	bt.InitBitmap(totalSize, chunkSize)

	// Simulate some downloaded state
	bt.UpdateChunkStatus(0, totalSize/2, types.ChunkCompleted)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bt.GetBitmapSnapshot(true)
	}
}
