package progress

import (
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/SurgeDM/Surge/internal/types"
)

type BitmapTracker struct {
	mu              sync.RWMutex
	chunkStatus     []atomic.Int32
	chunkProgress   []atomic.Int64
	actualChunkSize int64
	totalSize       int64
	completedRanges []types.Task // nil when only a legacy bitmap is available
}

// Reset clears the bitmap completely.
func (b *BitmapTracker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completedRanges = []types.Task{}
	if len(b.chunkStatus) > 0 {
		b.chunkStatus = make([]atomic.Int32, len(b.chunkStatus))
		b.chunkProgress = make([]atomic.Int64, len(b.chunkStatus))
	}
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
		b.chunkProgress = make([]atomic.Int64, len(b.chunkStatus))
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
	b.chunkStatus = make([]atomic.Int32, width)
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
		b.chunkStatus[i].Store(int32(status))
	}
	if len(b.chunkProgress) != len(b.chunkStatus) {
		b.chunkProgress = make([]atomic.Int64, len(b.chunkStatus))
	}
}

// SetChunkProgress updates chunk progress array from external sources.
func (b *BitmapTracker) SetChunkProgress(progress []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(progress) == 0 {
		return
	}
	if len(b.chunkProgress) != len(progress) {
		b.chunkProgress = make([]atomic.Int64, len(progress))
	}
	b.completedRanges = nil
	for i, v := range progress {
		b.chunkProgress[i].Store(v)
	}
}

// SetChunkState sets the state for a specific chunk index.
func (b *BitmapTracker) SetChunkState(index int, status types.ChunkStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completedRanges = nil
	b.setChunkState(index, status)
}

// setChunkState sets the state (internal, lock-free on the atomic).
func (b *BitmapTracker) setChunkState(index int, status types.ChunkStatus) {
	if index < 0 || index >= len(b.chunkStatus) {
		return
	}
	b.chunkStatus[index].Store(int32(status))
}

// GetChunkState gets the state for a specific chunk index.
func (b *BitmapTracker) GetChunkState(index int) types.ChunkStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.getChunkState(index)
}

func (b *BitmapTracker) getChunkState(index int) types.ChunkStatus {
	if index < 0 || index >= len(b.chunkStatus) {
		return types.ChunkPending
	}
	return types.ChunkStatus(b.chunkStatus[index].Load())
}

// UpdateChunkStatus updates the bitmap based on byte range and returns the incremented progress.
func (b *BitmapTracker) UpdateChunkStatus(offset, length int64, status types.ChunkStatus) (increment int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	totalSize := b.totalSize
	if len(b.chunkStatus) == 0 {
		return 0
	}

	if status == types.ChunkCompleted && b.completedRanges != nil {
		b.addCompletedRange(max(0, offset), min(totalSize, offset+length))
	}

	startIdx := int(offset / b.actualChunkSize)
	endIdx := int((offset + length - 1) / b.actualChunkSize)

	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx >= len(b.chunkStatus) {
		endIdx = len(b.chunkStatus) - 1
	}

	var totalIncrement int64

	for i := startIdx; i <= endIdx; i++ {
		chunkStart := int64(i) * b.actualChunkSize
		chunkEnd := chunkStart + b.actualChunkSize
		if chunkEnd > totalSize {
			chunkEnd = totalSize
		}

		updateStart := offset
		if updateStart < chunkStart {
			updateStart = chunkStart
		}

		updateEnd := offset + length
		if updateEnd > chunkEnd {
			updateEnd = chunkEnd
		}

		overlap := updateEnd - updateStart
		if overlap < 0 {
			overlap = 0
		}

		switch status {
		case types.ChunkCompleted:
			// Lock-free CAS loop to avoid overcounting under concurrent updates
			for {
				currentProg := b.chunkProgress[i].Load()
				remainingSpace := (chunkEnd - chunkStart) - currentProg

				inc := overlap
				if inc > remainingSpace {
					inc = remainingSpace
				}

				if inc <= 0 {
					// We might have already reached the end or overlap is zero.
					if currentProg >= (chunkEnd - chunkStart) {
						b.chunkStatus[i].Store(int32(types.ChunkCompleted))
					}
					break
				}

				if b.chunkProgress[i].CompareAndSwap(currentProg, currentProg+inc) {
					totalIncrement += inc
					if currentProg+inc >= (chunkEnd - chunkStart) {
						b.chunkStatus[i].Store(int32(types.ChunkCompleted))
					} else {
						b.chunkStatus[i].CompareAndSwap(int32(types.ChunkPending), int32(types.ChunkDownloading))
					}
					break
				}
			}
		case types.ChunkDownloading:
			b.chunkStatus[i].CompareAndSwap(int32(types.ChunkPending), int32(types.ChunkDownloading))
		}
	}

	return totalIncrement
}

