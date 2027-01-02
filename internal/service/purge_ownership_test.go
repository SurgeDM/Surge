package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
)

func writePurgeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requirePurgeFileContent(t *testing.T, path, expected string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != expected {
		t.Fatalf("%s content = %q, %v; want %q", path, data, err, expected)
	}
}

func requirePurgePathMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s still exists or could not be stat'ed: %v", path, err)
	}
}

func seedPurgeRecord(t *testing.T, id, destPath, status string) {
	t.Helper()
	if err := store.AddToMasterList(types.DownloadRecord{
		ID:       id,
		URL:      "https://example.com/" + filepath.Base(destPath),
		DestPath: destPath,
		Filename: filepath.Base(destPath),
		Status:   status,
	}); err != nil {
		t.Fatalf("AddToMasterList: %v", err)
	}
}

func TestLocalDownloadServicePurgePreservesUnownedFinalFile(t *testing.T) {
	for _, status := range []string{"downloading", "queued", "paused", "error"} {
		t.Run(status, func(t *testing.T) {
			svc, ts, tmpDir, _ := setupTestService(t)
			defer ts.Close()
			t.Cleanup(func() { _ = svc.Shutdown() })

			id := "purge-preserve-" + status
			destPath := filepath.Join(tmpDir, "existing.bin")
			surgePath := destPath + types.IncompleteSuffix
			writePurgeTestFile(t, destPath, "user-original")
			writePurgeTestFile(t, surgePath, "partial-download")
			seedPurgeRecord(t, id, destPath, status)

			if err := svc.Purge(id); err != nil {
				t.Fatalf("Purge: %v", err)
			}
			requirePurgeFileContent(t, destPath, "user-original")
			requirePurgePathMissing(t, surgePath)
		})
	}
}

func TestLocalDownloadServicePurgeDeletesOwnedCompletedArtifact(t *testing.T) {
	svc, ts, tmpDir, _ := setupTestService(t)
	defer ts.Close()
	t.Cleanup(func() { _ = svc.Shutdown() })

	const id = "purge-complete"
	destPath := filepath.Join(tmpDir, "done.bin")
	surgePath := destPath + types.IncompleteSuffix
	writePurgeTestFile(t, destPath, "completed-data")
	writePurgeTestFile(t, surgePath, "publication-residue")
	seedPurgeRecord(t, id, destPath, "completed")

	if err := svc.Purge(id); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	requirePurgePathMissing(t, destPath)
	requirePurgePathMissing(t, surgePath)
}

func TestLocalDownloadServicePurgeRetriesCompletedCleanup(t *testing.T) {
	for _, blocked := range []string{"artifact", "partial"} {
		t.Run(blocked, func(t *testing.T) {
			svc, ts, dir, _ := setupTestService(t)
			defer ts.Close()
			t.Cleanup(func() { _ = svc.Shutdown() })

			const id = "retry-completed-purge"
			destPath := filepath.Join(dir, "done.bin")
			partial := destPath + types.IncompleteSuffix
			blockedPath, other := destPath, partial
			if blocked == "partial" {
				blockedPath, other = partial, destPath
			}
			if err := os.Mkdir(blockedPath, 0700); err != nil {
				t.Fatal(err)
			}
			blocker := filepath.Join(blockedPath, "blocker")
			writePurgeTestFile(t, blocker, "blocks unlink")
			writePurgeTestFile(t, other, "download data")
			seedPurgeRecord(t, id, destPath, "completed")

			if err := svc.Purge(id); err == nil {
				t.Fatal("purge reported success while a file remained")
			}
			if status, err := svc.GetStatus(id); err != nil || status.Phase != types.PhasePurgeCleanup {
				t.Fatalf("purge retry not discoverable: %+v, %v", status, err)
			}
			if err := svc.Delete(id); err == nil {
				t.Fatal("plain delete accepted a pending purge")
			}
			requirePurgeFileContent(t, blocker, "blocks unlink")
			if blocked == "partial" {
				requirePurgePathMissing(t, destPath)
				writePurgeTestFile(t, destPath, "replacement")
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if err := svc.Purge(id); err != nil {
				t.Fatalf("Purge retry: %v", err)
			}
			requirePurgePathMissing(t, partial)
			if blocked == "partial" {
				requirePurgeFileContent(t, destPath, "replacement")
			} else {
				requirePurgePathMissing(t, destPath)
			}
			if status, err := svc.GetStatus(id); err == nil {
				t.Fatalf("retained status after purge: %+v", status)
			}
		})
	}
}
