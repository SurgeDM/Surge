package progress

import (
	"slices"
	"sort"
	"sync"

	"github.com/SurgeDM/Surge/internal/types"
)

type BitmapTracker struct {
	mu              sync.RWMutex
	chunkStatus     []types.ChunkStatus
	chunkProgress   []int64
	actualChunkSize int64
	totalSize       int64
	completedRanges []types.Task // nil when only a legacy bitmap is available
}

// Reset clears the bitmap completely.
func (b *BitmapTracker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completedRanges = []types.Task{}
	clear(b.chunkStatus)
	b.chunkProgress = make([]int64, len(b.chunkStatus))
}

// InitBitmap preserves existing progress only for an identical layout.
func (b *BitmapTracker) InitBitmap(totalSize, chunkSize int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.totalSize == totalSize && b.actualChunkSize == chunkSize {
		return
	}
	if b.initLayout(totalSize, chunkSize) {
		b.completedRanges = []types.Task{}
	}
}

// initLayout keeps the dimensions and the storage they describe under one lock.
func (b *BitmapTracker) initLayout(totalSize, chunkSize int64) bool {
	if totalSize <= 0 || chunkSize <= 0 {
		return false
	}
	width := int(1 + (totalSize-1)/chunkSize)
	if width <= 0 {
		return false
	}
	b.totalSize = totalSize
	b.actualChunkSize = chunkSize
	b.chunkStatus = make([]types.ChunkStatus, width)
	if len(b.chunkProgress) == width {
		clear(b.chunkProgress)
	} else {
		b.chunkProgress = make([]int64, width)
	}
	return true
}

// RestoreBitmap restores the chunk bitmap from saved state.
func (b *BitmapTracker) RestoreBitmap(totalSize int64, bitmap []byte, chunkSize int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(bitmap) == 0 || !b.initLayout(totalSize, chunkSize) {
		return
	}
	b.completedRanges = nil
	for i := range min(len(b.chunkStatus), len(bitmap)*4) {
		status := (bitmap[i/4] >> ((i % 4) * 2)) & 3
		b.chunkStatus[i] = types.ChunkStatus(status)
	}
}

// SetChunkProgress updates chunk progress array from external sources.
func (b *BitmapTracker) SetChunkProgress(progress []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(progress) == 0 {
		return
	}
	b.completedRanges = nil
	b.chunkProgress = slices.Clone(progress)
}

// SetChunkState sets the state for a specific chunk index.
func (b *BitmapTracker) SetChunkState(index int, status types.ChunkStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completedRanges = nil
	if index < 0 || index >= len(b.chunkStatus) {
		return
	}
	b.chunkStatus[index] = status
}

// GetChunkState gets the state for a specific chunk index.
func (b *BitmapTracker) GetChunkState(index int) types.ChunkStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if index < 0 || index >= len(b.chunkStatus) {
		return types.ChunkPending
	}
	return b.chunkStatus[index]
}

// UpdateChunkStatus returns the number of newly verified bytes.
func (b *BitmapTracker) UpdateChunkStatus(offset, length int64, status types.ChunkStatus) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	start, end := max(0, offset), min(b.totalSize, offset+length)
	if start >= end {
		return 0
	}
	switch status {
	case types.ChunkCompleted:
		if b.completedRanges == nil {
			// Legacy snapshots have counts but no byte positions.
			return b.credit(start, end)
		}
		return b.addCompletedRange(start, end)
	case types.ChunkDownloading:
		for i := start / b.actualChunkSize; i <= (end-1)/b.actualChunkSize; i++ {
			if b.chunkStatus[i] == types.ChunkPending {
				b.chunkStatus[i] = types.ChunkDownloading
			}
		}
	}
	return 0
}

// credit distributes a newly covered span across chunks. The caller holds b.mu.
func (b *BitmapTracker) credit(start, end int64) int64 {
	var added int64
	for start < end {
		i := start / b.actualChunkSize
		chunkStart := i * b.actualChunkSize
		chunkEnd := min(chunkStart+b.actualChunkSize, b.totalSize)
		next := min(end, chunkEnd)
		size := chunkEnd - chunkStart
		inc := min(next-start, max(0, size-b.chunkProgress[i]))
		b.chunkProgress[i] += inc
		added += inc
		if b.chunkProgress[i] >= size {
			b.chunkStatus[i] = types.ChunkCompleted
		} else if b.chunkStatus[i] == types.ChunkPending {
			b.chunkStatus[i] = types.ChunkDownloading
		}
		start = next
	}
	return added
}

