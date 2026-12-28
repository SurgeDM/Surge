package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
	"github.com/google/uuid"
)

func setupTestDB(t *testing.T) string {
	// Create temp directory for test
	tempDir, err := os.MkdirTemp("", "surge-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}

	// Reset DB singleton
	CloseDB()

	// Configure DB
	dbPath := filepath.Join(tempDir, "surge.db")
	Configure(dbPath)

	return tempDir
}

func TestURLHash(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantLen int
	}{
		{"simple URL", "https://example.com/file.zip", 16},
		{"URL with path", "https://example.com/path/to/file.zip", 16},
		{"URL with query", "https://example.com/file.zip?token=abc", 16},
		{"different domain", "https://other.org/download", 16},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash := URLHash(tt.url)
			if len(hash) != tt.wantLen {
				t.Errorf("URLHash(%s) length = %d, want %d", tt.url, len(hash), tt.wantLen)
			}
		})
	}
}

func TestURLHashUniqueness(t *testing.T) {
	url1 := "https://example.com/file1.zip"
	url2 := "https://example.com/file2.zip"

	hash1 := URLHash(url1)
	hash2 := URLHash(url2)

	if hash1 == hash2 {
		t.Errorf("Different URLs produced same hash: %s", hash1)
	}
}

func TestSaveLoadState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/save-load-test.zip"
	testDestPath := filepath.Join(tmpDir, "testfile.zip")

	id := uuid.New().String()
	originalState := &types.DownloadRecord{
		ID:         id,
		URL:        testURL,
		DestPath:   testDestPath,
		TotalSize:  1000000,
		Downloaded: 500000,
		Tasks: []types.Task{
			{Offset: 500000, Length: 250000},
			{Offset: 750000, Length: 250000},
		},
		Filename: "save-load-test.zip",
	}

	// Save state
	if err := SaveState(testURL, testDestPath, originalState); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: id, URL: testURL, DestPath: testDestPath, Status: "paused"})

	// Load state
	loadedState, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}

	// Verify fields
	if loadedState.ID != originalState.ID {
		t.Errorf("ID = %s, want %s", loadedState.ID, originalState.ID)
	}
	if loadedState.URL != originalState.URL {
		t.Errorf("URL = %s, want %s", loadedState.URL, originalState.URL)
	}
	if loadedState.Downloaded != originalState.Downloaded {
		t.Errorf("Downloaded = %d, want %d", loadedState.Downloaded, originalState.Downloaded)
	}
	if loadedState.TotalSize != originalState.TotalSize {
		t.Errorf("TotalSize = %d, want %d", loadedState.TotalSize, originalState.TotalSize)
	}
	if len(loadedState.Tasks) != len(originalState.Tasks) {
		t.Errorf("Tasks count = %d, want %d", len(loadedState.Tasks), len(originalState.Tasks))
	}
	if loadedState.Filename != originalState.Filename {
		t.Errorf("Filename = %s, want %s", loadedState.Filename, originalState.Filename)
	}

	// Verify hashes were set
	if loadedState.URLHash == "" {
		t.Error("URLHash was not set")
	}
}

func TestSaveState_PersistsHeadersOnlyInDetailState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	url := "https://auth.example.com/file.zip"
	destPath := filepath.Join(tmpDir, "file.zip")
	state := &types.DownloadRecord{
		ID:            "headers-detail-id",
		URL:           url,
		DestPath:      destPath,
		Filename:      "file.zip",
		Status:        "paused",
		TotalSize:     1024,
		Downloaded:    512,
		Tasks:         []types.Task{{Offset: 512, Length: 512}},
		Headers:       map[string]string{"Cookie": "session=secret", "Authorization": "Bearer token"},
		ProgressState: &struct{ Value int }{Value: 1},
		Runtime:       types.DefaultRuntimeConfig(),
	}

	if err := AddToMasterList(*state); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}
	if err := SaveStateWithOptions(url, destPath, state, SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatalf("SaveStateWithOptions failed: %v", err)
	}
	state.Headers["Cookie"] = "session=mutated"

	loaded, err := LoadState(url, destPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	if got := loaded.Headers["Cookie"]; got != "session=secret" {
		t.Errorf("persisted Cookie = %q, want original value", got)
	}
	if got := loaded.Headers["Authorization"]; got != "Bearer token" {
		t.Errorf("persisted Authorization = %q, want Bearer token", got)
	}
	if loaded.ProgressState != nil || loaded.Runtime != nil || loaded.OutputPath != "" {
		t.Error("runtime-only fields leaked into detail state")
	}

	master, err := GetDownload(state.ID)
	if err != nil || master == nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if master.Headers != nil || master.ProgressState != nil || master.Runtime != nil {
		t.Error("credentials or runtime fields leaked into master state")
	}
}

func TestLoadMasterList_MigratesLegacyRuntimeFields(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	if err := atomicWrite(getMasterPath(), MasterState{
		Version: 2,
		Downloads: []types.DownloadRecord{{
			ID:                 "legacy-master-id",
			URL:                "https://auth.example.com/file.zip",
			Headers:            map[string]string{"Cookie": "session=secret", "Authorization": "Bearer token"},
			Runtime:            types.DefaultRuntimeConfig(),
			IsResume:           true,
			IsExplicitCategory: true,
			SupportsRange:      true,
		}},
	}); err != nil {
		t.Fatalf("writing legacy master state failed: %v", err)
	}

	list, err := LoadMasterList()
	if err != nil {
		t.Fatalf("LoadMasterList failed: %v", err)
	}
	if len(list.Downloads) != 1 {
		t.Fatalf("download count = %d, want 1", len(list.Downloads))
	}
	loaded := list.Downloads[0]
	if loaded.Headers != nil || loaded.Runtime != nil || loaded.IsResume || loaded.IsExplicitCategory || loaded.SupportsRange {
		t.Error("legacy master runtime fields were exposed after migration")
	}

	raw, err := os.ReadFile(getMasterPath())
	if err != nil {
		t.Fatalf("reading migrated master state failed: %v", err)
	}
	if bytes.Contains(raw, []byte("session=secret")) || bytes.Contains(raw, []byte("Bearer token")) {
		t.Error("migrated master state still contains credentials")
	}
}

