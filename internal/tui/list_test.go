package tui

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"charm.land/bubbles/v2/list"
)

var testAnsiEscapeRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestNewDownloadListDisablesBuiltInFiltering(t *testing.T) {
	if NewDownloadList(80, 20).FilteringEnabled() {
		t.Fatal("download list filtering must remain disabled; dashboard search owns filtering")
	}
}

func TestDownloadItem_Description(t *testing.T) {
	spinnerView := "\u280b"

	tests := []struct {
		name     string
		model    *DownloadModel
		expected string
	}{
		{
			name: "Pausing State",
			model: &DownloadModel{
				pausing: true,
			},
			expected: "\u280b Pausing...",
		},
		{
			name: "Resuming State",
			model: &DownloadModel{
				resuming: true,
				started:  true,
			},
			expected: "\u280b Resuming...",
		},
		{
			name: "Queued State",
			model: &DownloadModel{
				Speed:      0,
				Downloaded: 0,
				done:       false,
				paused:     false,
				err:        nil,
			},
			expected: "\u280b Queued",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := DownloadItem{
				download:    tt.model,
				spinnerView: spinnerView,
			}
			desc := item.Description()
			plainDesc := testAnsiEscapeRE.ReplaceAllString(desc, "")
			if !strings.Contains(plainDesc, tt.expected) {
				t.Errorf("Description() = %q, want it to contain %q", plainDesc, tt.expected)
			}
		})
	}
}

func TestDownloadDelegateReservesRoomForCategory(t *testing.T) {
	d := newDownloadDelegate()
	m := list.New([]list.Item{}, d, 42, 10)
	item := DownloadItem{
		download: &DownloadModel{Filename: strings.Repeat("very-long-name-", 8) + ".mkv"},
		category: "Shows",
	}
	var buf bytes.Buffer
	d.Render(&buf, m, 0, item)
	if got := testAnsiEscapeRE.ReplaceAllString(buf.String(), ""); !strings.Contains(got, "[Shows]") {
		t.Fatalf("long-title row omitted category: %q", got)
	}
}

func BenchmarkDownloadDelegateRender(b *testing.B) {
	d := newDownloadDelegate()
	m := list.New([]list.Item{}, d, 100, 100)

	// mock download logic
	di := DownloadItem{
		download: &DownloadModel{
			ID:         "123",
			Filename:   "ubuntu-22.04.iso",
			Total:      1024 * 1024 * 1000,
			Downloaded: 1024 * 1024 * 500,
			Speed:      10 * 1024 * 1024,
		},
	}

	var buf bytes.Buffer
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		d.Render(&buf, m, 0, di)
	}
}

func TestDownloadItemCompletedHidesSpeedLimit(t *testing.T) {
	for _, rate := range []int64{0, 10 * 1024 * 1024} {
		d := &DownloadModel{Speed: 1024 * 1024, RateLimit: rate, RateLimitSet: true}
		item := DownloadItem{download: d}
		if got := strings.Contains(item.Description(), "Limit:"); got != (rate > 0) {
			t.Fatalf("active download limit visibility = %v for rate %d", got, rate)
		}
		d.done = true
		if strings.Contains(item.Description(), "Limit:") {
			t.Fatal("completed download should hide its speed limit")
		}
	}
}

func TestCompletedDownloadDescriptionShowsOnlyDownloadedSize(t *testing.T) {
	d := &DownloadModel{done: true, Total: 100 * 1024 * 1024, Downloaded: 1234}
	text := testAnsiEscapeRE.ReplaceAllString((DownloadItem{download: d}).Description(), "")
	if strings.Contains(text, "%") || strings.Contains(text, " / ") || strings.Contains(text, "100 MiB") {
		t.Fatalf("completed description contains progress or server size: %q", text)
	}
	if !strings.Contains(text, "1.2 KiB") {
		t.Fatalf("completed description lacks actual size: %q", text)
	}
}

func TestDownloadDisplayPercentReserves100ForCompletion(t *testing.T) {
	d := &DownloadModel{Downloaded: 999, Total: 1000}
	if got := downloadDisplayPercent(d); got != 99 {
		t.Fatalf("near-complete progress = %v, want 99", got)
	}
	d.Downloaded = d.Total
	if got := downloadDisplayPercent(d); got != 99 {
		t.Fatalf("unfinalized progress = %v, want 99", got)
	}
	d.done = true
	if got := downloadDisplayPercent(d); got != 100 {
		t.Fatalf("completed progress = %v, want 100", got)
	}
}
