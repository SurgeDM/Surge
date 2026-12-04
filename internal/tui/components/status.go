package components

import (
	"image/color"
	"sync"

	"github.com/SurgeDM/Surge/internal/tui/colors"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// DownloadStatus represents the state of a download
type DownloadStatus int

const (
	StatusQueued DownloadStatus = iota
	StatusConnecting
	StatusDownloading
	StatusPaused
	StatusComplete
	StatusMissing
	StatusError
)

// statusInfo holds the display properties for each status
type statusInfo struct {
	icon  string
	label string
}

var statusMap = map[DownloadStatus]statusInfo{
	StatusQueued:      {icon: "\u22ef", label: "Queued"},
	StatusConnecting:  {icon: "\u22ef", label: "Connecting"},
	StatusDownloading: {icon: "\u2b07", label: "Downloading"},
	StatusPaused:      {icon: "\u23f8", label: "Paused"},
	StatusComplete:    {icon: "\u2714", label: "Completed"},
	StatusMissing:     {icon: "\u2716", label: "File missing"},
	StatusError:       {icon: "\u2716", label: "Error"},
}

var (
	statusRenderCache  [StatusError + 1][2]string // [status][0:full,1:icon]
	queuedSpinnerStyle lipgloss.Style
	statusOnce         sync.Once
	cacheMu            sync.RWMutex
)

func InitializeStatusCache() {
	statusOnce.Do(func() {
		rebuildStatusCache()
		colors.RegisterThemeChangeHook(rebuildStatusCache)
	})
}

func rebuildStatusCache() {
	cacheMu.Lock()
	defer cacheMu.Unlock()

	for status := StatusQueued; status <= StatusError; status++ {
		info := statusMap[status]
		style := lipgloss.NewStyle().Foreground(status.Color())
		statusRenderCache[status][0] = style.Render(info.icon + " " + info.label)
		statusRenderCache[status][1] = style.Render(info.icon)
	}
	queuedSpinnerStyle = lipgloss.NewStyle().Foreground(StatusQueued.Color())
}

// Icon returns the status icon
func (s DownloadStatus) Icon() string {
	if info, ok := statusMap[s]; ok {
		return info.icon
	}
	return "?"
}

// Label returns the status label
func (s DownloadStatus) Label() string {
	if info, ok := statusMap[s]; ok {
		return info.label
	}
	return "Unknown"
}

// Color returns the status color
func (s DownloadStatus) Color() color.Color {
	switch s {
	case StatusQueued, StatusConnecting, StatusPaused:
		return colors.StatePaused()
	case StatusDownloading:
		return colors.StateDownloading()
	case StatusComplete:
		return colors.StateDone()
	case StatusMissing, StatusError:
		return colors.StateError()
	default:
		return colors.Gray()
	}
}

// Render returns the styled icon + label combination
func (s DownloadStatus) Render() string {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	if s >= StatusQueued && s <= StatusError {
		return statusRenderCache[s][0]
	}
	return "Unknown"
}

// RenderWithSpinner returns the styled icon + label combination, conditionally substituting a dynamic spinner for the Queued state
func (s DownloadStatus) RenderWithSpinner(spinnerView string) string {
	if s == StatusQueued || s == StatusConnecting {
		cacheMu.RLock()
		style := queuedSpinnerStyle
		cacheMu.RUnlock()
		return style.Render(ansi.Strip(spinnerView) + " " + s.Label())
	}
	return s.Render()
}

// RenderIcon returns just the styled icon
func (s DownloadStatus) RenderIcon() string {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	if s >= StatusQueued && s <= StatusError {
		return statusRenderCache[s][1]
	}
	return "?"
}

// DetermineStatus determines the DownloadStatus based on download state
// This centralizes the status determination logic that was duplicated in view.go and list.go
func DetermineStatus(done bool, paused bool, hasError bool, started bool, resuming bool, receivedBytes bool) DownloadStatus {
	switch {
	case hasError:
		return StatusError
	case done:
		return StatusComplete
	case paused && !resuming:
		return StatusPaused
	case !started || resuming:
		return StatusQueued
	case !receivedBytes:
		return StatusConnecting
	default:
		return StatusDownloading
	}
}
