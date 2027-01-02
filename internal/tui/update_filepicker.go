package tui

import (
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/utils"
)

func (m *RootModel) handleBatchFileSelection(path string) (tea.Model, tea.Cmd) {
	urls, err := utils.ReadURLsFromFile(path)
	if err != nil {
		m.addStyledLogEntry(logError, "\u2717 Failed to read batch file: "+err.Error())
		m.resetFilepickerToDirMode()
		m.state = DashboardState
		return m, nil
	}
	m.pendingBatchURLs = urls
	m.inputs[2].SetValue(m.defaultDownloadPath())
	m.batchFilePath = path
	m.resetFilepickerToDirMode()
	m.state = BatchConfirmState
	return m, nil
}

func (m RootModel) updateFilePicker(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, m.keys.FilePicker.Cancel) {
		switch m.filepickerOrigin {
		case FilePickerOriginTheme:
			m.Settings.General.ThemePath.Value = m.filepickerOriginalPath
			m.filepickerOrigin = FilePickerOriginNone
			m.state = SettingsState
			m.resetFilepickerToDirMode()
			return m, nil
		case FilePickerOriginCategory:
			m.filepickerOrigin = FilePickerOriginNone
			m.state = SettingsState
			m.resetFilepickerToDirMode()
			return m, nil
		case FilePickerOriginSettings:
			m.Settings.General.DefaultDownloadDir.Value = m.filepickerOriginalPath
			m.filepickerOrigin = FilePickerOriginNone
			m.state = SettingsState
			m.resetFilepickerToDirMode()
			return m, nil
		case FilePickerOriginExtension:
			m.inputs[2].SetValue(m.filepickerOriginalPath)
			m.focusInput(2)
			m.filepickerOrigin = FilePickerOriginNone
			m.state = ExtensionConfirmationState
			return m, nil

		default:
			m.inputs[2].SetValue(m.filepickerOriginalPath)
			m.focusInput(2)
			m.filepickerOrigin = FilePickerOriginNone
			m.state = InputState
			return m, nil
		}
	}

	// H key to jump to default download directory
	if key.Matches(msg, m.keys.FilePicker.GotoHome) {
		cmd := m.handleFilePickerGotoHome()
		return m, cmd
	}

	// '.' to select current directory - only in directory-picking modes.
	// Skip for FilePickerOriginTheme which is file-only.
	if m.filepickerOrigin != FilePickerOriginTheme && key.Matches(msg, m.keys.FilePicker.UseDir) {
		return m.handleFilePickerSelection(m.filepicker.CurrentDirectory)
	}

	m, cmd := m.updateFilePickerKeys(msg)
	if didSelect, path := m.filepicker.DidSelectFile(msg); didSelect {
		return m.handleFilePickerSelection(path)
	}
	return m, cmd
}

func (m RootModel) updateBatchFilePicker(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, m.keys.FilePicker.Cancel) {
		m.resetFilepickerToDirMode()
		m.state = DashboardState
		return m, nil
	}
	if key.Matches(msg, m.keys.FilePicker.GotoHome) {
		cmd := m.handleFilePickerGotoHome()
		return m, cmd
	}

	m, cmd := m.updateFilePickerKeys(msg)
	if didSelect, path := m.filepicker.DidSelectFile(msg); didSelect {
		return m.handleBatchFileSelection(path)
	}
	return m, cmd
}

func (m RootModel) updateFilePickerKeys(msg tea.KeyPressMsg) (RootModel, tea.Cmd) {
	keys := m.keys.FilePicker
	m.filepicker.KeyMap.Back = keys.Back
	selectKeys := append([]string(nil), keys.Open.Keys()...)
	if m.filepicker.FileAllowed {
		selectKeys = append(selectKeys, keys.SelectFile.Keys()...)
	}
	m.filepicker.KeyMap.Select = key.NewBinding(key.WithKeys(selectKeys...))
	m.filepicker.KeyMap.Open = key.NewBinding(key.WithKeys(append(selectKeys, keys.Forward.Keys()...)...))

	// Explicit actions take priority over the configurable jump ranges and the
	// picker's built-in navigation, which it would otherwise check first.
	if key.Matches(msg, m.filepicker.KeyMap.Back, m.filepicker.KeyMap.Open) {
		keyMap := m.filepicker.KeyMap
		m.filepicker.KeyMap = filepicker.KeyMap{Back: keyMap.Back, Open: keyMap.Open, Select: keyMap.Select}
		var cmd tea.Cmd
		m.filepicker, cmd = m.filepicker.Update(msg)
		m.filepicker.KeyMap = keyMap
		return m, cmd
	}
	if matchesFilePickerJump(msg, keys.Jump) {
		if jumped, ok := m.handleFilepickerJump(strings.ToLower(msg.Text)); ok {
			return jumped, nil
		}
	}
	var cmd tea.Cmd
	m.filepicker, cmd = m.filepicker.Update(msg)
	return m, cmd
}

func matchesFilePickerJump(msg tea.KeyPressMsg, binding key.Binding) bool {
	// Lock keys are reported as modifiers by some terminals.
	const ignored = tea.ModShift | tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock
	if !binding.Enabled() || len([]rune(msg.Text)) != 1 || msg.Mod&^ignored != 0 {
		return false
	}
	for _, candidate := range binding.Keys() {
		// The designated ranges match the typed character, including its case.
		switch candidate {
		case "a-z", "A-Z", "0-9":
			if len(msg.Text) == 1 && msg.Text[0] >= candidate[0] && msg.Text[0] <= candidate[2] {
				return true
			}
		default:
			if msg.String() == candidate {
				return true
			}
		}
	}
	return false
}

func (m RootModel) handleFilepickerJump(char string) (RootModel, bool) {
	if m.filepicker.HighlightedPath() == "" {
		return m, false
	}

	originalModel := m.filepicker
	m.filepicker, _ = m.filepicker.Update(tea.KeyPressMsg{Code: tea.KeyDown})

	var lastPath string
	found := false
	for {
		path := m.filepicker.HighlightedPath()
		if path == "" || path == lastPath {
			break
		}
		lastPath = path
		base := filepath.Base(path)
		if strings.HasPrefix(strings.ToLower(base), char) {
			found = true
			break
		}
		m.filepicker, _ = m.filepicker.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}

	if !found {
		m.filepicker = originalModel
		m.filepicker, _ = m.filepicker.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})

		lastPath = ""
		for {
			path := m.filepicker.HighlightedPath()
			if path == "" || path == lastPath {
				break
			}
			lastPath = path
			base := filepath.Base(path)
			if strings.HasPrefix(strings.ToLower(base), char) {
				found = true
				break
			}
			if path == originalModel.HighlightedPath() {
				break
			}
			m.filepicker, _ = m.filepicker.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		}

		if !found {
			m.filepicker = originalModel
			return m, false
		}
	}
	return m, true
}
