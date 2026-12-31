package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
)

type rejectingApprovalModel struct{}

func (rejectingApprovalModel) Init() tea.Cmd { return nil }
func (m rejectingApprovalModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if event, ok := msg.(types.DownloadEvent); ok && event.ApprovalResult != nil {
		select {
		case event.ApprovalResult <- errors.New("download ID already exists"):
		case <-event.ApprovalContext.Done():
		}
	}
	return m, nil
}
func (rejectingApprovalModel) View() tea.View { return tea.NewView("") }

func TestApprovalRejectsDuplicateIDBeforeAcknowledgment(t *testing.T) {
	previous := serverProgram
	serverProgram = tea.NewProgram(rejectingApprovalModel{}, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	program := serverProgram
	done := make(chan struct{})
	go func() { _, _ = program.Run(); close(done) }()
	t.Cleanup(func() { program.Quit(); <-done; serverProgram = previous })
	settings := config.DefaultSettings()
	settings.Extension.ExtensionPrompt.Value = true
	resolved := &resolvedDownloadRequest{request: DownloadRequest{ID: "same"}, settings: settings}
	rec := httptest.NewRecorder()
	service := &publishRecordingHTTPService{httpAPITestService: &httpAPITestService{}}
	if !maybeRequireDownloadApproval(context.Background(), rec, service, resolved) || rec.Code != http.StatusConflict {
		t.Fatalf("expected conflict, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(service.published) != 0 {
		t.Fatal("rejected request was broadcast")
	}
}

type acceptingApprovalModel struct{}

func (acceptingApprovalModel) Init() tea.Cmd { return nil }
func (m acceptingApprovalModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if event, ok := msg.(types.DownloadEvent); ok && event.ApprovalResult != nil {
		select {
		case event.ApprovalResult <- nil:
		case <-event.ApprovalContext.Done():
		}
	}
	return m, nil
}
func (acceptingApprovalModel) View() tea.View { return tea.NewView("") }

func TestApprovalBroadcastsNonActionableNotification(t *testing.T) {
	previous := serverProgram
	program := tea.NewProgram(acceptingApprovalModel{}, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	serverProgram = program
	done := make(chan struct{})
	go func() { _, _ = program.Run(); close(done) }()
	t.Cleanup(func() { program.Quit(); <-done; serverProgram = previous })
	settings := config.DefaultSettings()
	settings.Extension.ExtensionPrompt.Value = true
	resolved := &resolvedDownloadRequest{request: DownloadRequest{ID: "request-id"}, settings: settings}
	rec := httptest.NewRecorder()
	service := &publishRecordingHTTPService{httpAPITestService: &httpAPITestService{}}
	if !maybeRequireDownloadApproval(context.Background(), rec, service, resolved) || rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(service.published) != 1 {
		t.Fatalf("published %d events", len(service.published))
	}
	data, err := json.Marshal(service.published[0])
	if err != nil {
		t.Fatal(err)
	}
	var received types.DownloadEvent
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatal(err)
	}
	if received.Type != types.EventSystem || received.DownloadID != "request-id" {
		t.Fatalf("unexpected remote event: %+v", received)
	}
}

func TestApprovalNotificationFailureDoesNotFailAcceptedRequest(t *testing.T) {
	setupIsolatedCmdState(t)
	previous := serverProgram
	program := tea.NewProgram(acceptingApprovalModel{}, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	serverProgram = program
	done := make(chan struct{})
	go func() { _, _ = program.Run(); close(done) }()
	t.Cleanup(func() { program.Quit(); <-done; serverProgram = previous })

	settings := config.DefaultSettings()
	settings.Extension.ExtensionPrompt.Value = true
	resolved := &resolvedDownloadRequest{
		request:   DownloadRequest{ID: "accepted-id"},
		urlForAdd: "https://example.com/file.zip",
		outPath:   t.TempDir(),
		settings:  settings,
	}
	rec := httptest.NewRecorder()
	service := &failingPublishService{publishErr: errors.New("publish failed")}
	if !maybeRequireDownloadApproval(context.Background(), rec, service, resolved) || rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}
	list, err := store.LoadMasterList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Downloads) != 0 {
		t.Fatalf("unexpected preflight records after accepted request: %+v", list.Downloads)
	}
}

func TestDuplicateCheckIncludesPersistedDownloads(t *testing.T) {
	setupIsolatedCmdState(t)
	const duplicateURL = "https://example.com/finished.zip"
	if err := store.AddToMasterList(types.DownloadRecord{
		ID: "finished", URL: duplicateURL, Filename: "finished.zip", Status: "completed",
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerHTTPRoutes(mux, 0, "", nil)
	for _, tc := range []struct {
		url    string
		exists bool
	}{
		{duplicateURL, true},
		{duplicateURL + ",https://mirror.example.com/finished.zip", true},
		{"https://example.com/new.zip," + duplicateURL, false},
		{"https://example.com/new.zip", false},
	} {
		body, _ := json.Marshal(map[string]string{"url": tc.url})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/download/duplicate", bytes.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("duplicate check for %q returned %d: %s", tc.url, rec.Code, rec.Body.String())
		}
		var result struct {
			Exists bool `json:"exists"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Exists != tc.exists {
			t.Errorf("duplicate check for %q: exists = %v, want %v", tc.url, result.Exists, tc.exists)
		}
	}
}

func TestSkipDuplicateWarningPreservesExtensionPrompt(t *testing.T) {
	settings := config.DefaultSettings()
	settings.General.WarnOnDuplicate.Value = true
	settings.Extension.ExtensionPrompt.Value = false
	resolved := &resolvedDownloadRequest{
		settings:    settings,
		isDuplicate: true,
		request:     DownloadRequest{SkipDuplicateWarning: true},
	}
	if shouldRequireDownloadApproval(resolved) {
		t.Fatal("duplicate warning was not suppressed")
	}
	resolved.request.SkipDuplicateWarning = false
	if !shouldRequireDownloadApproval(resolved) {
		t.Fatal("expected duplicate warning when enabled")
	}
	resolved.request.SkipDuplicateWarning = true
	settings.Extension.ExtensionPrompt.Value = true
	if !shouldRequireDownloadApproval(resolved) {
		t.Fatal("general extension prompt was suppressed")
	}
}

func TestSkipDuplicateWarningAutoApprovesInHeadlessMode(t *testing.T) {
	originalProgram := serverProgram
	serverProgram = nil
	t.Cleanup(func() { serverProgram = originalProgram })
	settings := config.DefaultSettings()
	resolved := &resolvedDownloadRequest{
		settings:    settings,
		isDuplicate: true,
		request:     DownloadRequest{SkipDuplicateWarning: true},
	}
	rec := httptest.NewRecorder()
	if maybeRequireDownloadApproval(context.Background(), rec, nil, resolved) {
		t.Fatalf("headless duplicate was rejected: %d %s", rec.Code, rec.Body.String())
	}
}
