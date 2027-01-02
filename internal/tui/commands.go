package tui

import (
	"context"
	"runtime"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/selfupdate"
	"github.com/SurgeDM/Surge/internal/version"
)

// checkForUpdateCmd performs an async update check
func checkForUpdateCmd(currentVersion string) tea.Cmd {
	return func() tea.Msg {
		info, _ := version.CheckForUpdate(currentVersion)
		return UpdateCheckResultMsg{Info: info}
	}
}

func selfUpdateCmd(currentVersion string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		opts := selfupdate.Options{CurrentVersion: currentVersion}
		if runtime.GOOS == "windows" {
			path, err := selfupdate.PrepareWindowsSetup(ctx, opts)
			return selfUpdateResultMsg{setupPath: path, err: err}
		}
		info, err := selfupdate.Update(ctx, opts)
		return selfUpdateResultMsg{Info: info, err: err}
	}
}

func shutdownCmd(service interface{ Shutdown() error }) tea.Cmd {
	return func() tea.Msg {
		if service == nil {
			return shutdownCompleteMsg{}
		}
		return shutdownCompleteMsg{err: service.Shutdown()}
	}
}
