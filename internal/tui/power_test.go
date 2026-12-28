package tui

import (
	"context"
	"errors"
	"testing"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/power"
	"github.com/SurgeDM/Surge/internal/types"
)

type fakePowerController struct {
	shutdowns   int
	inhibits    int
	releases    int
	shutdownErr error
}

func (f *fakePowerController) Shutdown(context.Context) error {
	f.shutdowns++
	return f.shutdownErr
}

func (f *fakePowerController) AcquireInhibitor(string) (power.ReleaseFunc, error) {
	f.inhibits++
	return func() error {
		f.releases++
		return nil
	}, nil
}

func newAutoShutdownTestModel(power *fakePowerController, downloads ...*DownloadModel) RootModel {
	settings := config.DefaultSettings()
	settings.General.AutoShutdownAfterDownloads.Value = true
	return RootModel{
		Settings:        settings,
		downloads:       downloads,
		list:            NewDownloadList(80, 20),
		logViewport:     viewport.New(viewport.WithWidth(40), viewport.WithHeight(5)),
		powerController: power,
	}
}

func TestAutoShutdown_TriggersWhenLastDownloadCompletes(t *testing.T) {
	power := &fakePowerController{}
	dm := NewDownloadModel("id-1", "https://example.com/file.bin", "file.bin", 100)
	dm.started = true
	m := newAutoShutdownTestModel(power, dm)

	m.applyAutoShutdownSettingChange()
	if !m.autoShutdownArmed {
		t.Fatal("expected auto-shutdown to arm when pending download exists")
	}
	if power.inhibits != 1 {
		t.Fatalf("inhibits = %d, want 1", power.inhibits)
	}

	updated, cmd := m.Update(types.DownloadEvent{
		Type:       types.EventComplete,
		DownloadID: "id-1",
		Filename:   "file.bin",
		Total:      100,
	})
	m2 := updated.(RootModel)
	if !m2.autoShutdownTriggered {
		t.Fatal("expected auto-shutdown to be marked triggered")
	}
	if power.releases != 1 {
		t.Fatalf("releases = %d, want 1", power.releases)
	}
	if cmd == nil {
		t.Fatal("expected shutdown command")
	}
	executeCmds(cmd)
	if power.shutdowns != 1 {
		t.Fatalf("shutdowns = %d, want 1", power.shutdowns)
	}

	updated, cmd = m2.Update(types.DownloadEvent{
		Type:       types.EventComplete,
		DownloadID: "id-1",
		Filename:   "file.bin",
		Total:      100,
	})
	_ = updated
	executeCmds(cmd)
	if power.shutdowns != 1 {
		t.Fatalf("shutdowns after duplicate event = %d, want 1", power.shutdowns)
	}
}

func TestAutoShutdown_PausedDownloadBlocksShutdown(t *testing.T) {
	power := &fakePowerController{}
	active := NewDownloadModel("id-active", "https://example.com/active.bin", "active.bin", 100)
	active.started = true
	paused := NewDownloadModel("id-paused", "https://example.com/paused.bin", "paused.bin", 100)
	paused.paused = true
	m := newAutoShutdownTestModel(power, active, paused)
	m.applyAutoShutdownSettingChange()

	updated, cmd := m.Update(types.DownloadEvent{
		Type:       types.EventComplete,
		DownloadID: "id-active",
		Filename:   "active.bin",
		Total:      100,
	})
	m2 := updated.(RootModel)

	if m2.autoShutdownTriggered {
		t.Fatal("expected paused download to block shutdown")
	}
	executeCmds(cmd)
	if power.shutdowns != 0 {
		t.Fatalf("shutdowns = %d, want 0", power.shutdowns)
	}
}

func TestAutoShutdown_DisablingSettingReleasesInhibitor(t *testing.T) {
	power := &fakePowerController{}
	dm := NewDownloadModel("id-1", "https://example.com/file.bin", "file.bin", 100)
	m := newAutoShutdownTestModel(power, dm)
	m.applyAutoShutdownSettingChange()

	if power.inhibits != 1 {
		t.Fatalf("inhibits = %d, want 1", power.inhibits)
	}

	if err := m.setSettingValue("General", "auto_shutdown_after_downloads", "false"); err != nil {
		t.Fatalf("setSettingValue failed: %v", err)
	}
	if m.autoShutdownArmed {
		t.Fatal("expected auto-shutdown to disarm")
	}
	if power.releases != 1 {
		t.Fatalf("releases = %d, want 1", power.releases)
	}
	if config.Resolve[bool](m.Settings.General.AutoShutdownAfterDownloads) {
		t.Fatal("expected setting to be false")
	}
}

