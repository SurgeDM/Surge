package tui

import (
	"context"
	"path/filepath"

	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/orchestrator"
	"github.com/SurgeDM/Surge/internal/service"
)

func (m RootModel) checkForDuplicateSource(source, filename, dir string) *orchestrator.DuplicateResult {
	if d := m.checkForDuplicate(source); d != nil {
		return d
	}
	if !config.Resolve[bool](m.Settings.General.WarnOnDuplicate) {
		return nil
	}
	for _, d := range m.downloads {
		if matchesDownloadDestination(source, filename, dir, d) {
			return &orchestrator.DuplicateResult{Exists: true, Filename: d.Filename, URL: d.URL}
		}
	}
	return nil
}

func matchesDownloadDestination(source, filename, dir string, d *DownloadModel) bool {
	return (dir == "" || d.Destination == "" || filepath.Clean(dir) == filepath.Dir(d.Destination)) &&
		orchestrator.MatchesDownloadName(source, filename, d.Filename)
}

func (m RootModel) mergeTarget() string {
	if _, ok := m.Service.(service.MirrorService); !ok {
		return ""
	}
	var target string
	for _, d := range m.downloads {
		if d.done || d.pausing || (!d.paused && d.err == nil) || (d.err == nil && d.URL == m.pendingURL) ||
			!matchesDownloadDestination(m.pendingURL, m.pendingFilename, m.pendingPath, d) {
			continue
		}
		if target != "" {
			return ""
		}
		target = d.ID
	}
	return target
}

type mirrorAddedMsg struct{ err error }

func (m RootModel) addMirror(id, source string, headers map[string]string) (tea.Model, tea.Cmd) {
	backend, ok := m.Service.(service.MirrorService)
	if !ok {
		m.addStyledLogEntry(logError, "Adding mirrors is unavailable")
		return m, nil
	}
	m.mirrorBusy = true
	m.mirrorError = ""
	return m, func() tea.Msg {
		return mirrorAddedMsg{backend.AddMirror(context.Background(), id, source, headers, m.state == DuplicateWarningState)}
	}
}