func TestLoadState_LoadsLegacyDetailState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	url := "https://legacy.example.com/file.zip"
	destPath := filepath.Join(tmpDir, "file.zip")
	state := &types.DownloadRecord{
		ID:         "legacy-detail-id",
		URL:        url,
		DestPath:   destPath,
		Filename:   "file.zip",
		TotalSize:  1024,
		Downloaded: 512,
		Tasks:      []types.Task{{Offset: 512, Length: 512}},
	}
	if err := AddToMasterList(types.DownloadRecord{
		ID: state.ID, URL: url, DestPath: destPath, Filename: state.Filename, Status: "paused",
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	legacy := struct {
		Version int
		State   *types.DownloadRecord
	}{Version: 1, State: state}
	if err := atomicWrite(mustDetailPath(t, tmpDir, state.ID), legacy); err != nil {
		t.Fatalf("writing legacy detail state failed: %v", err)
	}

	loaded, err := LoadState(url, destPath)
	if err != nil {
		t.Fatalf("LoadState failed for legacy detail: %v", err)
	}
	if loaded.Downloaded != state.Downloaded || len(loaded.Tasks) != 1 {
		t.Fatalf("loaded legacy state = %+v, want saved progress", loaded)
	}
	if loaded.Headers != nil || loaded.OutputPath != "" || loaded.ProgressState != nil {
		t.Error("legacy runtime fields should not survive the detail projection")
	}
}

func TestSaveStateWithOptions_ComputesHashForSmallFile(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/hash-small.zip"
	testDestPath := filepath.Join(tmpDir, "hash-small.zip")
	surgePath := testDestPath + types.IncompleteSuffix
	content := []byte("small paused content")
	if err := os.WriteFile(surgePath, content, 0o644); err != nil {
		t.Fatalf("failed to write .surge file: %v", err)
	}
	expectedHash, timedOut, err := computeFileHashMD5WithTimeout(surgePath, time.Second)
	if err != nil {
		t.Fatalf("computeFileHashMD5WithTimeout failed: %v", err)
	}
	if timedOut {
		t.Fatal("computeFileHashMD5WithTimeout unexpectedly timed out")
	}

	downloadState := &types.DownloadRecord{
		ID:         "hash-small-id",
		URL:        testURL,
		DestPath:   testDestPath,
		Filename:   "hash-small.zip",
		TotalSize:  int64(len(content)),
		Downloaded: int64(len(content) / 2),
		Tasks: []types.Task{
			{Offset: int64(len(content) / 2), Length: int64(len(content) / 2)},
		},
	}

	err = SaveStateWithOptions(testURL, testDestPath, downloadState, SaveStateOptions{
		InlineHashTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("SaveStateWithOptions failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: "hash-small-id", URL: testURL, DestPath: testDestPath, Status: "paused"})

	loaded, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	if loaded.FileHash != expectedHash {
		t.Fatalf("FileHash = %q, want %q", loaded.FileHash, expectedHash)
	}
}

func TestSaveStateWithOptions_SkipsHashOnTimeoutButPersistsState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/hash-large.zip"
	testDestPath := filepath.Join(tmpDir, "hash-large.zip")
	surgePath := testDestPath + types.IncompleteSuffix
	content := make([]byte, 256*1024)
	if err := os.WriteFile(surgePath, content, 0o644); err != nil {
		t.Fatalf("failed to write .surge file: %v", err)
	}

	downloadState := &types.DownloadRecord{
		ID:         "hash-large-id",
		URL:        testURL,
		DestPath:   testDestPath,
		Filename:   "hash-large.zip",
		TotalSize:  int64(len(content)),
		Downloaded: 128 * 1024,
		Tasks: []types.Task{
			{Offset: 128 * 1024, Length: 64 * 1024},
			{Offset: 192 * 1024, Length: 64 * 1024},
		},
	}

	err := SaveStateWithOptions(testURL, testDestPath, downloadState, SaveStateOptions{
		InlineHashTimeout: time.Nanosecond, // force timeout/skip
	})
	if err != nil {
		t.Fatalf("SaveStateWithOptions failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: "hash-large-id", URL: testURL, DestPath: testDestPath, Status: "paused"})

	loaded, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	if loaded.FileHash != "" {
		t.Fatalf("FileHash = %q, want empty when hash is skipped", loaded.FileHash)
	}
	if len(loaded.Tasks) != 2 {
		t.Fatalf("Tasks count = %d, want 2", len(loaded.Tasks))
	}

	entry, err := GetDownload(downloadState.ID)
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if entry == nil {
		t.Fatal("expected persisted download entry")
		return
	}
	if entry.Status != "paused" {
		t.Fatalf("entry status = %q, want paused", entry.Status)
	}
}

func TestDeleteState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/delete-test.zip"
	testDestPath := filepath.Join(tmpDir, "delete-test.zip")
	id := "test-id-delete"

	state := &types.DownloadRecord{
		ID:       id,
		URL:      testURL,
		DestPath: testDestPath,
		Filename: "delete-test.zip",
	}

	// Save state
	if err := SaveState(testURL, testDestPath, state); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: id, URL: testURL, DestPath: testDestPath, Status: "paused"})

	// Verify it was saved
	if _, err := LoadState(testURL, testDestPath); err != nil {
		t.Fatalf("State was not saved properly: %v", err)
	}

	// Delete state
	if err := DeleteState(id); err != nil {
		t.Fatalf("DeleteState failed: %v", err)
	}

	// Verify it was deleted
	_, err := LoadState(testURL, testDestPath)
	if err == nil {
		t.Error("LoadState should fail after DeleteState")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected os.ErrNotExist, got: %v", err)
	}
}

func TestRemovalKeepsCheckpointWhenMasterWriteFails(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%t", bulk), func(t *testing.T) {
			dir := t.TempDir()
			Configure(filepath.Join(dir, "surge.db"))
			t.Cleanup(CloseDB)
			entry := types.DownloadRecord{ID: "failed", Status: "error", URL: "https://example.test/file"}
			checkpoint := entry
			if err := AddToMasterList(entry); err != nil {
				t.Fatal(err)
			}
			if err := SaveStateWithOptions(entry.URL, entry.DestPath, &checkpoint, SaveStateOptions{SkipFileHash: true}); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Skipf("cannot restrict master directory: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if probe, err := os.CreateTemp(dir, "write-probe"); err == nil {
				_ = probe.Close()
				t.Skip("filesystem permits writing in the restricted master directory")
			}
			var err error
			if bulk {
				var count int64
				count, err = RemoveFailedDownloads()
				if count != 0 {
					t.Fatalf("reported %d uncommitted removals", count)
				}
			} else {
				err = DeleteState(entry.ID)
			}
			if err == nil {
				t.Fatal("expected master write failure")
			}
			if state, err := LoadStateByID(entry.ID); err != nil || state == nil {
				t.Fatalf("checkpoint lost after failed removal: %+v, %v", state, err)
			}
		})
	}
}

