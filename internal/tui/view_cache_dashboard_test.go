package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/SurgeDM/Surge/internal/config"
	engineprogress "github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/types"
)

func cacheTestModel(t *testing.T) *RootModel {
	t.Helper()
	m := InitialRootModel(0, "test", nil, nil, config.DefaultSettings(), false)
	m.lastConfigCheckTime = time.Now()
	m.downloads = fullBenchModel(8).downloads
	for _, d := range m.downloads {
		d.StartTime = time.Time{}
		d.Elapsed = 10 * time.Second
		d.receivedBytes = true
	}
	const chunk = 1 << 20
	d := m.downloads[0]
	d.state = engineprogress.New(d.ID, 64*chunk)
	d.state.InitBitmap(64*chunk, chunk)
	d.state.Bitmap.UpdateChunkStatus(0, 8*chunk, types.ChunkCompleted)
	m.pinnedTab = TabActive
	m.activeTab = TabActive
	m.SpeedHistory = make([]float64, GraphHistoryPoints)
	m.addLogEntry("first")
	m.addLogEntry("second")
	m.UpdateListItems()
	resizeCacheTestModel(&m, 160, 50)
	return &m
}

func resizeCacheTestModel(m *RootModel, width, height int) {
	m.width, m.height = width, height
	updated, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	*m = updated.(RootModel)
	m.lastResizeTime = time.Time{}
}

// uncachedView renders the same model with every pane cache empty.
func uncachedView(m *RootModel) string {
	fresh := *m
	fresh.chunkMapCache = nil
	fresh.graphBoxCache = nil
	fresh.headerBoxCache = nil
	fresh.logBoxCache = nil
	fresh.listBoxCache = nil
	fresh.detailsPaneCache = nil
	fresh.logoCache = ""
	fresh.graphRenderer = NewGraphRenderer()
	return fresh.View().Content
}

