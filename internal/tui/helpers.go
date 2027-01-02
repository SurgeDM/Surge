package tui

import (
	"github.com/SurgeDM/Surge/internal/orchestrator"
	engineprogress "github.com/SurgeDM/Surge/internal/progress"

	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/service"
	"github.com/SurgeDM/Surge/internal/tui/colors"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// addLogEntry adds a log entry to the log viewport
func (m *RootModel) addLogEntry(msg string) {
	m.addStyledLogEntry(logPlain, msg)
}

type logKind uint8

const (
	logPlain logKind = iota
	logStarted
	logComplete
	logError
	logPaused
)

func (m *RootModel) addStyledLogEntry(kind logKind, msg string) {
	follow := !m.logFocused || (m.state != LogMessageState && m.logCursor >= len(m.logEntries)-1)
	timestamp := time.Now().Format("15:04:05")
	entry := fmt.Sprintf("[%s] %s", timestamp, msg)
	if len(m.logKinds) != len(m.logEntries) {
		m.logKinds = make([]logKind, len(m.logEntries))
	}
	m.logEntries = append(m.logEntries, entry)
	m.logKinds = append(m.logKinds, kind)

	// Keep only the last 100 entries to prevent memory issues
	if len(m.logEntries) > 100 {
		m.logEntries = m.logEntries[len(m.logEntries)-100:]
		m.logKinds = m.logKinds[len(m.logKinds)-100:]
		m.logCursor = max(0, m.logCursor-1)
	}

	if follow {
		m.logCursor = len(m.logEntries) - 1
	}
	m.refreshLogViewportContent()
}

// refreshLogViewportContent re-renders log entries with current viewport wrapping.
func (m *RootModel) refreshLogViewportContent() {
	width := m.logViewport.Width()
	if width <= 0 {
		return
	}

	// Render each entry at the viewport width so the content fills the pane.
	// TruncateTwoLines ensures long messages don't overflow the UI.

	var wrappedEntries []string
	var selectedStart, selectedEnd int
	for i, entry := range m.logEntries {
		style := lipgloss.NewStyle().Foreground(colors.Foreground())
		if i < len(m.logKinds) {
			switch m.logKinds[i] {
			case logStarted:
				style = LogStyleStarted
			case logComplete:
				style = LogStyleComplete
			case logError:
				style = LogStyleError
			case logPaused:
				style = LogStylePaused
			}
		}
		selected := m.logFocused && i == m.logCursor
		if selected {
			style = style.Reverse(true)
			selectedStart = len(wrappedEntries)
		}
		wrapped := utils.TruncateTwoLines(style.Render(entry), width)
		wrappedEntries = append(wrappedEntries, strings.Split(wrapped, "\n")...)
		if selected {
			selectedEnd = len(wrappedEntries)
		}
	}

	// Bottom-align entries if they don't fill the viewport
	height := m.logViewport.Height()
	if height > 0 && len(wrappedEntries) < height {
		padding := make([]string, height-len(wrappedEntries), height)
		wrappedEntries = append(padding, wrappedEntries...)
		selectedStart += len(padding)
		selectedEnd += len(padding)
	}

	m.logViewport.SetContent(strings.Join(wrappedEntries, "\n"))
	if !m.logFocused || m.logCursor == len(m.logEntries)-1 {
		m.logViewport.GotoBottom()
	} else if selectedStart < m.logViewport.YOffset() {
		m.logViewport.SetYOffset(selectedStart)
	} else if selectedEnd > m.logViewport.YOffset()+height {
		m.logViewport.SetYOffset(min(selectedStart, selectedEnd-height))
	}
}

// removeDownloadByID removes a download from the in-memory list.
// Returns true if a download was removed.
func (m *RootModel) removeDownloadByID(id string) bool {
	for i, d := range m.downloads {
		if d.ID == id {
			m.downloads = append(m.downloads[:i], m.downloads[i+1:]...)
			return true
		}
	}
	return false
}

func (m *RootModel) handleFilePickerSelection(path string) (tea.Model, tea.Cmd) {
	path = filepath.Clean(path)
	switch m.filepickerOrigin {
	case FilePickerOriginTheme:
		m.Settings.General.ThemePath.Value = path
		m.ApplyTheme(config.Resolve[int](m.Settings.General.Theme), path)
		m.filepickerOrigin = FilePickerOriginNone
		m.state = SettingsState
		m.resetFilepickerToDirMode()
		return m, nil
	case FilePickerOriginCategory:
		m.catMgrInputs[3].SetValue(path)
		m.filepickerOrigin = FilePickerOriginNone
		m.state = SettingsState
		m.resetFilepickerToDirMode()
		return m, nil
	case FilePickerOriginSettings:
		m.Settings.General.DefaultDownloadDir.Value = path
		m.filepickerOrigin = FilePickerOriginNone
		m.state = SettingsState
		m.resetFilepickerToDirMode()
		return m, nil
	case FilePickerOriginExtension:
		m.inputs[2].SetValue(path)
		m.focusInput(2)
		m.filepickerOrigin = FilePickerOriginNone
		m.state = ExtensionConfirmationState
		return m, nil

	default:
		m.inputs[2].SetValue(path)
		m.focusInput(2)
		m.filepickerOrigin = FilePickerOriginNone
		m.state = InputState
		return m, nil
	}
}

func (m *RootModel) handleFilePickerGotoHome() tea.Cmd {
	var targetDir string
	if m.filepickerOrigin == FilePickerOriginTheme {
		targetDir = config.GetThemesDir()
	} else {
		targetDir = config.Resolve[string](m.Settings.General.DefaultDownloadDir)
		if targetDir == "" {
			homeDir, _ := os.UserHomeDir()
			targetDir = filepath.Join(homeDir, "Downloads")
		}
	}
	fp := newFilepicker(targetDir)
	fp.FileAllowed = m.filepicker.FileAllowed
	fp.DirAllowed = m.filepicker.DirAllowed
	fp.AllowedTypes = m.filepicker.AllowedTypes
	m.filepicker = fp
	return m.filepicker.Init()
}

func (m *RootModel) resetFilepickerToDirMode() {
	m.applyFilePickerMode(false, true)
	m.filepicker.AllowedTypes = nil
}

func (m *RootModel) applyFilePickerMode(fileAllowed, dirAllowed bool) {
	m.filepicker.FileAllowed = fileAllowed
	m.filepicker.DirAllowed = dirAllowed

}

func (m *RootModel) openDirectoryPicker(origin FilePickerOrigin, originalPath, browseDir string, fileAllowed, dirAllowed bool) tea.Cmd {
	m.filepickerOrigin = origin
	m.filepickerOriginalPath = originalPath
	m.state = FilePickerState
	m.filepicker = newFilepicker(browseDir)
	m.applyFilePickerMode(fileAllowed, dirAllowed)

	return m.filepicker.Init()
}

// checkForDuplicate checks if a compatible download already exists
func (m RootModel) checkForDuplicate(url string) *orchestrator.DuplicateResult {
	activeDownloads := func() map[string]*types.DownloadRecord {
		active := make(map[string]*types.DownloadRecord)
		for _, d := range m.downloads {
			if !d.done {
				state := &engineprogress.DownloadProgress{}
				// Create dummy config to pass into processing duplicate check
				active[d.ID] = &types.DownloadRecord{
					URL:           d.URL,
					Filename:      d.Filename,
					ProgressState: state,
				}
			}
		}
		return active
	}
	return orchestrator.CheckForDuplicate(url, activeDownloads)
}

// renderEmptyMessage provides a consistent visual for "no data" states in dashboard panes.
func renderEmptyMessage(width, height int, message string) string {
	if width < 1 || height < 1 {
		return ""
	}
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center,
		EmptyMessageStyle.Render(message))
}

