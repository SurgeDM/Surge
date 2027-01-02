package tui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/utils"
)

type extensionTokenFlashFadeMsg struct{}

func (m RootModel) updateSettings(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if !m.SettingsIsEditing && (m.settingsSearchActive || key.Matches(msg, m.keys.Dashboard.Search)) {
		model, cmd := m.updateSettingsSearch(msg)
		next := model.(RootModel)
		next.SettingsSelectedRow = 0
		next.SettingsFocusedPane = 1
		next.normalizeSettingsSelection()
		return next, cmd
	}
	if m.SettingsBaseline == nil {
		m.snapshotSettings()
	}
	m.normalizeSettingsSelection()

	categories := config.CategoryOrder()
	categoryCount := len(categories)
	if categoryCount == 0 {
		return m, nil
	}

	if m.SettingsReadOnly && (m.SettingsIsEditing || key.Matches(msg, m.keys.Settings.Edit, m.keys.Settings.Reset, m.keys.Settings.ResetAll, m.keys.Settings.DeleteCategory, m.keys.Settings.Browse)) {
		m.settingsError = "This daemon does not support editing settings"
		return m, nil
	}

	// Handle editing mode first
	if m.SettingsIsEditing {
		typ := m.getCurrentSettingType()
		if typ == config.TypeCustomCategory || typ == config.TypeCustomCategoryAdd {
			if key.Matches(msg, m.keys.SettingsEditor.Cancel) {
				m.SettingsIsEditing = false
				m.catMgrInputs[m.catMgrEditField].Blur()
				return m, nil
			}
			if key.Matches(msg, m.keys.SettingsEditor.Confirm) {
				// Validate and save
				cat := config.Category{
					Name:                strings.TrimSpace(m.catMgrInputs[0].Value()),
					Description:         strings.TrimSpace(m.catMgrInputs[1].Value()),
					Pattern:             strings.TrimSpace(m.catMgrInputs[2].Value()),
					Path:                strings.TrimSpace(m.catMgrInputs[3].Value()),
					PostDownloadCommand: strings.TrimSpace(m.catMgrInputs[4].Value()),
				}
				if err := cat.Validate(); err != nil {
					m.settingsError = err.Error()
					return m, nil
				}

				if m.catMgrIsNew {
					m.Settings.Categories.Categories = append(m.Settings.Categories.Categories, cat)
					m.SettingsSelectedRow = m.getSettingsCount() - 2 // Select newly added category
				} else {
					settingKey := m.getCurrentSettingKey()
					idx, _ := strconv.Atoi(strings.TrimPrefix(settingKey, "category_"))
					if idx >= 0 && idx < len(m.Settings.Categories.Categories) {
						m.Settings.Categories.Categories[idx] = cat
					} else {
						return m, nil
					}
				}

				m.SettingsIsEditing = false
				m.settingsError = ""
				m.catMgrInputs[m.catMgrEditField].Blur()
				return m, nil
			}

			// Navigation between fields

			if m.catMgrEditField == 3 && key.Matches(msg, m.keys.Settings.Browse) {
				if m.IsRemote {
					m.settingsError = "Enter the category path on the server"
					return m, nil
				}
				originalPath := strings.TrimSpace(m.catMgrInputs[3].Value())
				browseDir := originalPath
				if browseDir == "" {
					browseDir = m.PWD
				}
				return m, m.openDirectoryPicker(FilePickerOriginCategory, originalPath, browseDir, false, true)
			}

			if key.Matches(msg, m.keys.SettingsEditor.NextField) {
				m.catMgrInputs[m.catMgrEditField].Blur()
				m.catMgrEditField = (m.catMgrEditField + 1) % len(m.catMgrInputs)
				m.catMgrInputs[m.catMgrEditField].Focus()
				return m, nil
			}
			if key.Matches(msg, m.keys.SettingsEditor.PrevField) {
				m.catMgrInputs[m.catMgrEditField].Blur()
				m.catMgrEditField = (m.catMgrEditField - 1 + len(m.catMgrInputs)) % len(m.catMgrInputs)
				m.catMgrInputs[m.catMgrEditField].Focus()
				return m, nil
			}

			// Pass to active input
			var cmd tea.Cmd
			m.catMgrInputs[m.catMgrEditField], cmd = m.catMgrInputs[m.catMgrEditField].Update(msg)
			if m.settingsError != "" {
				m.settingsError = ""
			}
			return m, cmd
		}

		if key.Matches(msg, m.keys.SettingsEditor.Cancel) {
			// Cancel editing
			m.SettingsIsEditing = false
			m.SettingsInput.Blur()
			return m, nil
		}
		if key.Matches(msg, m.keys.SettingsEditor.Confirm) {
			currentCategory := m.currentSettingsCategory()
			settingKey := m.getCurrentSettingKey()
			val := m.SettingsInput.Value()

			if err := m.setSettingValue(currentCategory, settingKey, val); err != nil {
				m.settingsError = err.Error()
				utils.Debug("Settings Validation Error: %s = %s (%v)", settingKey, val, err)
				return m, nil
			}

			m.SettingsIsEditing = false
			m.settingsError = ""
			m.SettingsInput.Blur()
			return m, nil
		}

		// Pass to text input
		var cmd tea.Cmd
		m.SettingsInput, cmd = m.SettingsInput.Update(msg)
		// Clear error when typing
		if m.settingsError != "" {
			m.settingsError = ""
		}
		return m, cmd
	}

	// Not editing - handle navigation
	if m.getCurrentSettingKey() == "category_enabled" && m.SettingsFocusedPane == 1 {
		switch {
		case key.Matches(msg, m.keys.Settings.ScrollDetailsDown):
			m.settingsDetailScroll++
			return m, nil
		case key.Matches(msg, m.keys.Settings.ScrollDetailsUp):
			m.settingsDetailScroll--
			return m, nil
		}
	}
	if key.Matches(msg, m.keys.Settings.Up, m.keys.Settings.Down, m.keys.Settings.NextTab, m.keys.Settings.PrevTab, m.keys.Settings.Close) {
		m.settingsDetailScroll = 0
	}
	if key.Matches(msg, m.keys.Settings.Close) {
		requiresRestart := m.checkRestartRequirement()
		// Save settings and exit
		if err := m.persistSettings(); err != nil {
			m.settingsError = "Failed to save settings: " + err.Error()
			return m, nil
		}
		m.clearSettingsSearch()
		if requiresRestart && m.IsRemote {
			m.addLogEntry("Settings saved. Restart Surge on the server to apply restart-required changes.")
		} else if requiresRestart {
			m.state = RestartConfirmState
			m.quitConfirmFocused = 0
			return m, nil
		}
		m.state = DashboardState
		m.SettingsBaseline = nil
		return m, nil
	}
	if key.Matches(msg, m.keys.Settings.ReportBug) {
		// Save settings and exit before going to bug report
		if err := m.persistSettings(); err != nil {
			m.settingsError = "Failed to save settings: " + err.Error()
			return m, nil
		}
		m.SettingsBaseline = nil
		m.clearSettingsSearch()

		m.quitConfirmFocused = 0
		m.bugReportIncludeSystemInfo = true
		m.bugReportIncludeLatestLog = true
		m.state = BugReportTargetState
		return m, nil
	}
	if key.Matches(msg, m.keys.Settings.ResetAll) {
		return m.requestSettingsConfirmation(settingsResetAll), nil
	}
	tabBindings := []key.Binding{
		m.keys.Settings.Tab1,
		m.keys.Settings.Tab2,
		m.keys.Settings.Tab3,
		m.keys.Settings.Tab4,
		m.keys.Settings.Tab5,
		m.keys.Settings.Tab6,
		m.keys.Settings.Tab7,
	}
	for i, binding := range tabBindings {
		if key.Matches(msg, binding) {
			if categoryCount > i {
				m.SettingsActiveTab = i
				m.settingsError = ""
			}
			m.SettingsSelectedRow = 0
			return m, nil
		}
	}

	// Category rows have their own controls. Numbered tab shortcuts remain
	// available while left/right (and their configured aliases) are inactive.
	if m.categoryListFocused() && key.Matches(msg, m.keys.Settings.NextTab, m.keys.Settings.PrevTab) {
		return m, nil
	}
	// Tab Navigation (NextTab/PrevTab)
	if key.Matches(msg, m.keys.Settings.NextTab) {
		m.SettingsActiveTab = (m.SettingsActiveTab + 1) % categoryCount
		m.SettingsSelectedRow = 0
		m.settingsError = ""
		return m, nil
	}
	if key.Matches(msg, m.keys.Settings.PrevTab) {
		m.SettingsActiveTab = (m.SettingsActiveTab - 1 + categoryCount) % categoryCount
		m.SettingsSelectedRow = 0
		m.settingsError = ""
		return m, nil
	}

	// Category order determines matching priority; move the selected rule with it.
	if m.SettingsFocusedPane == 1 && m.settingsSearchQuery == "" && m.getCurrentSettingType() == config.TypeCustomCategory && key.Matches(msg, m.keys.Settings.MoveCategoryUp, m.keys.Settings.MoveCategoryDown) {
		if m.SettingsReadOnly {
			m.settingsError = "This daemon does not support editing settings"
			return m, nil
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(m.getCurrentSettingKey(), "category_"))
		delta := 1
		if key.Matches(msg, m.keys.Settings.MoveCategoryUp) {
			delta = -1
		}
		next := idx + delta
		cats := m.Settings.Categories.Categories
		if err == nil && idx >= 0 && idx < len(cats) && next >= 0 && next < len(cats) {
			cats[idx], cats[next] = cats[next], cats[idx]
			m.SettingsSelectedRow += delta
			m.settingsError = ""
		}
		return m, nil
	}

	// Up/Down navigation & pane switching between tabs and lists
	if m.SettingsFocusedPane == 0 { // Tabs focused
		if key.Matches(msg, m.keys.Settings.Down) {
			m.SettingsFocusedPane = 1 // Focus settings list
			m.SettingsSelectedRow = 0
			m.settingsError = ""
			return m, nil
		}
	} else { // List focused
		if key.Matches(msg, m.keys.Settings.Up) {
			if m.SettingsSelectedRow > 0 {
				m.SettingsSelectedRow--
				m.settingsError = ""
			} else {
				m.SettingsSelectedRow = m.getSettingsCount() - 1
				m.settingsError = ""
			}
			return m, nil
		}
		if key.Matches(msg, m.keys.Settings.Down) {
			maxRow := m.getSettingsCount() - 1
			if m.SettingsSelectedRow < maxRow {
				m.SettingsSelectedRow++
				m.settingsError = ""
			} else {
				m.SettingsSelectedRow = 0
				m.settingsError = ""
			}
			return m, nil
		}
	}

	// Open file browser for default_download_dir or theme_path
	if key.Matches(msg, m.keys.Settings.Browse) {
		if m.IsRemote {
			m.settingsError = "Enter the directory path on the server; browsing uses the local filesystem"
			return m, nil
		}
		if m.SettingsFocusedPane == 0 {
			return m, nil // Can't browse when tabs are focused
		}
		settingKey := m.getCurrentSettingKey()
		switch settingKey {
		case "default_download_dir":
			originalPath := config.Resolve[string](m.Settings.General.DefaultDownloadDir)
			browseDir := originalPath
			if browseDir == "" {
				browseDir = m.PWD
			}
			return m, m.openDirectoryPicker(FilePickerOriginSettings, originalPath, browseDir, false, true)
		case "theme_path":
			originalPath := config.Resolve[string](m.Settings.General.ThemePath)
			browseDir := originalPath
			if browseDir != "" {
				if info, err := os.Stat(browseDir); err == nil && !info.IsDir() {
					browseDir = filepath.Dir(browseDir)
				}
			}
			if browseDir == "" {
				browseDir = config.GetThemesDir()
			}
			if browseDir == "" {
				browseDir = m.PWD
			}
			cmd := m.openDirectoryPicker(FilePickerOriginTheme, originalPath, browseDir, true, false)
			m.filepicker.AllowedTypes = []string{".toml"}
			return m, cmd
		}
		return m, nil
	}

	// Edit / Toggle
	if key.Matches(msg, m.keys.Settings.Edit) {
		if m.SettingsFocusedPane == 0 {
			m.SettingsFocusedPane = 1
			m.SettingsSelectedRow = 0
			m.settingsError = ""
			return m, nil
		}

		settingKey := m.getCurrentSettingKey()
		if settingKey == "" {
			return m, nil
		}
		// Prevent editing ignored settings
		if settingKey == "max_global_connections" {
			return m, nil
		}

		// Special handling for Theme cycling
		if settingKey == "theme" {
			newTheme := (config.Resolve[int](m.Settings.General.Theme) + 1) % 3
			m.Settings.General.Theme.Value = newTheme
			m.ApplyTheme(newTheme, config.Resolve[string](m.Settings.General.ThemePath))
			return m, nil
		}

		// Toggle bool or enter edit mode for other types
		typ := m.getCurrentSettingType()

		// Special actions for custom types
		if typ == "auth_token" {
			token := GetAuthToken()
			if token != "" {
				if err := writeClipboard(token); err != nil {
					m.ExtensionTokenCopied = false
					m.settingsError = "Failed to copy token to clipboard"
					return m, nil
				}
				m.settingsError = ""
				m.ExtensionTokenCopied = true
				return m, tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
					return extensionTokenFlashFadeMsg{}
				})
			}
			return m, nil
		}

		if typ == "link" {
			currentCategory := m.currentSettingsCategory()
			values := m.getSettingsValues(currentCategory)
			if url, ok := values[settingKey].(string); ok && url != "" {
				_ = utils.OpenBrowser(url)
			}
			return m, nil
		}

		currentCategory := m.currentSettingsCategory()
		switch typ {
		case "bool":
			if err := m.setSettingValue(currentCategory, settingKey, ""); err != nil {
				m.settingsError = err.Error()
			}
		case config.TypeCustomCategory, config.TypeCustomCategoryAdd:
			m.SettingsIsEditing = true
			m.catMgrEditField = 0 // start at Name

			if typ == config.TypeCustomCategoryAdd {
				m.catMgrIsNew = true
				m.catMgrInputs[0].SetValue("")
				m.catMgrInputs[1].SetValue("")
				m.catMgrInputs[2].SetValue("")
				m.catMgrInputs[3].SetValue("")
				m.catMgrInputs[4].SetValue("")
			} else {
				m.catMgrIsNew = false
				if strings.HasPrefix(settingKey, "category_") {
					idx, _ := strconv.Atoi(strings.TrimPrefix(settingKey, "category_"))
					if idx >= 0 && idx < len(m.Settings.Categories.Categories) {
						cat := m.Settings.Categories.Categories[idx]
						m.catMgrInputs[0].SetValue(cat.Name)
						m.catMgrInputs[1].SetValue(cat.Description)
						m.catMgrInputs[2].SetValue(cat.Pattern)
						m.catMgrInputs[3].SetValue(cat.Path)
						m.catMgrInputs[4].SetValue(cat.PostDownloadCommand)
					}
				}
			}
			m.catMgrInputs[0].Focus()
		default:
			// Enter edit mode
			m.SettingsIsEditing = true
			// Pre-fill with current value (without units)
			values := m.getSettingsValues(currentCategory)
			unit := config.UnitNone
			if meta := m.getCurrentSettingMeta(); meta != nil {
				unit = meta.Unit
			}
			m.SettingsInput.SetValue(formatSettingValueForEdit(values[settingKey], typ, unit, settingKey, false))
			m.updateSettingsInputWidthForViewport()
			m.SettingsInput.Focus()
		}
		return m, nil
	}

	if m.SettingsFocusedPane == 1 && key.Matches(msg, m.keys.Settings.DeleteCategory) {
		return m.requestSettingsConfirmation(settingsDeleteCategory), nil
	}
	if m.SettingsFocusedPane == 1 && key.Matches(msg, m.keys.Settings.Reset) {
		return m.requestSettingsConfirmation(settingsResetOne), nil
	}

	return m, nil
}