// Each change must reach the screen on the next frame, even though nothing
// rebuilds the list or explicitly invalidates a cache.
func TestDashboardCachesNeverShowStalePanes(t *testing.T) {
	tests := []struct {
		name   string
		change func(*RootModel, *DownloadModel)
	}{
		{"progress", func(_ *RootModel, d *DownloadModel) { d.Downloaded += 300 << 20 }},
		{"total", func(_ *RootModel, d *DownloadModel) { d.Total *= 2 }},
		{"speed", func(_ *RootModel, d *DownloadModel) { d.Speed *= 3 }},
		{"rate limit", func(_ *RootModel, d *DownloadModel) { d.RateLimitSet, d.RateLimit = true, 1<<20 }},
		{"connections", func(_ *RootModel, d *DownloadModel) { d.Connections = 17 }},
		{"elapsed", func(_ *RootModel, d *DownloadModel) { d.Elapsed = time.Hour }},
		{"start time", func(_ *RootModel, d *DownloadModel) { d.Elapsed, d.StartTime = 0, time.Now().Add(-90*time.Minute) }},
		{"eta", func(_ *RootModel, d *DownloadModel) { d.lastETA = 42 * time.Minute }},
		{"filename", func(_ *RootModel, d *DownloadModel) { d.Filename = "renamed.iso" }},
		{"url", func(_ *RootModel, d *DownloadModel) { d.URL = "https://example.com/new" }},
		{"destination", func(_ *RootModel, d *DownloadModel) { d.Destination = "/elsewhere/file.iso" }},
		{"paused", func(_ *RootModel, d *DownloadModel) { d.paused = true }},
		{"pausing", func(_ *RootModel, d *DownloadModel) { d.pausing = true }},
		{"resuming", func(_ *RootModel, d *DownloadModel) { d.resuming = true }},
		{"rate limited", func(_ *RootModel, d *DownloadModel) { d.rateLimited = true }},
		{"connecting", func(_ *RootModel, d *DownloadModel) { d.receivedBytes = false }},
		{"phase", func(_ *RootModel, d *DownloadModel) { d.phase = "verifying" }},
		{"moving", func(_ *RootModel, d *DownloadModel) { d.moving = true }},
		{"processing", func(_ *RootModel, d *DownloadModel) { d.processing = true }},
		{"hook failure", func(_ *RootModel, d *DownloadModel) { d.processed, d.hookError = true, "exit 1" }},
		{"done", func(_ *RootModel, d *DownloadModel) { d.done = true }},
		{"file missing", func(_ *RootModel, d *DownloadModel) { d.done, d.fileMissing = true, true }},
		{"error", func(_ *RootModel, d *DownloadModel) { d.err = errors.New("boom") }},
		{"mirrors", func(_ *RootModel, d *DownloadModel) {
			d.state.SetMirrors([]types.MirrorStatus{{URL: "https://example.com", Active: true}})
		}},
		{"chunks", func(_ *RootModel, d *DownloadModel) {
			d.state.Bitmap.UpdateChunkStatus(16<<20, 20<<20, types.ChunkCompleted)
		}},
		{"recent writes", func(_ *RootModel, d *DownloadModel) {
			d.writingRanges = []types.Task{{Offset: 0, Length: 8 << 20}}
			d.lastMapWrite = time.Now()
		}},
		{"selection", func(m *RootModel, _ *DownloadModel) { m.list.Select(2) }},
		{"another row", func(m *RootModel, _ *DownloadModel) { m.downloads[1].pausing = true }},
		{"active tab", func(m *RootModel, _ *DownloadModel) { m.activeTab = TabAll }},
		{"pinned tab", func(m *RootModel, _ *DownloadModel) { m.pinnedTab = -1 }},
		{"search", func(m *RootModel, _ *DownloadModel) { m.searchQuery = "file" }},
		{"log entry", func(m *RootModel, _ *DownloadModel) { m.addLogEntry("third") }},
		{"log focus", func(m *RootModel, _ *DownloadModel) { m.logFocused = true; m.refreshLogViewportContent() }},
		{"log shortcut", func(m *RootModel, _ *DownloadModel) {
			m.keys.Dashboard.Log = key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "log"))
		}},
		{"server", func(m *RootModel, _ *DownloadModel) { m.ServerPort = 1701 }},
		{"graph", func(m *RootModel, _ *DownloadModel) { m.SpeedHistory[len(m.SpeedHistory)-1] = 9e6 }},
		{"resize", func(m *RootModel, _ *DownloadModel) { resizeCacheTestModel(m, 130, 42) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := cacheTestModel(t)
			before := m.View().Content
			if again := m.View().Content; again != before {
				t.Fatal("unchanged model rendered differently from cache")
			}
			tt.change(m, m.GetSelectedDownload())
			got := m.View().Content
			if got == before {
				t.Fatal("change did not reach the screen")
			}
			if got != uncachedView(m) {
				t.Fatal("cached frame differs from a fresh render")
			}
		})
	}
}

func TestChunkMapCacheDropsExpiredWriteHighlight(t *testing.T) {
	m := cacheTestModel(t)
	plain := m.View().Content
	d := m.GetSelectedDownload()
	d.writingRanges = []types.Task{{Offset: 0, Length: 8 << 20}}
	d.lastMapWrite = time.Now()
	if m.View().Content == plain {
		t.Fatal("recent writes were not highlighted")
	}
	d.lastMapWrite = time.Now().Add(-2 * writingHighlightDuration)
	if m.View().Content != plain {
		t.Fatal("write highlight outlived its duration")
	}
}

// The dashboard skips the final width and height clamp, so every layout has to
// produce a full-height rectangle that fits the terminal.
func TestDashboardLayoutIsRectangular(t *testing.T) {
	m := cacheTestModel(t)
	for width := MinTermWidth; width <= 220; width += 7 {
		for height := MinTermHeight; height <= 60; height += 6 {
			resizeCacheTestModel(m, width, height)
			lines := strings.Split(m.View().Content, "\n")
			size := fmt.Sprintf("%dx%d", width, height)
			if len(lines) != height {
				t.Fatalf("%s: rendered %d lines", size, len(lines))
			}
			want := lipgloss.Width(lines[0])
			if want > width {
				t.Fatalf("%s: frame is %d cells wide", size, want)
			}
			for i, line := range lines {
				if w := lipgloss.Width(line); w != want {
					t.Fatalf("%s: line %d is %d cells wide, want %d", size, i, w, want)
				}
			}
		}
	}
}
