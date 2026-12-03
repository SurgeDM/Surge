package components

import (
	"strings"
	"testing"

	"github.com/SurgeDM/Surge/internal/tui/colors"
)

func init() {
	InitializeStatusCache()
}

func TestStatusRender_ReflectsThemeChanges(t *testing.T) {
	prev := colors.IsDarkMode()
	t.Cleanup(func() { colors.SetDarkMode(prev) })

	colors.SetDarkMode(false)
	light := StatusDownloading.Render()

	colors.SetDarkMode(true)
	dark := StatusDownloading.Render()

	if light == dark {
		t.Fatal("expected status rendering to change when theme changes")
	}
}

func TestStatusRenderWithSpinner(t *testing.T) {
	spinnerFrame := "\u280b"

	queuedStr := StatusQueued.RenderWithSpinner(spinnerFrame)
	if !strings.Contains(queuedStr, spinnerFrame+" Queued") {
		t.Errorf("expected Queued status to contain '%s Queued', got: %s", spinnerFrame, queuedStr)
	}

	downloadingStr := StatusDownloading.RenderWithSpinner(spinnerFrame)
	if strings.Contains(downloadingStr, spinnerFrame) {
		t.Errorf("expected Downloading status to ignore spinner '%s', got: %s", spinnerFrame, downloadingStr)
	}
}

func TestDetermineStatus(t *testing.T) {
	tests := []struct {
		name          string
		done          bool
		paused        bool
		hasError      bool
		started       bool
		resuming      bool
		receivedBytes bool
		expected      DownloadStatus
	}{
		{
			name:     "Error takes highest precedence",
			done:     true,
			paused:   true,
			hasError: true,
			started:  true,
			resuming: true,
			expected: StatusError,
		},
		{
			name:     "Done takes precedence over paused",
			done:     true,
			paused:   true,
			hasError: false,
			started:  true,
			resuming: false,
			expected: StatusComplete,
		},
		{
			name:     "Paused but resuming is queued",
			done:     false,
			paused:   true,
			hasError: false,
			started:  true,
			resuming: true,
			expected: StatusQueued,
		},
		{
			name:     "Paused and not resuming is paused",
			done:     false,
			paused:   true,
			hasError: false,
			started:  true,
			resuming: false,
			expected: StatusPaused,
		},
		{
			name:     "Not started is queued",
			done:     false,
			paused:   false,
			hasError: false,
			started:  false,
			resuming: false,
			expected: StatusQueued,
		},
		{
			name:     "Started without bytes is connecting",
			started:  true,
			expected: StatusConnecting,
		},
		{
			name:          "Started with bytes is downloading",
			receivedBytes: true,
			done:          false,
			paused:        false,
			hasError:      false,
			started:       true,
			resuming:      false,
			expected:      StatusDownloading,
		},
		{
			name:     "Started but resuming is queued",
			done:     false,
			paused:   false,
			hasError: false,
			started:  true,
			resuming: true,
			expected: StatusQueued,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DetermineStatus(tt.done, tt.paused, tt.hasError, tt.started, tt.resuming, tt.receivedBytes)
			if got != tt.expected {
				t.Errorf("DetermineStatus() = %v, want %v", got, tt.expected)
			}
		})
	}
}