// RecalculateProgress reconstructs ChunkProgress from remaining tasks and returns total verified bytes.
func (b *BitmapTracker) RecalculateProgress(remainingTasks []types.Task) (totalVerified int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	totalSize := b.totalSize
	if len(b.chunkStatus) == 0 {
		return 0
	}

	b.chunkProgress = make([]atomic.Int64, len(b.chunkStatus))
	var total int64
	for i := 0; i < len(b.chunkStatus); i++ {
		chunkStart := int64(i) * b.actualChunkSize
		chunkEnd := chunkStart + b.actualChunkSize
		if chunkEnd > totalSize {
			chunkEnd = totalSize
		}
		prog := chunkEnd - chunkStart
		b.chunkProgress[i].Store(prog)
		total += prog
	}

	for _, task := range remainingTasks {
		offset := task.Offset
		length := task.Length

		startIdx := int(offset / b.actualChunkSize)
		endIdx := int((offset + length - 1) / b.actualChunkSize)

		if startIdx < 0 {
			startIdx = 0
		}
		if endIdx >= len(b.chunkStatus) {
			endIdx = len(b.chunkStatus) - 1
		}

		for i := startIdx; i <= endIdx; i++ {
			chunkStart := int64(i) * b.actualChunkSize
			chunkEnd := chunkStart + b.actualChunkSize
			if chunkEnd > totalSize {
				chunkEnd = totalSize
			}

			taskStart := offset
			if taskStart < chunkStart {
				taskStart = chunkStart
			}

			taskEnd := offset + length
			if taskEnd > chunkEnd {
				taskEnd = chunkEnd
			}

			overlap := taskEnd - taskStart
			if overlap > 0 {
				newProg := b.chunkProgress[i].Add(-overlap)
				total -= overlap

				if newProg < 0 {
					total += -newProg
					b.chunkProgress[i].Store(0)
				}
			}
		}
	}

	// Recover exact file positions from the complement of the remaining ranges.
	b.completedRanges = []types.Task{}
	remaining := slices.Clone(remainingTasks)
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].Offset < remaining[j].Offset })
	var cursor int64
	for _, task := range remaining {
		if task.Length <= 0 {
			continue
		}
		start := max(0, min(totalSize, task.Offset))
		end := max(0, min(totalSize, task.Offset+task.Length))
		if start > cursor {
			b.addCompletedRange(cursor, start)
		}
		cursor = max(cursor, end)
	}
	b.addCompletedRange(cursor, totalSize)

	// Restore-time ChunkCompleted bits mean the bytes are already on disk.
	// Remaining coverage must not un-complete them before the status rewrite.
	for i := 0; i < len(b.chunkStatus); i++ {
		if types.ChunkStatus(b.chunkStatus[i].Load()) != types.ChunkCompleted {
			continue
		}
		chunkStart := int64(i) * b.actualChunkSize
		chunkEnd := chunkStart + b.actualChunkSize
		if chunkEnd > totalSize {
			chunkEnd = totalSize
		}
		b.addCompletedRange(chunkStart, chunkEnd)
		chunkSize := chunkEnd - chunkStart
		current := b.chunkProgress[i].Load()
		if current < chunkSize {
			total += chunkSize - current
			b.chunkProgress[i].Store(chunkSize)
		}
	}

	for i := 0; i < len(b.chunkStatus); i++ {
		chunkStart := int64(i) * b.actualChunkSize
		chunkEnd := chunkStart + b.actualChunkSize
		if chunkEnd > totalSize {
			chunkEnd = totalSize
		}
		chunkSize := chunkEnd - chunkStart

		prog := b.chunkProgress[i].Load()
		if prog >= chunkSize {
			b.chunkProgress[i].Store(chunkSize)
			b.chunkStatus[i].Store(int32(types.ChunkCompleted))
		} else if prog > 0 {
			b.chunkStatus[i].Store(int32(types.ChunkDownloading))
		} else {
			b.chunkProgress[i].Store(0)
			b.chunkStatus[i].Store(int32(types.ChunkPending))
		}
	}
	return total
}

// GetBitmapSnapshot returns a copy of bitmap metadata and optionally chunk progress.
func (b *BitmapTracker) GetBitmapSnapshot(includeProgress bool) ([]byte, int, int64, int64, []int64) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if len(b.chunkStatus) == 0 {
		return nil, 0, 0, 0, nil
	}

	result := make([]byte, (len(b.chunkStatus)+3)/4)

	for i := 0; i < len(b.chunkStatus); i++ {
		status := b.chunkStatus[i].Load()
		byteIndex := i / 4
		bitOffset := (i % 4) * 2
		val := byte(status) << bitOffset
		result[byteIndex] |= val
	}

	var progressResult []int64
	if includeProgress {
		progressResult = make([]int64, len(b.chunkProgress))
		for i := 0; i < len(b.chunkProgress); i++ {
			progressResult[i] = b.chunkProgress[i].Load()
		}
	}

	return result, len(b.chunkStatus), b.totalSize, b.actualChunkSize, progressResult
}

// addCompletedRange merges a written interval without losing its file position.
// Caller holds b.mu. The ranges remain sorted and disjoint.
func (b *BitmapTracker) addCompletedRange(start, end int64) {
	if end <= start {
		return
	}
	i := sort.Search(len(b.completedRanges), func(i int) bool {
		r := b.completedRanges[i]
		return r.Offset+r.Length >= start
	})
	j := i
	for j < len(b.completedRanges) && b.completedRanges[j].Offset <= end {
		r := b.completedRanges[j]
		start = min(start, r.Offset)
		end = max(end, r.Offset+r.Length)
		j++
	}
	b.completedRanges = slices.Replace(b.completedRanges, i, j, types.Task{Offset: start, Length: end - start})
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