// RecalculateProgress reconstructs verified coverage from a resume snapshot.
func (b *BitmapTracker) RecalculateProgress(remainingTasks []types.Task) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.chunkStatus) == 0 {
		return 0
	}

	b.completedRanges = []types.Task{}
	b.chunkProgress = make([]int64, len(b.chunkStatus))
	for i, status := range b.chunkStatus {
		if status != types.ChunkCompleted {
			b.chunkStatus[i] = types.ChunkPending
		}
	}

	// Walk the gaps in the union of remaining tasks, leaving queue order intact.
	remaining := slices.Clone(remainingTasks)
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].Offset < remaining[j].Offset })
	var cursor, verified int64
	for _, task := range remaining {
		if task.Length <= 0 {
			continue
		}
		start := min(b.totalSize, task.Offset)
		if start > cursor {
			verified += b.addCompletedRange(cursor, start)
		}
		cursor = max(cursor, task.Offset+task.Length)
	}
	verified += b.addCompletedRange(cursor, b.totalSize)

	// A completed bit on disk takes precedence over a conflicting remaining task.
	for i, status := range b.chunkStatus {
		if status != types.ChunkCompleted {
			continue
		}
		start := int64(i) * b.actualChunkSize
		end := min(start+b.actualChunkSize, b.totalSize)
		if b.chunkProgress[i] < end-start {
			verified += b.addCompletedRange(start, end)
		}
	}
	return verified
}

// GetBitmapSnapshot returns a copy of bitmap metadata and optionally chunk progress.
func (b *BitmapTracker) GetBitmapSnapshot(includeProgress bool) ([]byte, int, int64, int64, []int64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.bitmapSnapshot(includeProgress)
}

// The caller holds b.mu for reading.
func (b *BitmapTracker) bitmapSnapshot(includeProgress bool) ([]byte, int, int64, int64, []int64) {
	if len(b.chunkStatus) == 0 {
		return nil, 0, 0, 0, nil
	}
	result := make([]byte, (len(b.chunkStatus)+3)/4)
	for i, status := range b.chunkStatus {
		result[i/4] |= byte(status) << ((i % 4) * 2)
	}
	var counts []int64
	if includeProgress {
		counts = slices.Clone(b.chunkProgress)
	}
	return result, len(b.chunkStatus), b.totalSize, b.actualChunkSize, counts
}

// FillChunkSnapshot captures all chunk fields at the same point in time.
// Legacy bitmaps lack exact coverage, so keep the caller's downloaded count.
func (b *BitmapTracker) FillChunkSnapshot(event *types.DownloadEvent) {
	b.mu.RLock()
	event.ChunkBitmap, event.BitmapWidth, _, event.ChunkSize, event.ChunkProgress = b.bitmapSnapshot(true)
	event.CompletedRanges = slices.Clone(b.completedRanges)
	b.mu.RUnlock()

	if event.CompletedRanges == nil || event.BitmapWidth == 0 {
		return
	}
	event.Downloaded = 0
	for _, r := range event.CompletedRanges {
		event.Downloaded += r.Length
	}
}

// addCompletedRange credits only gaps in [start, end) and merges adjacent ranges.
// The caller holds b.mu. The ranges remain sorted and disjoint.
func (b *BitmapTracker) addCompletedRange(start, end int64) int64 {
	if start >= end {
		return 0
	}
	ranges := b.completedRanges
	i := sort.Search(len(ranges), func(i int) bool {
		return ranges[i].Offset+ranges[i].Length >= start
	})
	j := i
	cursor := start
	var added int64
	for j < len(ranges) && ranges[j].Offset <= end {
		r := ranges[j]
		added += b.credit(cursor, r.Offset)
		cursor = r.Offset + r.Length
		start = min(start, r.Offset)
		j++
	}
	added += b.credit(cursor, end)
	end = max(end, cursor)
	b.completedRanges = slices.Replace(ranges, i, j, types.Task{Offset: start, Length: end - start})
	return added
}

// GetCompletedRanges returns exact downloaded intervals, or nil for legacy snapshots.
func (b *BitmapTracker) GetCompletedRanges() []types.Task {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.completedRanges)
}

func (b *BitmapTracker) SetCompletedRanges(ranges []types.Task) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completedRanges = slices.Clone(ranges)
}
