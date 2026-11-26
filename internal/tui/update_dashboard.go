package tui

import (
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/clipboard"
	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

func (m RootModel) updateDashboard(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Handle search input FIRST when active (intercepts ALL keys)
	if m.searchActive {
		switch msg.String() {
		case "esc", "Q", "ctrl+c":
			// Cancel search and clear query
			m.searchActive = false
			m.searchInput.Blur()
			m.searchQuery = ""
			m.searchInput.SetValue("")
			m.UpdateListItems()
			return m, nil
		case "enter":
			// Commit search (keep filter applied)
			m.searchActive = false
			m.searchInput.Blur()
			return m, nil
		default:
			// All other keys go to search input
			var cmd tea.Cmd
			m.searchInput, cmd = m.searchInput.Update(msg)
			m.searchQuery = m.searchInput.Value()
			m.UpdateListItems()
			return m, cmd
		}
	}

	if m.logFocused && (msg.String() == "enter" || key.Matches(msg,
		m.keys.Dashboard.LogClose, m.keys.Dashboard.LogUp, m.keys.Dashboard.LogDown,
		m.keys.Dashboard.LogTop, m.keys.Dashboard.LogBottom)) {
		return m.updateActivityLog(msg)
	}

	// Focus search.
	if msg.String() == "/" || key.Matches(msg, m.keys.Dashboard.Search) {
		m.searchActive = true
		m.searchInput.Focus()
		return m, nil
	}

	if d := m.GetSelectedDownload(); d != nil && d.moving && key.Matches(msg,
		m.keys.Dashboard.Delete, m.keys.Dashboard.PurgeFile, m.keys.Dashboard.Pause,
		m.keys.Dashboard.Refresh, m.keys.Dashboard.AssignCategory) {
		m.addStyledLogEntry(logError, types.ErrMoving.Error())
		return m, nil
	}

	// Tab switching
	pinnedGuard := func() bool {
		if m.pinnedTab != -1 {
			m.addStyledLogEntry(logError, "\u25c6 Tab is pinned \u2014 press "+m.keys.Dashboard.PinTab.Help().Key+" to unpin")
			return true
		}
		return false
	}

	switchTab := func(tab int) (tea.Model, tea.Cmd) {
		m.activeTab = tab
		m.ManualTabSwitch = true
		m.UpdateListItems()
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.TabAll) {
		if pinnedGuard() {
			return m, nil
		}
		return switchTab(TabAll)
	}
	if key.Matches(msg, m.keys.Dashboard.TabQueued) {
		if pinnedGuard() {
			return m, nil
		}
		return switchTab(TabQueued)
	}
	if key.Matches(msg, m.keys.Dashboard.TabActive) {
		if pinnedGuard() {
			return m, nil
		}
		return switchTab(TabActive)
	}
	if key.Matches(msg, m.keys.Dashboard.TabDone) {
		if pinnedGuard() {
			return m, nil
		}
		return switchTab(TabDone)
	}
	// Quit
	if key.Matches(msg, m.keys.Dashboard.Quit, m.keys.Dashboard.ForceQuit) {
		m.state = QuitConfirmState
		m.quitConfirmFocused = 0
		return m, nil
	}

	// Add download
	if key.Matches(msg, m.keys.Dashboard.Add) {
		m.state = InputState
		m.hideMirrors = false
		m.focusedInput = 0
		m.inputs[0].Focus()
		// Use default download dir from settings
		defaultDir := config.Resolve[string](m.Settings.General.DefaultDownloadDir)
		if defaultDir == "" {
			defaultDir = "."
		}
		m.inputs[2].SetValue(defaultDir)
		m.inputs[2].Blur()
		m.inputs[3].SetValue("")
		m.inputs[3].Blur()
		m.inputs[1].SetValue("") // Clear mirrors
		m.inputs[1].Blur()
		m.pendingHeaders = nil // clear stale headers

		url := ""
		if config.Resolve[bool](m.Settings.General.ClipboardMonitor) {
			url = clipboard.ReadURL()
		}
		m.inputs[0].SetValue(url)
		return m, nil
	}

	// Add from clipboard
	if key.Matches(msg, m.keys.Dashboard.AddFromClipboard) {
		text, err := clipboard.Read()
		if err == nil && text != "" {
			return m.handleClipboardPaste(text)
		}
		return m, nil
	}

	// Next / Prev Tab
	if key.Matches(msg, m.keys.Dashboard.NextTab) {
		if pinnedGuard() {
			return m, nil
		}
		m.activeTab = (m.activeTab + 1) % dashboardTabCount
		m.ManualTabSwitch = true
		m.UpdateListItems()
		return m, nil
	}
	if key.Matches(msg, m.keys.Dashboard.PrevTab) {
		if pinnedGuard() {
			return m, nil
		}
		m.activeTab = (m.activeTab + dashboardTabCount - 1) % dashboardTabCount
		m.ManualTabSwitch = true
		m.UpdateListItems()
		return m, nil
	}

	// Delete download
	if key.Matches(msg, m.keys.Dashboard.Delete) {
		if d := m.GetSelectedDownload(); d != nil {
			if !d.done || d.err != nil {
				m.removeTargetID = d.ID
				m.quitConfirmFocused = 1 // default focus on "Cancel"
				m.state = RemoveConfirmState
				return m, nil
			}
			return m.deleteDownload(d.ID)
		}
	}

	// Delete download + file from disk (purge)
	if key.Matches(msg, m.keys.Dashboard.PurgeFile) {
		if d := m.GetSelectedDownload(); d != nil {
			if !d.done || d.err != nil {
				m.addStyledLogEntry(logError, "\u2716 Purge is only for successfully completed downloads")
				return m, nil
			}
			if m.Service == nil {
				m.addStyledLogEntry(logError, "\u2716 Service unavailable")
				return m, nil
			}
			m.purgeTargetID = d.ID
			m.quitConfirmFocused = 1 // default focus on "Cancel"
			m.state = PurgeConfirmState
			return m, nil
		}
	}

	// Pause/Resume toggle
	if key.Matches(msg, m.keys.Dashboard.Pause) {
		if d := m.GetSelectedDownload(); d != nil {
			if m.Service == nil {
				m.addStyledLogEntry(logError, "\u2716 Service unavailable")
				return m, nil
			}
			if d.paused || d.err != nil {
				// Resume paused and errored downloads; keep their state on failure.
				if err := m.Service.Resume(d.ID); err != nil {
					m.addStyledLogEntry(logError, "\u2716 Resume failed: "+err.Error())
				} else {
					d.done = false
					d.err = nil
					d.paused = false
					d.pausing = false
					d.resuming = true
					d.started = false
					d.Speed = 0
					d.Connections = 0
					m.UpdateListItems()
					return m, m.spinner.Tick
				}
			} else if !d.done {
				// Pause an active download; completed downloads remain untouched.
				if err := m.Service.Pause(d.ID); err != nil {
					m.addStyledLogEntry(logError, "\u2716 Pause failed: "+err.Error())
				} else {
					d.resuming = false
					d.pausing = true
				}
			}
		}
		m.UpdateListItems()
		return m, nil
	}

	// Open file

	if key.Matches(msg, m.keys.Dashboard.CopyID) {
		if d := m.GetSelectedDownload(); d != nil && d.ID != "" {
			if err := clipboard.Write(d.ID); err != nil {
				m.addStyledLogEntry(logError, "Copy ID failed: "+err.Error())
			} else {
				m.addStyledLogEntry(logComplete, "ID copied")
			}
		}
		return m, nil
	}
	if key.Matches(msg, m.keys.Dashboard.CopyURL) {
		if d := m.GetSelectedDownload(); d != nil && d.URL != "" {
			if err := clipboard.Write(d.URL); err != nil {
				m.addStyledLogEntry(logError, "Copy URL failed: "+err.Error())
			} else {
				m.addStyledLogEntry(logComplete, "URL copied")
			}
		}
		return m, nil
	}
	if key.Matches(msg, m.keys.Dashboard.OpenFile) {
		if d := m.GetSelectedDownload(); d != nil {
			canOpen := d.done || (config.Resolve[bool](m.Settings.Network.SequentialDownload) && !d.paused && d.Downloaded > 0)
			if canOpen && d.Destination != "" {
				filePath := d.Destination
				if !d.done {
					filePath = d.Destination + types.IncompleteSuffix
				}
				_ = openWithSystem(filePath)
			}
		}
		return m, nil
	}

	// Open folder
	if key.Matches(msg, m.keys.Dashboard.OpenFolder) {
		if d := m.GetSelectedDownload(); d != nil {
			if d.Destination != "" {
				filePath := d.Destination
				if !d.done {
					filePath = d.Destination + types.IncompleteSuffix
				}
				_ = utils.OpenContainingFolder(filePath)
			}
		}
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.AddMirror) {
		if d := m.GetSelectedDownload(); d != nil {
			if d.done || d.pausing || (!d.paused && d.err == nil) {
				m.addStyledLogEntry(logError, "Pause the download before adding a mirror")
				return m, nil
			}
			m.mirrorTargetID = d.ID
			m.state = URLUpdateState
			m.urlUpdateInput.SetValue("")
			return m, m.urlUpdateInput.Focus()
		}
	}

	// Refresh URL
	if key.Matches(msg, m.keys.Dashboard.Refresh) {
		if d := m.GetSelectedDownload(); d != nil {
			if m.Service == nil {
				m.addStyledLogEntry(logError, "\u2716 Service unavailable")
				return m, nil
			}
			// Only allow refresh if download is paused or errored
			if d.paused || d.err != nil {
				m.state = URLUpdateState
				m.urlUpdateInput.SetValue(d.URL)
				m.urlUpdateInput.Focus()
			} else {
				m.addStyledLogEntry(logError, "\u2716 Pause download before refreshing URL")
			}
		}
		return m, nil
	}

	// Other keys...
	if key.Matches(msg, m.keys.Dashboard.Log) {
		m.logFocused = !m.logFocused
		m.logCursor = max(0, len(m.logEntries)-1)
		m.refreshLogViewportContent()
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.ToggleHelp) {
		m.state = HelpModalState
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.ReportBug) {
		m.quitConfirmFocused = 0
		m.bugReportIncludeSystemInfo = true
		m.bugReportIncludeLatestLog = true
		m.state = BugReportTargetState
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.Settings) {
		if err := m.refreshSettings(); err != nil {
			m.addLogEntry("Failed to retrieve settings: " + err.Error())
			return m, nil
		}
		m.clearSettingsSearch()
		m.snapshotSettings()
		m.state = SettingsState
		m.SettingsActiveTab = 0
		m.SettingsSelectedRow = 0
		m.SettingsIsEditing = false
		m.SettingsFocusedPane = 1
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.SpeedLimits) {
		if err := m.refreshSettings(); err != nil {
			m.addLogEntry("Failed to retrieve settings: " + err.Error())
			return m, nil
		}
		m.snapshotSettings()
		m.state = SpeedLimitsState
		m.speedLimitsCursor = 0
		m.speedLimitsIsEditing = false
		m.SettingsInput.SetValue("")
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.CategoryFilter) {
		m.categoryPickerAssign = false
		m.categoryPickerTarget = ""
		if !config.Resolve[bool](m.Settings.Categories.CategoryEnabled) || len(m.Settings.Categories.Categories) == 0 {
			m.addStyledLogEntry(logError, "\u2716 Enable categories in Settings first")
			return m, nil
		}
		m.categoryPickerCursor = m.categoryFilterPickerCursor()
		m.state = CategoryPickerState
		return m, nil
	}
	if key.Matches(msg, m.keys.Dashboard.AssignCategory) && m.GetSelectedDownload() != nil {
		d := m.GetSelectedDownload()
		m.categoryPickerAssign = true
		if !config.Resolve[bool](m.Settings.Categories.CategoryEnabled) || len(m.Settings.Categories.Categories) == 0 {
			m.addStyledLogEntry(logError, "\u2716 Enable categories in Settings first")
			return m, nil
		}
		m.categoryPickerTarget = d.ID
		m.categoryPickerCursor = 0
		m.state = CategoryPickerState
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.PinTab) {
		if m.pinnedTab == m.activeTab {
			m.pinnedTab = -1
			m.addStyledLogEntry(logStarted, "\u25c6 Tab Unpinned")
		} else {
			m.pinnedTab = m.activeTab
			var tabName string
			switch m.activeTab {
			case TabAll:
				tabName = "All"
			case TabActive:
				tabName = "Active"
			case TabDone:
				tabName = "Done"
			default:
				tabName = "Queued"
			}
			m.addStyledLogEntry(logStarted, "\u25c6 Tab Pinned: "+tabName)
		}
		return m, nil
	}

	if key.Matches(msg, m.keys.Dashboard.BatchImport) {
		m.state = BatchFilePickerState
		m.filepicker = newFilepicker(m.PWD)
		m.filepicker.FileAllowed = true
		m.filepicker.DirAllowed = false
		return m, m.filepicker.Init()
	}

	if m.logFocused {
		return m, nil
	}

	// Block bare ESC from propagating (only quit via ctrl+q/ctrl+c)
	if msg.String() == "esc" {
		return m, nil
	}

	// Pass messages to the list for navigation/filtering
	var cmd tea.Cmd
	m.list, cmd = m.list.Update(msg)
	return m, cmd
}

func (m RootModel) handleClipboardPaste(text string) (tea.Model, tea.Cmd) {
	url, headers := clipboard.ParseCurl(text)
	if url == "" {
		if strings.HasPrefix(strings.TrimSpace(text), "http") {
			url = strings.TrimSpace(text)
		} else {
			url = clipboard.ReadURL()
		}
		if url == "" {
			return m, nil
		}
		m.pendingHeaders = nil // clear stale headers
		m.state = InputState
		m.hideMirrors = false
		m.focusedInput = 0
		m.inputs[0].Focus()

		defaultDir := config.Resolve[string](m.Settings.General.DefaultDownloadDir)
		if defaultDir == "" {
			defaultDir = "."
		}
		m.inputs[2].SetValue(defaultDir)
		m.inputs[2].Blur()
		m.inputs[3].SetValue("")
		m.inputs[3].Blur()
		m.inputs[1].SetValue("") // Clear mirrors
		m.inputs[1].Blur()
		m.inputs[0].SetValue(url)
		return m, nil
	} else {
		defaultDir := config.Resolve[string](m.Settings.General.DefaultDownloadDir)
		if defaultDir == "" {
			defaultDir = "."
		}

		m.pendingHeaders = headers
		m.state = InputState
		m.hideMirrors = true
		m.focusedInput = 0
		m.inputs[0].Focus()

		m.inputs[2].SetValue(defaultDir)
		m.inputs[2].Blur()
		m.inputs[3].SetValue("")
		m.inputs[3].Blur()
		m.inputs[1].SetValue("") // Clear mirrors
		m.inputs[1].Blur()
		m.inputs[0].SetValue(url)

		return m, nil
	}
}