func TestAutoShutdown_DeleteLastPendingDownloadReconciles(t *testing.T) {
	power := &fakePowerController{}
	dm := NewDownloadModel("id-1", "https://example.com/file.bin", "file.bin", 100)
	m := newAutoShutdownTestModel(power, dm)
	m.Service = &mockService{}
	m.keys = config.DefaultKeyMap()
	m.applyAutoShutdownSettingChange()
	m.UpdateListItems()
	m.list.Select(0)

	updated, _ := m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m2 := updated.(RootModel)

	if m2.state != RemoveConfirmState {
		t.Fatalf("expected remove confirmation state, got %v", m2.state)
	}
	if len(m2.downloads) != 1 {
		t.Fatalf("expected download to remain before confirmation, got %d", len(m2.downloads))
	}

	updated, cmd := m2.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m2 = updated.(RootModel)
	if len(m2.downloads) != 1 || m2.autoShutdownTriggered || cmd == nil {
		t.Fatal("shutdown advanced before delete settled")
	}
	updated, cmd = m2.Update(cmd())
	m2 = updated.(RootModel)
	if len(m2.downloads) != 0 {
		t.Fatalf("expected delete to remove download, got %d", len(m2.downloads))
	}
	if !m2.autoShutdownTriggered {
		t.Fatal("expected delete of last pending download to trigger auto-shutdown")
	}
	executeCmds(cmd)
	if power.shutdowns != 1 {
		t.Fatalf("shutdowns = %d, want 1", power.shutdowns)
	}
}

func TestAutoShutdown_ShutdownFailureSchedulesRetryWithBackoff(t *testing.T) {
	errShutdown := errors.New("shutdown failed")
	power := &fakePowerController{shutdownErr: errShutdown}
	m := newAutoShutdownTestModel(power)
	m.autoShutdownArmed = true
	m.autoShutdownTriggered = true

	updated, cmd := m.Update(autoShutdownResultMsg{err: errShutdown})
	m2 := updated.(RootModel)

	if m2.autoShutdownTriggered {
		t.Fatal("expected failed shutdown to clear triggered latch")
	}
	if !m2.autoShutdownRetrying {
		t.Fatal("expected failed shutdown to schedule retry")
	}
	if !m2.autoShutdownArmed {
		t.Fatal("expected failed shutdown to keep auto-shutdown armed")
	}
	if power.inhibits != 1 {
		t.Fatalf("inhibits during retry backoff = %d, want 1", power.inhibits)
	}
	if m2.powerInhibitorRelease == nil {
		t.Fatal("expected failed shutdown to hold power inhibitor during retry backoff")
	}
	if cmd == nil {
		t.Fatal("expected retry timer command")
	}
}

func TestAutoShutdown_ShutdownFailureDoesNotRetryBeforeScheduledMessage(t *testing.T) {
	errShutdown := errors.New("shutdown failed")
	power := &fakePowerController{shutdownErr: errShutdown}
	m := newAutoShutdownTestModel(power)
	m.autoShutdownArmed = true
	m.autoShutdownTriggered = true

	updated, _ := m.Update(autoShutdownResultMsg{err: errShutdown})
	m2 := updated.(RootModel)

	updated, cmd := m2.Update(types.DownloadEvent{
		Type:       types.EventComplete,
		DownloadID: "already-done",
		Filename:   "done.bin",
		Total:      1,
	})
	m3 := updated.(RootModel)
	executeCmds(cmd)

	if !m3.autoShutdownRetrying {
		t.Fatal("expected retry to remain scheduled")
	}
	if power.shutdowns != 0 {
		t.Fatalf("shutdowns before retry message = %d, want 0", power.shutdowns)
	}

	power.shutdownErr = nil
	updated, cmd = m3.Update(autoShutdownRetryMsg{})
	m4 := updated.(RootModel)
	if !m4.autoShutdownTriggered {
		t.Fatal("expected retry message to trigger shutdown")
	}
	executeCmds(cmd)
	if power.shutdowns != 1 {
		t.Fatalf("shutdowns after retry message = %d, want 1", power.shutdowns)
	}
}

func TestAutoShutdownWaitsForPostDownloadWork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*DownloadModel)
		end   types.DownloadEvent
	}{
		{"finalizing", func(d *DownloadModel) { d.phase = "finalizing" }, types.DownloadEvent{Type: types.EventComplete}},
		{"moving", func(d *DownloadModel) { d.moving = true }, types.DownloadEvent{Type: types.EventSystem, Moving: new(bool)}},
		{"processing", func(d *DownloadModel) { d.processing = true }, types.DownloadEvent{Type: types.EventSystem, Processing: new(bool), HookError: "command failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			power := &fakePowerController{}
			d := NewDownloadModel("job", "", "file.bin", 100)
			d.done = true
			tc.setup(d)
			m := newAutoShutdownTestModel(power, d)
			m.applyAutoShutdownSettingChange()
			updated, cmd := m.refreshAutoShutdown()
			if !updated.autoShutdownArmed || updated.autoShutdownTriggered || cmd != nil {
				t.Fatal("shutdown should be armed but waiting for post-download work")
			}
			tc.end.DownloadID = d.ID
			next, cmd := updated.Update(tc.end)
			if !next.(RootModel).autoShutdownTriggered {
				t.Fatal("shutdown should trigger once post-download work settles")
			}
			executeCmds(cmd)
			if power.shutdowns != 1 {
				t.Fatalf("shutdown calls = %d, want 1", power.shutdowns)
			}
		})
	}
}