func TestCommittedRemovalReportsCleanupFailureAndBlocksStaleIDReuse(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	entry := types.DownloadRecord{ID: "reused", Status: "error"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	detail := mustDetailPath(t, dir, entry.ID)
	if err := os.Mkdir(detail, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(detail, "blocked"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	count, err := RemoveFailedDownloads()
	var cleanupErr *RemovalCleanupError
	if count != 1 || !errors.As(err, &cleanupErr) {
		t.Fatalf("clear = %d, %v, want a committed removal and cleanup error", count, err)
	}
	if record, err := GetDownload(entry.ID); err != nil || record != nil {
		t.Fatalf("removed record = %+v, %v", record, err)
	}
	entry.Status = "queued"
	readRate := func() (int64, bool) { return 0, false }
	if err := InsertToMasterList(context.Background(), entry, readRate); err == nil {
		t.Fatal("admitted an ID whose stale detail could not be removed")
	}
}

func TestStateOverwrite(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/overwrite-test.zip"
	testDestPath := filepath.Join(tmpDir, "overwrite-test.zip")
	id := "test-id-overwrite"

	// First pause at 30%
	state1 := &types.DownloadRecord{
		ID:         id,
		URL:        testURL,
		DestPath:   testDestPath,
		TotalSize:  1000000,
		Downloaded: 300000, // 30%
		Tasks:      []types.Task{{Offset: 300000, Length: 700000}},
		Filename:   "overwrite-test.zip",
	}
	if err := SaveState(testURL, testDestPath, state1); err != nil {
		t.Fatalf("First SaveState failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: id, URL: testURL, DestPath: testDestPath, Status: "paused"})

	// Second pause at 80% (simulating resume + more downloading)
	state2 := &types.DownloadRecord{
		ID:         id,
		URL:        testURL,
		DestPath:   testDestPath,
		TotalSize:  1000000,
		Downloaded: 800000, // 80%
		Tasks:      []types.Task{{Offset: 800000, Length: 200000}},
		Filename:   "overwrite-test.zip",
	}
	if err := SaveState(testURL, testDestPath, state2); err != nil {
		t.Fatalf("Second SaveState failed: %v", err)
	}

	// Load and verify it's 80%, not 30%
	loaded, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}

	if loaded.Downloaded != 800000 {
		t.Errorf("Downloaded = %d, want 800000 (state should be overwritten)", loaded.Downloaded)
	}
	if len(loaded.Tasks) != 1 || loaded.Tasks[0].Offset != 800000 {
		t.Errorf("Tasks not properly overwritten, got offset %d", loaded.Tasks[0].Offset)
	}
}

func TestDuplicateURLStateIsolation(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://example.com/samefile.zip"
	dest1 := filepath.Join(tmpDir, "samefile.zip")
	dest2 := filepath.Join(tmpDir, "samefile(1).zip")
	dest3 := filepath.Join(tmpDir, "samefile(2).zip")

	// Create 3 downloads of the same URL with different destinations
	// IMPORTANT: Must allow separate IDs or rely on unique constraints?
	// The new DB schema has ID as Primary Key.
	// If we don't provide ID, SaveState generates one.

	state1 := &types.DownloadRecord{
		URL:        testURL,
		DestPath:   dest1,
		TotalSize:  1000000,
		Downloaded: 100000, // 10%
		Tasks:      []types.Task{{Offset: 100000, Length: 900000}},
		Filename:   "samefile.zip",
	}
	state2 := &types.DownloadRecord{
		URL:        testURL,
		DestPath:   dest2,
		TotalSize:  1000000,
		Downloaded: 500000, // 50%
		Tasks:      []types.Task{{Offset: 500000, Length: 500000}},
		Filename:   "samefile(1).zip",
	}
	state3 := &types.DownloadRecord{
		URL:        testURL,
		DestPath:   dest3,
		TotalSize:  1000000,
		Downloaded: 900000, // 90%
		Tasks:      []types.Task{{Offset: 900000, Length: 100000}},
		Filename:   "samefile(2).zip",
	}

	// Save all three states
	if err := SaveState(testURL, dest1, state1); err != nil {
		t.Fatalf("SaveState 1 failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: state1.ID, URL: testURL, DestPath: dest1, Status: "paused"})
	if err := SaveState(testURL, dest2, state2); err != nil {
		t.Fatalf("SaveState 2 failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: state2.ID, URL: testURL, DestPath: dest2, Status: "paused"})
	if err := SaveState(testURL, dest3, state3); err != nil {
		t.Fatalf("SaveState 3 failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: state3.ID, URL: testURL, DestPath: dest3, Status: "paused"})

	// Load and verify each has its correct state
	loaded1, err := LoadState(testURL, dest1)
	if err != nil {
		t.Fatalf("LoadState 1 failed: %v", err)
	}
	if loaded1.Downloaded != 100000 {
		t.Errorf("State 1 Downloaded = %d, want 100000", loaded1.Downloaded)
	}
	if loaded1.DestPath != dest1 {
		t.Errorf("State 1 DestPath = %s, want %s", loaded1.DestPath, dest1)
	}

	loaded2, err := LoadState(testURL, dest2)
	if err != nil {
		t.Fatalf("LoadState 2 failed: %v", err)
	}
	if loaded2.Downloaded != 500000 {
		t.Errorf("State 2 Downloaded = %d, want 500000", loaded2.Downloaded)
	}
	if loaded2.DestPath != dest2 {
		t.Errorf("State 2 DestPath = %s, want %s", loaded2.DestPath, dest2)
	}

	loaded3, err := LoadState(testURL, dest3)
	if err != nil {
		t.Fatalf("LoadState 3 failed: %v", err)
	}
	if loaded3.Downloaded != 900000 {
		t.Errorf("State 3 Downloaded = %d, want 900000", loaded3.Downloaded)
	}
	if loaded3.DestPath != dest3 {
		t.Errorf("State 3 DestPath = %s, want %s", loaded3.DestPath, dest3)
	}
}

// =============================================================================
// UpdateStatus Tests
// =============================================================================

func TestUpdateStatus(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	id := "test-status-id"
	entry := types.DownloadRecord{
		ID:       id,
		URL:      "https://example.com/status-test.zip",
		DestPath: filepath.Join(tmpDir, "status-test.zip"),
		Filename: "status-test.zip",
		Status:   "downloading",
	}

	if err := AddToMasterList(entry); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}
	// Mock task data using SaveState
	state := &types.DownloadRecord{
		ID:       id,
		URL:      "https://example.com/status-test.zip",
		DestPath: filepath.Join(tmpDir, "status-test.zip"),
		Filename: "status-test.zip",
		Tasks:    []types.Task{{Offset: 0, Length: 100}},
	}
	if err := SaveState("https://example.com/status-test.zip", filepath.Join(tmpDir, "status-test.zip"), state); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}

	// Update status to paused
	if err := UpdateStatus(id, "paused"); err != nil {
		t.Fatalf("UpdateStatus failed: %v", err)
	}

	// Verify
	loaded, err := GetDownload(id)
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if loaded.Status != "paused" {
		t.Errorf("Status = %s, want 'paused'", loaded.Status)
	}
}

func TestUpdateStatus_NotFound(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	err := UpdateStatus("nonexistent-id", "paused")
	if err == nil {
		t.Error("UpdateStatus should fail for nonexistent ID")
	}
}

// =============================================================================
// PauseAllDownloads Tests
// =============================================================================

func TestPauseAllDownloads(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Add downloads with various statuses
	entries := []types.DownloadRecord{
		{ID: "dl-1", URL: "https://a.com/1", DestPath: "/tmp/1", Status: "downloading"},
		{ID: "dl-2", URL: "https://a.com/2", DestPath: "/tmp/2", Status: "queued"},
		{ID: "dl-3", URL: "https://a.com/3", DestPath: "/tmp/3", Status: "completed"},
	}

	for _, e := range entries {
		if err := AddToMasterList(e); err != nil {
			t.Fatalf("AddToMasterList failed: %v", err)
		}
	}

	// Pause all
	if err := PauseAllDownloads(); err != nil {
		t.Fatalf("PauseAllDownloads failed: %v", err)
	}

	// Verify non-completed are paused
	dl1, _ := GetDownload("dl-1")
	dl2, _ := GetDownload("dl-2")
	dl3, _ := GetDownload("dl-3")

	if dl1.Status != "paused" {
		t.Errorf("dl-1 status = %s, want 'paused'", dl1.Status)
	}
	if dl2.Status != "paused" {
		t.Errorf("dl-2 status = %s, want 'paused'", dl2.Status)
	}
	if dl3.Status != "completed" {
		t.Errorf("dl-3 status = %s, want 'completed' (should not change)", dl3.Status)
	}
}

// =============================================================================
// ResumeAllDownloads Tests
// =============================================================================

func TestResumeAllDownloads(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Add paused and other downloads
	entries := []types.DownloadRecord{
		{ID: "dl-1", URL: "https://b.com/1", DestPath: "/tmp/1", Status: "paused"},
		{ID: "dl-2", URL: "https://b.com/2", DestPath: "/tmp/2", Status: "paused"},
		{ID: "dl-3", URL: "https://b.com/3", DestPath: "/tmp/3", Status: "completed"},
	}

	for _, e := range entries {
		if err := AddToMasterList(e); err != nil {
			t.Fatalf("AddToMasterList failed: %v", err)
		}
	}

	// Resume all
	if err := ResumeAllDownloads(); err != nil {
		t.Fatalf("ResumeAllDownloads failed: %v", err)
	}

	// Verify paused are now queued
	dl1, _ := GetDownload("dl-1")
	dl2, _ := GetDownload("dl-2")
	dl3, _ := GetDownload("dl-3")

	if dl1.Status != "queued" {
		t.Errorf("dl-1 status = %s, want 'queued'", dl1.Status)
	}
	if dl2.Status != "queued" {
		t.Errorf("dl-2 status = %s, want 'queued'", dl2.Status)
	}
	if dl3.Status != "completed" {
		t.Errorf("dl-3 status = %s, want 'completed' (should not change)", dl3.Status)
	}
}

// =============================================================================
// ListAllDownloads Tests
// =============================================================================

func TestListAllDownloads(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Add downloads
	entries := []types.DownloadRecord{
		{ID: "list-1", URL: "https://c.com/1", DestPath: "/tmp/1", Status: "completed"},
		{ID: "list-2", URL: "https://c.com/2", DestPath: "/tmp/2", Status: "paused"},
	}

	for _, e := range entries {
		if err := AddToMasterList(e); err != nil {
			t.Fatalf("AddToMasterList failed: %v", err)
		}
	}

	// List all
	downloads, err := ListAllDownloads()
	if err != nil {
		t.Fatalf("ListAllDownloads failed: %v", err)
	}

	if len(downloads) != 2 {
		t.Errorf("ListAllDownloads returned %d items, want 2", len(downloads))
	}
}

func TestListAllDownloadsDoesNotRewriteMasterState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	if err := AddToMasterList(types.DownloadRecord{ID: "read-only-list"}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	masterPath := getMasterPath()
	wantModTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(masterPath, wantModTime, wantModTime); err != nil {
		t.Fatalf("setting master state timestamp failed: %v", err)
	}

	if _, err := ListAllDownloads(); err != nil {
		t.Fatalf("ListAllDownloads failed: %v", err)
	}
	info, err := os.Stat(masterPath)
	if err != nil {
		t.Fatalf("stating master state failed: %v", err)
	}
	if !info.ModTime().Equal(wantModTime) {
		t.Errorf("ListAllDownloads rewrote master state: mod time = %s, want %s", info.ModTime(), wantModTime)
	}
}

func TestCleanMasterReadsAndUnchangedSummaryDoNotRewriteHistory(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	entry := types.DownloadRecord{ID: "unchanged", Status: "paused", URL: "https://example.test/file"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	wantTime := time.Unix(1600000000, 0)
	master := getMasterPath()
	if err := os.Chtimes(master, wantTime, wantTime); err != nil {
		t.Fatal(err)
	}
	if paused, err := LoadPausedDownloads(); err != nil || len(paused) != 1 {
		t.Fatalf("paused history = %+v, %v", paused, err)
	}
	if _, err := LoadCompletedDownloads(); err != nil {
		t.Fatal(err)
	}
	if exists, err := CheckDownloadExists(entry.URL); err != nil || !exists {
		t.Fatalf("duplicate lookup = %v, %v", exists, err)
	}
	entry.ChunkBitmap = []byte{1}
	if err := SaveStateWithOptions(entry.URL, entry.DestPath, &entry, SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(master)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(wantTime) {
		t.Fatalf("clean master history was rewritten: mtime %v", info.ModTime())
	}
	if state, err := LoadStateByID(entry.ID); err != nil || state == nil || !bytes.Equal(state.ChunkBitmap, entry.ChunkBitmap) {
		t.Fatalf("detail update = %+v, %v", state, err)
	}
}

func TestListAllDownloadsUnsupportedVersionPreservesMasterState(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	if err := atomicWrite(getMasterPath(), MasterState{Version: 1}); err != nil {
		t.Fatalf("writing unsupported master state failed: %v", err)
	}

	downloads, err := ListAllDownloads()
	if err != nil {
		t.Fatalf("ListAllDownloads failed: %v", err)
	}
	if len(downloads) != 0 {
		t.Fatalf("ListAllDownloads returned %d items, want 0", len(downloads))
	}

	var persisted MasterState
	if err := loadGob(getMasterPath(), &persisted); err != nil {
		t.Fatalf("listing removed or changed unsupported master state: %v", err)
	}
	if persisted.Version != 1 {
		t.Errorf("persisted master version = %d, want 1", persisted.Version)
	}
}

func TestListAllDownloads_Empty(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	downloads, err := ListAllDownloads()
	if err != nil {
		t.Fatalf("ListAllDownloads failed: %v", err)
	}

	if len(downloads) != 0 {
		t.Errorf("ListAllDownloads returned %d items, want 0", len(downloads))
	}
}

// =============================================================================
// RemoveCompletedDownloads Tests
// =============================================================================

func TestRemoveCompletedDownloads(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Add downloads with various statuses
	entries := []types.DownloadRecord{
		{ID: "rm-1", URL: "https://d.com/1", DestPath: "/tmp/1", Status: "completed"},
		{ID: "rm-2", URL: "https://d.com/2", DestPath: "/tmp/2", Status: "completed"},
		{ID: "rm-3", URL: "https://d.com/3", DestPath: "/tmp/3", Status: "paused"},
	}

	for _, e := range entries {
		if err := AddToMasterList(e); err != nil {
			t.Fatalf("AddToMasterList failed: %v", err)
		}
	}

	// Remove completed
	count, err := RemoveCompletedDownloads()
	if err != nil {
		t.Fatalf("RemoveCompletedDownloads failed: %v", err)
	}

	if count != 2 {
		t.Errorf("RemoveCompletedDownloads returned count = %d, want 2", count)
	}

	// Verify only paused remains
	downloads, _ := ListAllDownloads()
	if len(downloads) != 1 {
		t.Errorf("Expected 1 download remaining, got %d", len(downloads))
	}
	if downloads[0].ID != "rm-3" {
		t.Errorf("Remaining download ID = %s, want 'rm-3'", downloads[0].ID)
	}
}

func TestRemoveFailedDownloadsClearsCurrentAndLegacyFailures(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	entry := types.DownloadRecord{ID: "current", Status: "error", URL: "https://example.test/file", DestPath: filepath.Join(dir, "file")}
	checkpoint := entry
	checkpoint.Headers = map[string]string{"Authorization": "test"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := SaveStateWithOptions(entry.URL, entry.DestPath, &checkpoint, SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	for _, record := range []types.DownloadRecord{{ID: "legacy", Status: "failed"}, {ID: "keep", Status: "paused"}} {
		if err := AddToMasterList(record); err != nil {
			t.Fatal(err)
		}
	}
	if count, err := RemoveFailedDownloads(); err != nil || count != 2 {
		t.Fatalf("cleared %d failures, want 2: %v", count, err)
	}
	if records, err := ListAllDownloads(); err != nil || len(records) != 1 || records[0].ID != "keep" {
		t.Fatalf("remaining records = %+v, %v", records, err)
	}
	if _, err := LoadStateByID(entry.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failure detail survived clear: %v", err)
	}
}

func TestClearFailedBeforeCheckpointDoesNotRecreateDetail(t *testing.T) {
	setupTestDB(t)
	entry := types.DownloadRecord{ID: "cleared", Status: "error"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if count, err := RemoveFailedDownloads(); err != nil || count != 1 {
		t.Fatalf("clear = %d, %v", count, err)
	}
	snapshot := types.DownloadRecord{ID: entry.ID, URL: "https://example.test/file", DestPath: "file"}
	save := func() error {
		return SaveStateWithOptions(snapshot.URL, snapshot.DestPath, &snapshot, SaveStateOptions{SkipFileHash: true})
	}
	if err := save(); !errors.Is(err, types.ErrNotFound) {
		t.Fatalf("late checkpoint = %v, want ErrNotFound", err)
	}
	if _, err := LoadStateByID(entry.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late checkpoint recreated detail: %v", err)
	}
	entry.Status = "queued"
	if err := InsertToMasterList(context.Background(), entry, func() (int64, bool) { return 0, false }); err != nil {
		t.Fatal(err)
	}
	if err := save(); err != nil {
		t.Fatalf("checkpoint after ID reuse: %v", err)
	}
}

func TestMirrorsPersistence(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://example.com/mirror-test.zip"
	testDestPath := filepath.Join(tmpDir, "mirror-test.zip")
	mirrors := []string{
		"https://mirror1.example.com/file.zip",
		"https://mirror2.example.com/file.zip",
	}

	// 1. Test DownloadRecord (Resume)
	state := &types.DownloadRecord{
		ID:         "mirror-state-id",
		URL:        testURL,
		DestPath:   testDestPath,
		TotalSize:  1000,
		Downloaded: 100,
		Filename:   "mirror-test.zip",
		Mirrors:    mirrors,
	}

	if err := SaveState(testURL, testDestPath, state); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: "mirror-state-id", URL: testURL, DestPath: testDestPath, Status: "paused"})

	loadedState, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}

	if len(loadedState.Mirrors) != 2 {
		t.Errorf("Loaded mirrors count = %d, want 2", len(loadedState.Mirrors))
	} else {
		if loadedState.Mirrors[0] != mirrors[0] || loadedState.Mirrors[1] != mirrors[1] {
			t.Errorf("Loaded mirrors mismatch: %v", loadedState.Mirrors)
		}
	}

	// 2. Test DownloadRecord (Master List / Completed)
	entry := types.DownloadRecord{
		ID:          "mirror-entry-id",
		URL:         testURL,
		DestPath:    testDestPath + ".completed",
		TotalSize:   1000,
		Downloaded:  1000,
		Status:      "completed",
		Mirrors:     mirrors,
		CompletedAt: time.Now().Unix(),
	}

	if err := AddToMasterList(entry); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	loadedEntries, err := LoadCompletedDownloads()
	if err != nil {
		t.Fatalf("LoadCompletedDownloads failed: %v", err)
	}

	foundVal := false
	for _, e := range loadedEntries {
		if e.ID == "mirror-entry-id" {
			foundVal = true
			if len(e.Mirrors) != 2 {
				t.Errorf("Entry mirrors count = %d, want 2", len(e.Mirrors))
			} else {
				if e.Mirrors[0] != mirrors[0] || e.Mirrors[1] != mirrors[1] {
					t.Errorf("Entry mirrors mismatch: %v", e.Mirrors)
				}
			}
			break
		}
	}
	if !foundVal {
		t.Error("Completed download not found in list")
	}
}

// =============================================================================
// ValidateIntegrity Tests
// =============================================================================

func TestValidateIntegrity_MissingFile(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	destPath := filepath.Join(tmpDir, "missing.zip")
	// Insert a paused download - but DO NOT create the .surge file
	entry := types.DownloadRecord{
		ID:       "integrity-missing",
		URL:      "https://example.com/missing.zip",
		DestPath: destPath,
		Filename: "missing.zip",
		Status:   "paused",
	}
	if err := AddToMasterList(entry); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	// Verify entry exists
	dl, err := GetDownload("integrity-missing")
	if err != nil || dl == nil {
		t.Fatalf("Expected entry to exist before integrity check")
	}

	// Run integrity check - file is missing, entry should be removed
	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 1 {
		t.Errorf("ValidateIntegrity removed = %d, want 1", removed)
	}

	// Verify entry is gone
	dl, err = GetDownload("integrity-missing")
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if dl != nil {
		t.Error("Entry should have been removed after integrity check")
	}

	// Check if detail file was deleted
	if _, err := os.Stat(mustDetailPath(t, tmpDir, entry.ID)); !os.IsNotExist(err) {
		t.Errorf("Expected detail file to be removed, got: %v", err)
	}
}

func TestValidateIntegrityKeepsCheckpointsWhenScanFails(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	entry := types.DownloadRecord{ID: "missing", Status: "paused", DestPath: filepath.Join(dir, "missing")}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := SaveStateWithOptions("", entry.DestPath, &entry, SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	if err := AddToMasterList(types.DownloadRecord{ID: "invalid-stat", Status: "paused", DestPath: filepath.Join(dir, strings.Repeat("x", 300))}); err != nil {
		t.Fatal(err)
	}
	if count, err := ValidateIntegrity(); err == nil || count != 0 {
		t.Fatalf("integrity scan = %d, %v, want zero committed removals and a stat error", count, err)
	}
	if state, err := LoadStateByID(entry.ID); err != nil || state == nil {
		t.Fatalf("checkpoint lost after failed scan: %+v, %v", state, err)
	}
}

func TestValidateIntegrity_ValidFile(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	destPath := filepath.Join(tmpDir, "valid.zip")
	surgePath := destPath + types.IncompleteSuffix

	// Create a .surge file with known content
	content := []byte("hello world test content")
	if err := os.WriteFile(surgePath, content, 0o644); err != nil {
		t.Fatalf("Failed to create .surge file: %v", err)
	}

	// Compute expected hash
	expectedHash, err := computeFileHash(surgePath)
	if err != nil {
		t.Fatalf("computeFileHash failed: %v", err)
	}

	// Insert a paused download with correct file hash
	if err := AddToMasterList(types.DownloadRecord{
		ID:       "integrity-valid",
		URL:      "https://example.com/valid.zip",
		DestPath: destPath,
		Filename: "valid.zip",
		Status:   "paused",
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	// Set file_hash directly in DB (simulating SaveState having computed it)
	state := &types.DownloadRecord{
		ID:       "integrity-valid",
		URL:      "https://example.com/valid.zip",
		DestPath: destPath,
		Filename: "valid.zip",
		FileHash: expectedHash,
	}
	ds := DetailState{Version: 1, State: toPersistedDetail(state)}
	_ = atomicWrite(mustDetailPath(t, tmpDir, "integrity-valid"), ds)

	// Run integrity check - file exists with matching hash, should keep it
	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 0 {
		t.Errorf("ValidateIntegrity removed = %d, want 0 (file is valid)", removed)
	}

	// Verify entry still exists
	dl, _ := GetDownload("integrity-valid")
	if dl == nil {
		t.Error("Valid entry should not have been removed")
	}

	// Verify .surge file still exists
	if _, err := os.Stat(surgePath); os.IsNotExist(err) {
		t.Error("Valid .surge file should not have been deleted")
	}
}

func TestValidateIntegrity_TamperedFile(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	destPath := filepath.Join(tmpDir, "tampered.zip")
	surgePath := destPath + types.IncompleteSuffix

	// Create a .surge file
	if err := os.WriteFile(surgePath, []byte("original content"), 0o644); err != nil {
		t.Fatalf("Failed to create .surge file: %v", err)
	}

	// Insert entry with a WRONG hash (simulating tampering)
	if err := AddToMasterList(types.DownloadRecord{
		ID:       "integrity-tampered",
		URL:      "https://example.com/tampered.zip",
		DestPath: destPath,
		Filename: "tampered.zip",
		Status:   "paused",
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	// Set a fake hash that won't match the file content
	state := &types.DownloadRecord{
		ID:       "integrity-tampered",
		URL:      "https://example.com/tampered.zip",
		DestPath: destPath,
		Filename: "tampered.zip",
		FileHash: "0000000000000000000000000000000000000000000000000000000000000000",
	}
	ds := DetailState{Version: 1, State: toPersistedDetail(state)}
	_ = atomicWrite(mustDetailPath(t, tmpDir, "integrity-tampered"), ds)

	// Run integrity check - hash mismatch, entry AND file should be removed
	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 1 {
		t.Errorf("ValidateIntegrity removed = %d, want 1", removed)
	}

	// Verify entry is gone
	dl, _ := GetDownload("integrity-tampered")
	if dl != nil {
		t.Error("Tampered entry should have been removed")
	}

	// Verify .surge file was deleted
	if _, err := os.Stat(surgePath); !os.IsNotExist(err) {
		t.Error("Tampered .surge file should have been deleted")
	}
}

func TestValidateIntegrity_CompletedIgnored(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Insert a completed download - should NOT be touched by integrity check
	if err := AddToMasterList(types.DownloadRecord{
		ID:          "integrity-completed",
		URL:         "https://example.com/done.zip",
		DestPath:    filepath.Join(tmpDir, "done.zip"),
		Filename:    "done.zip",
		Status:      "completed",
		CompletedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 0 {
		t.Errorf("ValidateIntegrity removed = %d, want 0 (completed downloads ignored)", removed)
	}

	// Verify entry still exists
	dl, _ := GetDownload("integrity-completed")
	if dl == nil {
		t.Error("Completed entry should not have been affected")
	}
}

func TestValidateIntegrity_QueuedWithoutPartialFileRemoved(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	destPath := filepath.Join(tmpDir, "queued-never-started.bin")

	if err := AddToMasterList(types.DownloadRecord{
		ID:         "integrity-queued-fresh",
		URL:        "https://example.com/queued-never-started.bin",
		DestPath:   destPath,
		Filename:   "queued-never-started.bin",
		Status:     "queued",
		TotalSize:  0,
		Downloaded: 0,
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 1 {
		t.Errorf("ValidateIntegrity removed = %d, want 1", removed)
	}

	dl, err := GetDownload("integrity-queued-fresh")
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if dl != nil {
		t.Fatal("queued entry should be removed when no partial file exists")
	}
}

func TestValidateIntegrity_PreservesCompletedAndUntrackedSurgeFiles(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	completedPath := filepath.Join(tmpDir, "completed.surge")
	if err := AddToMasterList(types.DownloadRecord{
		ID:          "integrity-known-dir",
		URL:         "https://example.com/completed.surge",
		DestPath:    completedPath,
		Filename:    "completed.surge",
		Status:      "completed",
		CompletedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	untrackedPath := filepath.Join(tmpDir, "untracked.surge")
	for _, path := range []string{completedPath, untrackedPath} {
		if err := os.WriteFile(path, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 0 {
		t.Errorf("ValidateIntegrity removed = %d, want 0 (no paused/queued DB entries removed)", removed)
	}

	for _, path := range []string{completedPath, untrackedPath} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Errorf("%s: got %q, %v; want original contents", path, data, err)
		}
	}
}

func TestValidateIntegrity_SkipsLegacyInvalidID(t *testing.T) {
	dir := setupTestDB(t)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Cleanup(CloseDB)
	for _, id := range []string{"legacy/id", "missing-partial"} {
		if err := AddToMasterList(types.DownloadRecord{ID: id, Status: "queued", DestPath: filepath.Join(dir, "missing.bin")}); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := ValidateIntegrity(); err != nil || removed != 1 {
		t.Fatalf("ValidateIntegrity removed %d, err=%v; want the valid ID with a missing working file removed", removed, err)
	}
	if jobs, err := LoadPausedDownloads(); err != nil || len(jobs) != 0 {
		t.Fatalf("recovery jobs = %v, err=%v; want none", jobs, err)
	}
	if err := DeleteState("legacy/id"); err != nil {
		t.Fatal(err)
	}
	if saved, err := GetDownload("legacy/id"); err != nil || saved != nil {
		t.Fatalf("legacy record after deletion = %v, err=%v", saved, err)
	}
}

func TestInsertToMasterList_SerializesRateCaptureWithDefaultWrites(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	const id = "reservation"
	if err := UpdateDefaultRateLimit(id, 8192); !errors.Is(err, types.ErrNotFound) {
		t.Fatalf("update before admission returned %v, want ErrNotFound", err)
	}
	if err := InsertToMasterList(context.Background(), types.DownloadRecord{
		ID: id, Status: "queued", RateLimit: 4096,
	}, func() (int64, bool) {
		if masterMu.TryLock() {
			masterMu.Unlock()
			t.Error("rate capture must use the same lock as default-rate updates")
		}
		return 8192, false
	}); err != nil {
		t.Fatal(err)
	}
	if saved, err := GetDownload(id); err != nil || saved == nil || saved.RateLimitSet || saved.RateLimit != 8192 {
		t.Fatalf("saved inherited rate = %+v, %v", saved, err)
	}
}

func TestValidateIntegrity_PreservesNonCompletedSurgeFile(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	destPath := filepath.Join(tmpDir, "active.bin")
	surgePath := destPath + types.IncompleteSuffix

	if err := AddToMasterList(types.DownloadRecord{
		ID:       "integrity-active",
		URL:      "https://example.com/active.bin",
		DestPath: destPath,
		Filename: "active.bin",
		Status:   "downloading",
	}); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	if err := os.WriteFile(surgePath, []byte("partial"), 0o644); err != nil {
		t.Fatalf("failed to create active .surge file: %v", err)
	}

	removed, err := ValidateIntegrity()
	if err != nil {
		t.Fatalf("ValidateIntegrity failed: %v", err)
	}
	if removed != 0 {
		t.Errorf("ValidateIntegrity removed = %d, want 0", removed)
	}

	if _, err := os.Stat(surgePath); err != nil {
		t.Fatalf("active .surge file should be preserved, stat err: %v", err)
	}
}

// =============================================================================
// AvgSpeed Persistence Tests
// =============================================================================

func TestAvgSpeedPersistence(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	entry := types.DownloadRecord{
		ID:          "speed-test",
		URL:         "https://example.com/speed.zip",
		DestPath:    filepath.Join(tmpDir, "speed.zip"),
		Filename:    "speed.zip",
		Status:      "completed",
		TotalSize:   100 * 1024 * 1024, // 100 MB
		Downloaded:  100 * 1024 * 1024,
		CompletedAt: time.Now().Unix(),
		TimeTaken:   10000,                  // 10 seconds in ms
		AvgSpeed:    10.0 * 1024.0 * 1024.0, // 10 MB/s
	}

	if err := AddToMasterList(entry); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	// Verify via GetDownload
	loaded, err := GetDownload("speed-test")
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("GetDownload returned nil")
		return
	}
	if loaded.AvgSpeed != entry.AvgSpeed {
		t.Errorf("AvgSpeed = %f, want %f", loaded.AvgSpeed, entry.AvgSpeed)
	}

	// Verify via LoadMasterList
	list, err := LoadMasterList()
	if err != nil {
		t.Fatalf("LoadMasterList failed: %v", err)
	}
	found := false
	for _, e := range list.Downloads {
		if e.ID == "speed-test" {
			found = true
			if e.AvgSpeed != entry.AvgSpeed {
				t.Errorf("LoadMasterList AvgSpeed = %f, want %f", e.AvgSpeed, entry.AvgSpeed)
			}
			break
		}
	}
	if !found {
		t.Error("Entry not found in master list")
	}
}

func TestNormalizeStaleDownloads(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	entries := []types.DownloadRecord{
		{ID: "stale-1", URL: "https://a.com/1", DestPath: "/tmp/1", Status: "downloading"},
		{ID: "stale-2", URL: "https://a.com/2", DestPath: "/tmp/2", Status: "downloading"},
		{ID: "ok-3", URL: "https://a.com/3", DestPath: "/tmp/3", Status: "paused"},
		{ID: "ok-4", URL: "https://a.com/4", DestPath: "/tmp/4", Status: "completed"},
		{ID: "ok-5", URL: "https://a.com/5", DestPath: "/tmp/5", Status: "queued"},
	}
	for _, e := range entries {
		if err := AddToMasterList(e); err != nil {
			t.Fatalf("AddToMasterList failed: %v", err)
		}
	}

	normalized, err := NormalizeStaleDownloads()
	if err != nil {
		t.Fatalf("NormalizeStaleDownloads failed: %v", err)
	}
	if normalized != 2 {
		t.Fatalf("normalized = %d, want 2", normalized)
	}

	// Verify downloading entries became paused
	for _, id := range []string{"stale-1", "stale-2"} {
		dl, _ := GetDownload(id)
		if dl.Status != "paused" {
			t.Errorf("%s status = %q, want paused", id, dl.Status)
		}
	}
	// Verify other statuses untouched
	dl3, _ := GetDownload("ok-3")
	if dl3.Status != "paused" {
		t.Errorf("ok-3 status = %q, want paused", dl3.Status)
	}
	dl4, _ := GetDownload("ok-4")
	if dl4.Status != "completed" {
		t.Errorf("ok-4 status = %q, want completed", dl4.Status)
	}
	dl5, _ := GetDownload("ok-5")
	if dl5.Status != "queued" {
		t.Errorf("ok-5 status = %q, want queued", dl5.Status)
	}
}

func TestSaveLoadState_PreservesOverrideFields(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	testURL := "https://test.example.com/override-state.zip"
	testDestPath := filepath.Join(tmpDir, "override-state.zip")
	id := uuid.New().String()

	originalState := &types.DownloadRecord{
		ID:           id,
		URL:          testURL,
		DestPath:     testDestPath,
		TotalSize:    1000000,
		Downloaded:   500000,
		Filename:     "override-state.zip",
		Workers:      8,
		MinChunkSize: 5 * utils.MiB,
	}

	if err := SaveState(testURL, testDestPath, originalState); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	_ = AddToMasterList(types.DownloadRecord{ID: id, URL: testURL, DestPath: testDestPath, Status: "paused"})

	loadedState, err := LoadState(testURL, testDestPath)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	if loadedState.Workers != 8 {
		t.Errorf("Workers = %d, want 8", loadedState.Workers)
	}
	if loadedState.MinChunkSize != 5*utils.MiB {
		t.Errorf("MinChunkSize = %d, want %d", loadedState.MinChunkSize, 5*utils.MiB)
	}
}

func TestAddGetDownload_PreservesOverrideFields(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	id := "override-entry-id"
	entry := types.DownloadRecord{
		ID:           id,
		URL:          "https://test.example.com/override-entry.zip",
		DestPath:     filepath.Join(tmpDir, "override-entry.zip"),
		Filename:     "override-entry.zip",
		Status:       "paused",
		Workers:      8,
		MinChunkSize: 5 * utils.MiB,
	}

	if err := AddToMasterList(entry); err != nil {
		t.Fatalf("AddToMasterList failed: %v", err)
	}

	loaded, err := GetDownload(id)
	if err != nil {
		t.Fatalf("GetDownload failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected non-nil entry")
	}
	if loaded.Workers != 8 {
		t.Errorf("Workers = %d, want 8", loaded.Workers)
	}
	if loaded.MinChunkSize != 5*utils.MiB {
		t.Errorf("MinChunkSize = %d, want %d", loaded.MinChunkSize, 5*utils.MiB)
	}
}

// =============================================================================
// Versioning Tests
// =============================================================================

func TestLoadMasterList_UnsupportedVersion_StartsFresh(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Write a v1 master state
	ms := MasterState{
		Version:   1,
		Downloads: []types.DownloadRecord{},
	}
	if err := atomicWrite(getMasterPath(), ms); err != nil {
		t.Fatalf("failed to write v1 state: %v", err)
	}

	// Verify LoadMasterList starts fresh
	list, err := LoadMasterList()
	if err != nil {
		t.Fatalf("expected no error for unsupported version, got %v", err)
	}
	if list == nil {
		t.Fatal("expected non-nil list for unsupported version")
	}
	if len(list.Downloads) != 0 {
		t.Fatalf("expected empty list, got %d items", len(list.Downloads))
	}
}

func TestLoadMasterListUnlocked_UnsupportedVersion_StartsFresh(t *testing.T) {
	tmpDir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(tmpDir) }()
	defer CloseDB()

	// Write a v3 master state
	ms := MasterState{
		Version:   3,
		Downloads: []types.DownloadRecord{},
	}
	if err := atomicWrite(getMasterPath(), ms); err != nil {
		t.Fatalf("failed to write v3 state: %v", err)
	}

	// Verify loadMasterListUnlocked starts fresh
	list, err := loadMasterListUnlocked()
	if err != nil {
		t.Fatalf("expected no error for unsupported version, got %v", err)
	}
	if list == nil {
		t.Fatal("expected non-nil list for unsupported version")
	}
	if len(list.Downloads) != 0 {
		t.Fatalf("expected empty list, got %d items", len(list.Downloads))
	}
}

func mustDetailPath(t *testing.T, dir, id string) string {
	t.Helper()
	path, err := getDetailPath(dir, id)
	if err != nil {
		t.Fatalf("detail path: %v", err)
	}
	return path
}

func TestStateOperationsRejectPathIDs(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	CloseDB()
	Configure(filepath.Join(stateDir, "surge.db"))
	t.Cleanup(CloseDB)
	if err := ensureDirs(); err != nil {
		t.Fatal(err)
	}
	outsidePath := filepath.Join(root, "outside.gob")
	record := &types.DownloadRecord{ID: "outside", Filename: "outside"}
	if err := atomicWrite(outsidePath, DetailState{Version: 2, State: toPersistedDetail(record)}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(outsidePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../../outside", `..\..\outside`, "/outside", "C:outside", ".", "", "bad\x00id"} {
		t.Run(id, func(t *testing.T) {
			if states, err := LoadStates([]string{id}); err == nil || len(states) != 0 {
				t.Fatalf("LoadStates(%q) = %v, %v", id, states, err)
			}
			if err := DeleteState(id); err == nil {
				t.Fatalf("DeleteState(%q) succeeded", id)
			}
			if err := DeleteTasks(id); err == nil {
				t.Fatalf("DeleteTasks(%q) succeeded", id)
			}
			state := &types.DownloadRecord{ID: id, DestPath: filepath.Join(root, "download")}
			if id != "" {
				if err := SaveStateWithOptions("https://example.com/file", state.DestPath, state, SaveStateOptions{SkipFileHash: true}); err == nil {
					t.Fatalf("SaveState(%q) succeeded", id)
				}
			}
		})
	}
	after, err := os.ReadFile(outsidePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("outside state file changed: %v", err)
	}
}

func TestCleanupValidatesIDsBeforeDeletingDetails(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		removed int64
		cleanup func() (int64, error)
	}{
		{"remove completed", "completed", 2, RemoveCompletedDownloads},
		{"integrity", "queued", 1, func() (int64, error) { count, err := ValidateIntegrity(); return int64(count), err }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			CloseDB()
			Configure(filepath.Join(dir, "surge.db"))
			t.Cleanup(CloseDB)
			for _, entry := range []types.DownloadRecord{
				{ID: "valid", URL: "https://example.com/valid", DestPath: filepath.Join(dir, "missing.bin"), Status: test.status},
				{ID: "../invalid", URL: "https://example.com/invalid", DestPath: filepath.Join(dir, "other.bin"), Status: test.status},
			} {
				if err := AddToMasterList(entry); err != nil {
					t.Fatal(err)
				}
			}
			detailPath := filepath.Join(dir, "invalid.gob")
			detail := []byte("unrelated file must survive cleanup")
			if err := os.WriteFile(detailPath, detail, 0600); err != nil {
				t.Fatal(err)
			}
			if count, err := test.cleanup(); err != nil || count != test.removed {
				t.Fatalf("cleanup = %d, %v; want %d removals", count, err, test.removed)
			}
			actual, err := os.ReadFile(detailPath)
			if err != nil || !bytes.Equal(detail, actual) {
				t.Fatalf("detail file changed: %v", err)
			}
		})
	}
}

func TestRemoveCompletedIgnoresInvalidIDWithOtherStatus(t *testing.T) {
	dir := t.TempDir()
	CloseDB()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	for _, entry := range []types.DownloadRecord{
		{ID: "valid", URL: "https://example.com/valid", Status: "completed"},
		{ID: "../invalid", URL: "https://example.com/invalid", Status: "paused"},
	} {
		if err := AddToMasterList(entry); err != nil {
			t.Fatal(err)
		}
	}
	if count, err := RemoveCompletedDownloads(); err != nil || count != 1 {
		t.Fatalf("cleanup = %d, %v; want one removal", count, err)
	}
	list, err := ListAllDownloads()
	if err != nil || len(list) != 1 || list[0].ID != "../invalid" {
		t.Fatalf("remaining downloads = %#v, %v", list, err)
	}
}

func TestCategoryAssignmentSurvivesEngineSnapshots(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	entry := types.DownloadRecord{ID: "category-test", Status: "queued"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := SetCategory(entry.ID, "Videos"); err != nil {
		t.Fatal(err)
	}
	entry.Status = "completed"
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	saved, err := GetDownload(entry.ID)
	if err != nil || saved.CategoryOverride == nil || *saved.CategoryOverride != "Videos" {
		t.Fatalf("assignment lost: %+v %v", saved, err)
	}
	if err := SetCategory(entry.ID, ""); err != nil {
		t.Fatal(err)
	}
	saved, _ = GetDownload(entry.ID)
	if saved.CategoryOverride == nil || *saved.CategoryOverride != "" {
		t.Fatal("explicit uncategorized lost")
	}
}

func TestMoveCategoryPreservesDestinationAndSourceOnConflict(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	source := filepath.Join(dir, "file.bin")
	targetDir := filepath.Join(dir, "Videos")
	if err := os.WriteFile(source, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	entry := types.DownloadRecord{ID: "move-test", Status: "completed", DestPath: source}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := MoveCompletedCategory(entry.ID, "Videos", targetDir); err != nil {
		t.Fatal(err)
	}
	saved, _ := GetDownload(entry.ID)
	if saved.DestPath != filepath.Join(targetDir, "file.bin") {
		t.Fatal("path not persisted")
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("source not removed")
	}
	if err := os.WriteFile(source, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := MoveCompletedCategory(entry.ID, "", dir); err == nil {
		t.Fatal("move overwrote existing destination")
	}
	data, _ := os.ReadFile(source)
	if string(data) != "existing" {
		t.Fatal("existing file overwritten")
	}
	saved, _ = GetDownload(entry.ID)
	if saved.DestPath != filepath.Join(targetDir, "file.bin") || *saved.CategoryOverride != "Videos" {
		t.Fatal("failed move changed metadata")
	}
}

func TestCategoryMoveWaitsForCompletionAndCanBeCancelled(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	source := filepath.Join(dir, "file.bin")
	target := filepath.Join(dir, "Videos")
	entry := types.DownloadRecord{ID: "deferred", Status: "downloading", DestPath: source}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := ScheduleCategoryMove(entry.ID, "Videos", target); err != nil {
		t.Fatal(err)
	}
	saved, _ := GetDownload(entry.ID)
	if saved.PendingCategoryMove != target || saved.DestPath != source {
		t.Fatal("pending move changed active path")
	}
	if err := os.WriteFile(source, []byte("complete"), 0600); err != nil {
		t.Fatal(err)
	}
	entry.Status = "paused"
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	saved, _ = GetDownload(entry.ID)
	if saved.PendingCategoryMove != target {
		t.Fatal("pause lost pending move")
	}
	entry.Status = "completed"
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	saved, _ = GetDownload(entry.ID)
	if saved.PendingCategoryMove != "" || saved.DestPath != filepath.Join(target, "file.bin") {
		t.Fatalf("completion did not move: %+v", saved)
	}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	saved, _ = GetDownload(entry.ID)
	if saved.DestPath != filepath.Join(target, "file.bin") {
		t.Fatal("stale completion snapshot overwrote new path")
	}
	entry.ID = "cancelled"
	entry.Status = "queued"
	entry.DestPath = source
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := ScheduleCategoryMove(entry.ID, "Videos", target); err != nil {
		t.Fatal(err)
	}
	if err := SetCategory(entry.ID, ""); err != nil {
		t.Fatal(err)
	}
	saved, _ = GetDownload(entry.ID)
	if saved.PendingCategoryMove != "" {
		t.Fatal("keep location failed to cancel pending move")
	}
}

func TestDeferredCategoryMoveFailureKeepsCompletedFile(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	source := filepath.Join(dir, "file.bin")
	target := filepath.Join(dir, "Videos")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, filepath.Join(target, "file.bin")} {
		if err := os.WriteFile(path, []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entry := types.DownloadRecord{ID: "conflict", Status: "queued", DestPath: source}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := ScheduleCategoryMove(entry.ID, "Videos", target); err != nil {
		t.Fatal(err)
	}
	entry.Status = "completed"
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	saved, _ := GetDownload(entry.ID)
	if saved.Status != "completed" || saved.DestPath != source || saved.CategoryMoveError == "" {
		t.Fatalf("move failure lost file or completion: %+v", saved)
	}
	data, _ := os.ReadFile(source)
	if string(data) != source {
		t.Fatal("source changed")
	}
}

func TestMissingFileMoveDoesNotChangeCategoryEvenAtSamePath(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	entry := types.DownloadRecord{ID: "missing", Status: "completed", DestPath: filepath.Join(dir, "gone.bin")}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := SetCategory(entry.ID, "Videos"); err != nil {
		t.Fatal(err)
	}
	err := MoveCompletedCategory(entry.ID, "Images", dir)
	if err == nil || !strings.Contains(err.Error(), "file missing") {
		t.Fatalf("missing-file error = %v", err)
	}
	saved, _ := GetDownload(entry.ID)
	if *saved.CategoryOverride != "Videos" || saved.DestPath != entry.DestPath {
		t.Fatal("missing-file move changed metadata")
	}
}

func TestCategoryCopyReleasesMasterLockAndReservesOnlyMovingDownload(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprint("deferred=", deferred), func(t *testing.T) {
			dir := setupTestDB(t)
			defer func() { _ = os.RemoveAll(dir) }()
			entry := types.DownloadRecord{ID: uuid.NewString(), Status: "completed", DestPath: filepath.Join(dir, "file.bin")}
			if deferred {
				entry.Status = "paused"
			}
			if err := os.WriteFile(entry.DestPath, []byte("contents"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := AddToMasterList(entry); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(dir, "Videos")
			if deferred {
				if err := ScheduleCategoryMove(entry.ID, "Videos", destination); err != nil {
					t.Fatal(err)
				}
			}
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			result := make(chan error, 1)
			go func() {
				notify := func(moving bool) {
					if moving {
						close(started)
						<-release
					}
				}
				if deferred {
					entry.Status = "completed"
					result <- AddToMasterList(entry, notify)
				} else {
					result <- MoveCompletedCategory(entry.ID, "Videos", destination, notify)
				}
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("copy did not start")
			}
			checked := make(chan error, 1)
			go func() {
				if !IsMoving(entry.ID) {
					checked <- fmt.Errorf("move not exposed")
					return
				}
				saved, err := GetDownload(entry.ID)
				if err != nil || saved == nil || saved.DestPath != entry.DestPath || (deferred && saved.Status == "completed") {
					checked <- fmt.Errorf("state advanced before copy: %+v, %v", saved, err)
					return
				}
				for _, mutate := range []func() error{
					func() error { return SetCategory(entry.ID, "Other") },
					func() error { return UpdateURL(entry.ID, "other") },
					func() error { return UpdateRateLimit(entry.ID, 1) },
					func() error { return DeleteState(entry.ID) },
					func() error { return MoveCompletedCategory(entry.ID, "Other", destination) },
				} {
					if err := mutate(); !errors.Is(err, types.ErrMoving) {
						checked <- fmt.Errorf("mutation while moving: %v", err)
						return
					}
				}
				checked <- AddToMasterList(types.DownloadRecord{ID: "unrelated", Status: "paused"})
			}()
			select {
			case err := <-checked:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("copy holds global master lock")
			}
			unblock()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("move did not finish")
			}
			if IsMoving(entry.ID) {
				t.Fatal("move reservation leaked")
			}
			saved, err := GetDownload(entry.ID)
			if err != nil || saved == nil || saved.DestPath != filepath.Join(destination, "file.bin") || saved.Status != "completed" {
				t.Fatalf("incorrect final state: %+v %v", saved, err)
			}
			if other, err := GetDownload("unrelated"); err != nil || other == nil {
				t.Fatal("move overwrote unrelated record")
			}
			if _, err := os.Stat(entry.DestPath); !os.IsNotExist(err) {
				t.Fatal("source remains after success")
			}
		})
	}
}

func TestCategoryCopyDiscardsDestinationIfRecordChanged(t *testing.T) {
	dir := setupTestDB(t)
	defer func() { _ = os.RemoveAll(dir) }()
	source := filepath.Join(dir, "file.bin")
	destination := filepath.Join(dir, "Videos")
	if err := os.WriteFile(source, []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := AddToMasterList(types.DownloadRecord{ID: "changing", Status: "completed", DestPath: source}); err != nil {
		t.Fatal(err)
	}
	err := MoveCompletedCategory("changing", "Videos", destination, func(moving bool) {
		if !moving {
			return
		}
		// Simulate an independent metadata writer to exercise the final snapshot
		// check, even though normal mutations are rejected by the reservation.
		masterMu.Lock()
		defer masterMu.Unlock()
		list, loadErr := loadMasterListUnlocked()
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		list.Downloads[0].URL = "changed"
		if err := saveMasterListLocked(list); err != nil {
			t.Fatal(err)
		}
	})
	if err == nil || !strings.Contains(err.Error(), "download changed") {
		t.Fatalf("got %v, want record-change error", err)
	}
	saved, err := GetDownload("changing")
	if err != nil || saved.DestPath != source || saved.URL != "changed" {
		t.Fatalf("record overwritten: %+v %v", saved, err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatal("source removed after conflicting write")
	}
	if _, err := os.Stat(filepath.Join(destination, "file.bin")); !os.IsNotExist(err) {
		t.Fatal("copy left behind after conflicting write")
	}
	if IsMoving("changing") {
		t.Fatal("reservation leaked after conflict")
	}
}

func TestHookCompletionCannotUpdateReplacement(t *testing.T) {
	for _, reconfigure := range []bool{false, true} {
		name := "delete"
		if reconfigure {
			name = "reconfigure"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			Configure(filepath.Join(dir, "surge.db"))
			t.Cleanup(CloseDB)
			entry := types.DownloadRecord{ID: "hook-ownership", Status: "completed", DestPath: filepath.Join(dir, "file")}
			if err := AddToMasterList(entry); err != nil {
				t.Fatal(err)
			}
			finish, err := BeginHook(entry.ID, entry.DestPath)
			if err != nil || finish == nil || !HasPendingPostDownloadWork() {
				t.Fatalf("hook was not registered: %v", err)
			}
			if reconfigure {
				Configure(filepath.Join(t.TempDir(), "surge.db"))
			} else if err := DeleteState(entry.ID); err != nil {
				t.Fatal(err)
			}
			if got := GetHookState(entry.ID); got != (HookState{}) {
				t.Fatalf("stale hook state = %+v", got)
			}
			if err := AddToMasterList(entry); err != nil {
				t.Fatal(err)
			}
			finishReplacement, err := BeginHook(entry.ID, entry.DestPath)
			if err != nil || finishReplacement == nil {
				t.Fatalf("replacement hook was not registered: %v", err)
			}
			if finish("old error") {
				t.Fatal("old hook completed into a replacement")
			}
			if !finishReplacement("") || GetHookState(entry.ID) != (HookState{Processed: true}) {
				t.Fatalf("replacement hook state = %+v", GetHookState(entry.ID))
			}
			if HasPendingPostDownloadWork() {
				t.Fatal("settled hooks still marked pending")
			}
		})
	}
}

func TestStateLookupsLeaveHistoryUntouched(t *testing.T) {
	dir := t.TempDir()
	Configure(filepath.Join(dir, "surge.db"))
	t.Cleanup(CloseDB)
	entry := types.DownloadRecord{ID: "read-only-resume", URL: "https://example.test/file", DestPath: filepath.Join(dir, "file"), Status: "paused"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	if err := SaveStateWithOptions(entry.URL, entry.DestPath, &entry, SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	master := getMasterPath()
	wantTime := time.Unix(1600000000, 0)
	if err := os.Chtimes(master, wantTime, wantTime); err != nil {
		t.Fatal(err)
	}
	if state, err := LoadState(entry.URL, entry.DestPath); err != nil || state == nil || state.ID != entry.ID {
		t.Fatalf("saved state = %+v, %v", state, err)
	}
	if state, err := LoadStateByID(entry.ID); err != nil || state == nil || state.ID != entry.ID {
		t.Fatalf("saved state by ID = %+v, %v", state, err)
	}
	info, err := os.Stat(master)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(wantTime) {
		t.Fatalf("read rewrote history: mtime %v", info.ModTime())
	}
}
