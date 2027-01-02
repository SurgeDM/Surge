package tui

import (
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/SurgeDM/Surge/internal/tui/colors"
	"github.com/SurgeDM/Surge/internal/tui/components"
)

// renderLogBox returns the full Activity Log box with borders and title.
func (m *RootModel) renderLogBox(width, height int) string {
	if width < 1 || height < 1 {
		return ""
	}

	var innerContent string
	if len(m.logEntries) == 0 {
		innerContent = renderEmptyMessage(width-components.BorderFrameWidth, height-components.BorderFrameHeight, "Activity log is empty")
	} else {
		innerContent = m.logViewport.View()
	}

	title := " Activity Log "
	if m.keys.Dashboard.Log.Enabled() {
		title += "[" + m.keys.Dashboard.Log.Help().Key + "] "
	}
	var hint string
	logBorderColor := colors.Gray()
	if m.logFocused {
		logBorderColor = colors.Pink()
		if len(m.logEntries) > 0 && m.keys.Dashboard.LogOpen.Enabled() {
			hint = PaneTitleStyle.Render(" " + m.keys.Dashboard.LogOpen.Help().Key + ": view ")
		}
	}

	return renderBtopBox(PaneTitleStyle.Render(title), hint, innerContent, width, height, logBorderColor)
}

func (m RootModel) updateActivityLog(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	keys := m.keys.Dashboard
	switch {
	case key.Matches(msg, keys.LogClose):
		m.logFocused = false
	case len(m.logEntries) == 0:
		return m, nil
	case key.Matches(msg, keys.LogDown):
		m.logCursor = min(m.logCursor+1, len(m.logEntries)-1)
	case key.Matches(msg, keys.LogUp):
		m.logCursor = max(m.logCursor-1, 0)
	case key.Matches(msg, keys.LogTop):
		m.logCursor = 0
	case key.Matches(msg, keys.LogBottom):
		m.logCursor = len(m.logEntries) - 1
	case key.Matches(msg, keys.LogOpen):
		m.logMessage = m.logEntries[m.logCursor]
		m.logMessageViewport = viewport.New()
		m.resizeLogMessage()
		m.state = LogMessageState
		return m, nil
	}
	m.refreshLogViewportContent()
	return m, nil
}

func (m *RootModel) resizeLogMessage() {
	width, height := GetDynamicModalDimensions(m.width, m.height, 30, 5, 96, 18)
	width = max(1, width-components.BorderFrameWidth)
	wrapped := ansi.Hardwrap(m.logMessage, width, true)
	m.logMessageViewport.SetWidth(width)
	m.logMessageViewport.SetHeight(min(max(1, height-components.BorderFrameHeight), strings.Count(wrapped, "\n")+1))
	m.logMessageViewport.SetContent(wrapped)
}

func (m RootModel) updateLogMessage(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, m.keys.Dashboard.LogMessageClose) {
		m.state = DashboardState
		m.logMessage = ""
		m.logMessageViewport = viewport.Model{}
		return m, nil
	}
	var cmd tea.Cmd
	m.logMessageViewport, cmd = m.logMessageViewport.Update(msg)
	return m, cmd
}

func (m *RootModel) renderLogMessage() string {
	var hints []string
	if m.logMessageViewport.TotalLineCount() > m.logMessageViewport.Height() {
		hints = append(hints, "\u2191/\u2193: scroll")
	}
	if m.keys.Dashboard.LogMessageClose.Enabled() {
		hints = append(hints, m.keys.Dashboard.LogMessageClose.Help().Key+": close")
	}
	hint := ""
	if len(hints) > 0 {
		hint = PaneTitleStyle.Render(" " + strings.Join(hints, " \u00b7 ") + " ")
	}
	return renderBtopBox(
		PaneTitleStyle.Render(" Activity Message "),
		hint,
		m.logMessageViewport.View(),
		m.logMessageViewport.Width()+components.BorderFrameWidth,
		m.logMessageViewport.Height()+components.BorderFrameHeight,
		colors.Pink(),
	)
}
