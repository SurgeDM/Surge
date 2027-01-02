package tui

import (
	"hash/maphash"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/SurgeDM/Surge/internal/tui/colors"
	"github.com/SurgeDM/Surge/internal/tui/components"
	"github.com/SurgeDM/Surge/internal/types"
)

// chunkMapRenderKey identifies a rendered chunk map box so the per-block
// recompute (visual chunk downsample + lipgloss.Render per block) only runs
// when what it draws actually changed, mirroring GraphRenderer.
type chunkMapRenderKey struct {
	selectedID string
	data       uint64 // hash of the bitmap, chunk progress and highlighted ranges
	paused     bool
	totalSize  int64
	chunkSize  int64
	width      int
	height     int
}

var chunkMapSeed = maphash.MakeSeed()

func chunkMapDataHash(bitmap []byte, bitmapWidth int, progress []int64, completed, writing []types.Task) uint64 {
	var h maphash.Hash
	h.SetSeed(chunkMapSeed)
	maphash.WriteComparable(&h, [5]int{bitmapWidth, len(bitmap), len(progress), len(completed), len(writing)})
	_, _ = h.Write(bitmap)
	for _, p := range progress {
		maphash.WriteComparable(&h, p)
	}
	for _, ranges := range [][]types.Task{completed, writing} {
		for _, r := range ranges {
			maphash.WriteComparable(&h, r)
		}
	}
	return h.Sum64()
}

// renderChunkMapBox returns the visual chunk map layout inside a btop box.
func (m *RootModel) renderChunkMapBox(width, height int, selected *DownloadModel, bitmap []byte, bitmapWidth int, totalSize, chunkSize int64, chunkProgress []int64) string {
	// Lazy-allocate: View() has a value receiver so inline fields would be
	// discarded each frame; the cache must live behind a pointer like
	// graphRenderer to survive between View() calls.
	if m.chunkMapCache == nil {
		m.chunkMapCache = &renderCache[chunkMapRenderKey]{}
	}
	var completed, writing []types.Task
	if selected.state != nil {
		completed = selected.state.Bitmap.GetCompletedRanges()
		if !selected.done && time.Since(selected.lastMapWrite) < writingHighlightDuration {
			writing = selected.writingRanges
		}
	}
	key := chunkMapRenderKey{
		selectedID: selected.ID,
		data:       chunkMapDataHash(bitmap, bitmapWidth, chunkProgress, completed, writing),
		paused:     selected.paused,
		totalSize:  totalSize,
		chunkSize:  chunkSize,
		width:      width,
		height:     height,
	}
	if render, ok := m.chunkMapCache.Get(key); ok {
		return render
	}

	contentWidth := width - components.BorderFrameWidth
	contentHeight := height - components.BorderFrameHeight

	if contentWidth < 0 {
		contentWidth = 0
	}
	if contentHeight < 1 {
		contentHeight = 1
	}

	var innerContent string
	if len(bitmap) == 0 || bitmapWidth == 0 {
		innerContent = renderEmptyMessage(contentWidth, contentHeight, "Chunk visualization not available")
	} else {
		targetRows := contentHeight
		if targetRows < 3 {
			targetRows = 3
		}
		if targetRows > 5 {
			targetRows = 5 // Maximum 5 rows for compact look
		}

		chunkMapPadding := lipgloss.NewStyle().Padding(0, 2)
		chunkMapContentWidth := contentWidth - chunkMapPadding.GetHorizontalFrameSize()
		if chunkMapContentWidth < 4 {
			chunkMapContentWidth = 4
		}

		chunkMap := components.NewChunkMapModel(bitmap, bitmapWidth, chunkMapContentWidth, targetRows, selected.paused, totalSize, chunkSize, chunkProgress)
		chunkMap.CompletedRanges = completed
		chunkMap.WritingRanges = writing
		chunkContentWrapper := chunkMapPadding.Render(chunkMap.View())

		innerContent = lipgloss.Place(contentWidth, contentHeight, lipgloss.Center, lipgloss.Top, chunkContentWrapper)
	}

	render := renderBtopBox("", PaneTitleStyle.Render(" Chunk Map "), innerContent, width, height, colors.Gray())
	return m.chunkMapCache.Set(key, render)
}