func (m *RootModel) refreshSettings() error {
	if provider, ok := m.Service.(service.SettingsService); ok && !m.SettingsReadOnly {
		settings, err := provider.GetSettings()
		if err != nil {
			return err
		}
		m.Settings = settings
	}
	return nil
}

func (m *RootModel) snapshotSettings() {
	if m.Settings == nil {
		return
	}
	// Deep clone settings to compare restart-required fields later.
	m.SettingsBaseline = m.Settings.Clone()
}

func asFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case time.Duration:
		return float64(v), true
	default:
		return 0, false
	}
}

func settingsEqual(s1, s2 *config.Setting) bool {
	if s1 == nil || s2 == nil {
		return s1 == s2
	}
	// If both are numbers, compare their float64 representations to handle JSON deserialization type differences (int vs float64)
	switch s1.Type {
	case "int", "int64", "float64", "duration":
		v1, ok1 := asFloat64(s1.Value)
		v2, ok2 := asFloat64(s2.Value)
		if ok1 && ok2 {
			return v1 == v2
		}
		return reflect.DeepEqual(s1.Value, s2.Value)
	default:
		return reflect.DeepEqual(s1.Value, s2.Value)
	}
}

func (m *RootModel) checkRestartRequirement() bool {
	if m.Settings == nil || m.SettingsBaseline == nil {
		return false
	}

	for i, cat := range m.Settings.CategoriesList {
		if i >= len(m.SettingsBaseline.CategoriesList) {
			continue
		}
		baselineCat := m.SettingsBaseline.CategoriesList[i]
		for j, set := range cat.Settings {
			if set.NeedsRestart {
				if j >= len(baselineCat.Settings) {
					continue
				}
				baseline := baselineCat.Settings[j]
				if !settingsEqual(set, baseline) {
					return true
				}
			}
		}
	}
	return false
}

// shortcutHint renders "[key] label", or nothing when the binding is disabled.
func shortcutHint(binding key.Binding, label string) string {
	if !binding.Enabled() {
		return ""
	}
	return "[" + binding.Help().Key + "] " + label
}

// shortcutLabel renders label with its shortcut, keeping the label when the
// binding is disabled.
func shortcutLabel(binding key.Binding, label string) string {
	if !binding.Enabled() {
		return label
	}
	return shortcutHint(binding, label)
}
