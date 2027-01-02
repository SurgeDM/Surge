package tui

import (
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

func (m RootModel) updateHelpModal(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.helpSearchActive {
		switch {
		case key.Matches(msg, m.keys.Search.Cancel):
			m.helpSearchActive = false
			m.helpSearchInput.Blur()
			m.helpSearchQuery = ""
			m.helpSearchInput.SetValue("")
			return m, nil
		case key.Matches(msg, m.keys.Search.Apply):
			m.helpSearchActive = false
			m.helpSearchInput.Blur()
			return m, nil
		default:
			var cmd tea.Cmd
			m.helpSearchInput, cmd = m.helpSearchInput.Update(msg)
			m.helpSearchQuery = m.helpSearchInput.Value()
			return m, cmd
		}
	}
	if key.Matches(msg, m.keys.Dashboard.Search) {
		m.helpSearchActive = true
		m.helpSearchInput.Prompt = ""
		m.helpSearchInput.Placeholder = "Type to search..."
		m.helpSearchInput.SetWidth(30)
		return m, m.helpSearchInput.Focus()
	}
	if key.Matches(msg, m.keys.Dashboard.HelpClose, m.keys.Dashboard.ToggleHelp) {
		m.state = DashboardState
	}
	return m, nil
}

func (m RootModel) helpSearchTitle() string {
	if m.helpSearchActive {
		return " > " + m.helpSearchInput.View() + " " + shortcutHint(m.keys.Search.Cancel, "Exit") + " "
	}
	if m.helpSearchQuery != "" {
		return " > " + m.helpSearchQuery + " " + shortcutHint(m.keys.Dashboard.Search, "Edit") + " "
	}
	return " " + shortcutHint(m.keys.Dashboard.Search, "Search") + " "
}
