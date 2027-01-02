package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/orchestrator"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/service"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func startAuthedTestServer(t *testing.T, service service.DownloadService, token string) string {
	t.Helper()

	mux := http.NewServeMux()
	registerHTTPRoutes(mux, 0, "", service)
	handler := corsMiddleware(authMiddleware(token, mux))

	server := testutil.NewHTTPServerT(t, handler)
	t.Cleanup(server.Close)
	return server.URL
}

func TestCLI_DeleteEndpoint_CleansPausedStateAndPartialFile(t *testing.T) {
	tempDir := setupXDGEnvIsolation(t)

	store.CloseDB()
	if err := initializeGlobalState(); err != nil {
		t.Fatalf("initializeGlobalState failed: %v", err)
	}

	GlobalProgressCh = make(chan types.DownloadEvent, 100)
	if GlobalPool != nil {
		GlobalPool.GracefulShutdown()
	}
	tmpPool := scheduler.New(GlobalProgressCh, 2)
	t.Cleanup(func() {
		if tmpPool != nil {
			tmpPool.GracefulShutdown()
		}
	})
	GlobalPool = tmpPool

	// Start server
	eventBus := orchestrator.NewEventBus()
	t.Cleanup(func() { eventBus.Shutdown() })
	getAll := func() []types.DownloadRecord { return GlobalPool.GetAll() }
	lifecycle := orchestrator.NewLifecycleManager(GlobalPool, eventBus, nil, buildActiveDownloadChecker(getAll))
	svc := service.NewLocalDownloadService(lifecycle)
	t.Cleanup(func() { _ = svc.Shutdown() })
	stream, streamCleanup, err := svc.StreamLifecycleEvents(context.Background())
	if err != nil {
		t.Fatalf("failed to open event stream: %v", err)
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		lifecycle.StartEventWorker(stream)
	}()
	t.Cleanup(func() {
		streamCleanup()
		<-workerDone
	})

	const authToken = "test-token-delete-endpoint"
	baseURL := startAuthedTestServer(t, svc, authToken)
	client := &http.Client{Timeout: 3 * time.Second}

	doRequest := func(method, url string) (*http.Response, error) {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		req.Header.Set("Content-Type", "application/json")
		return client.Do(req)
	}

	id := "paused-delete-test-id"
	url := "https://example.com/file.bin"
	downloadDir := filepath.Join(tempDir, "downloads")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatalf("failed to create download dir: %v", err)
	}
	destPath := filepath.Join(downloadDir, "file.bin")
	incompletePath := destPath + types.IncompleteSuffix
	if err := os.WriteFile(incompletePath, []byte("partial-data"), 0o644); err != nil {
		t.Fatalf("failed to create partial file: %v", err)
	}

	if err := store.AddToMasterList(types.DownloadRecord{
		ID:         id,
		URL:        url,
		DestPath:   destPath,
		Filename:   "file.bin",
		Status:     "paused",
		TotalSize:  1000,
		Downloaded: 250,
	}); err != nil {
		t.Fatalf("failed to seed master list: %v", err)
	}

	if err := store.SaveState(url, destPath, &types.DownloadRecord{
		ID:         id,
		URL:        url,
		DestPath:   destPath,
		Filename:   "file.bin",
		TotalSize:  1000,
		Downloaded: 250,
		Tasks: []types.Task{
			{Offset: 250, Length: 750},
		},
	}); err != nil {
		t.Fatalf("failed to seed paused state: %v", err)
	}

	resp, err := doRequest(http.MethodDelete, baseURL+"/delete?id="+id)
	if err != nil {
		t.Fatalf("Failed to request delete: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}

	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	if result["status"] != "deleted" {
		t.Fatalf("Expected status 'deleted', got %v", result["status"])
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, statErr := os.Stat(incompletePath)
		entry, dbErr := store.GetDownload(id)
		if dbErr != nil {
			t.Fatalf("failed to query entry after delete: %v", dbErr)
		}
		if os.IsNotExist(statErr) && entry == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if _, err := os.Stat(incompletePath); !os.IsNotExist(err) {
		t.Fatalf("expected partial file to be deleted, stat err: %v", err)
	}
	entry, err := store.GetDownload(id)
	if err != nil {
		t.Fatalf("failed to query entry after delete: %v", err)
	}
	if entry != nil {
		t.Fatalf("expected download entry removed from DB, found: %+v", entry)
	}

	listResp, err := doRequest(http.MethodGet, baseURL+"/list")
	if err != nil {
		t.Fatalf("failed to request list: %v", err)
	}
	defer func() { _ = listResp.Body.Close() }()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /list, got %d", listResp.StatusCode)
	}

	var statuses []types.DownloadStatus
	if err := json.NewDecoder(listResp.Body).Decode(&statuses); err != nil {
		t.Fatalf("failed to decode list: %v", err)
	}
	for _, st := range statuses {
		if st.ID == id {
			t.Fatalf("expected deleted download to be absent from list, found status: %+v", st)
		}
	}
}

func TestDeleteEndpointReportsCleanupFailureAndLeavesRetryVisible(t *testing.T) {
	root := testutil.SetupStateDB(t)
	bus := orchestrator.NewEventBus()
	mgr := orchestrator.NewLifecycleManager(nil, bus, nil)
	svc := service.NewLocalDownloadService(mgr)
	stream, stop := bus.SubscribeLifecycle()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.StartEventWorker(stream)
	}()
	t.Cleanup(func() {
		mgr.Shutdown()
		stop()
		<-done
	})

	const id = "blocked-removal"
	path := filepath.Join(root, "file.bin")
	partial := path + types.IncompleteSuffix
	if err := os.Mkdir(partial, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(partial, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.AddToMasterList(types.DownloadRecord{
		ID: id, Filename: "file.bin", DestPath: path, Status: "paused",
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerHTTPRoutes(mux, 0, "", svc)
	request := func(method, url string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(method, url, nil))
		return recorder
	}
	if resp := request(http.MethodDelete, "/delete?id="+id); resp.Code != http.StatusInternalServerError {
		t.Fatalf("delete with blocked cleanup = %d %s", resp.Code, resp.Body)
	}
	if saved, err := store.GetDownload(id); err != nil || saved != nil {
		t.Fatalf("persisted download after cleanup failure = %+v, %v", saved, err)
	}
	resp := request(http.MethodGet, "/list")
	var jobs []types.DownloadStatus
	if err := json.Unmarshal(resp.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != id || jobs[0].Status != "error" || jobs[0].Error == "" {
		t.Fatalf("list after cleanup failure = %+v", jobs)
	}
	if status, err := svc.GetStatus(id); err != nil || status.DestPath != path || status.Error == "" {
		t.Fatalf("status after cleanup failure = %+v, %v", status, err)
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if resp := request(http.MethodDelete, "/delete?id="+id); resp.Code != http.StatusOK {
		t.Fatalf("delete retry = %d %s", resp.Code, resp.Body)
	}
	if _, err := os.Lstat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial after successful retry: %v", err)
	}
	if jobs, err := svc.List(); err != nil || len(jobs) != 0 {
		t.Fatalf("list after successful retry = %+v, %v", jobs, err)
	}
}
