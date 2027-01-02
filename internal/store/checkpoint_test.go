package store

import (
	"context"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
)

func TestRecoverInterruptedDownload(t *testing.T) {
	for _, scenario := range []string{"partial", "before first checkpoint", "corrupt", "short file", "missing file", "verifying", "published", "unrelated destination"} {
		t.Run(scenario, func(t *testing.T) {
			dir := setupTestDB(t)
			dest := filepath.Join(dir, "job")
			working := dest + types.IncompleteSuffix
			record := types.DownloadRecord{
				ID: "recovery", URL: "https://example.org/file", DestPath: dest, Filename: "job", TotalSize: 3, Status: "downloading",
			}
			if scenario == "published" || scenario == "unrelated destination" {
				record.Artifact.ExpectedSHA256 = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
			}
			if err := AddToMasterList(record); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(working, []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			record.Tasks = []types.Task{{Offset: 1, Length: 1}}
			record.Downloaded = 2
			record.Elapsed = int64(7 * time.Second)
			record.Mirrors = []string{}
			if scenario == "verifying" || scenario == "published" || scenario == "unrelated destination" {
				record.Status = "verifying"
				record.Tasks = nil
				record.Downloaded = 3
			}
			if scenario != "before first checkpoint" {
				if err := SaveCheckpoint(t.Context(), &record); err != nil {
					t.Fatal(err)
				}
			}
			wantStatus, wantBytes := "paused", record.Downloaded
			switch scenario {
			case "before first checkpoint":
				wantBytes = 0
			case "corrupt":
				path, err := getDetailPath(dir, record.ID)
				if err != nil {
					t.Fatal(err)
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				var detail DetailState
				err = gob.NewDecoder(f).Decode(&detail)
				_ = f.Close()
				if err != nil {
					t.Fatal(err)
				}
				// A plausible but different range must fail checksum verification.
				detail.State.Tasks[0].Offset = 2
				if err := atomicWrite(path, detail); err != nil {
					t.Fatal(err)
				}
				// A URL refresh must not repair an invalid checksum.
				if err := UpdateURL(record.ID, "https://example.org/new"); err == nil {
					t.Fatal("accepted a corrupt checkpoint during URL replacement")
				}
				entry, err := GetDownload(record.ID)
				if err != nil || entry == nil || entry.URL != record.URL {
					t.Fatalf("failed replacement changed history: %v", err)
				}
				wantStatus, wantBytes = "error", 0
			case "short file":
				if err := os.Truncate(working, 1); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantBytes = "error", 0
			case "missing file":
				if err := os.Remove(working); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantBytes = "error", 0
			case "published", "unrelated destination":
				if err := os.Rename(working, dest); err != nil {
					t.Fatal(err)
				}
				wantStatus = "completed"
				if scenario == "unrelated destination" {
					if err := os.WriteFile(dest, []byte("xyz"), 0600); err != nil {
						t.Fatal(err)
					}
					wantStatus, wantBytes = "error", 0
				}
			}
			if n, err := NormalizeStaleDownloads(); n != 1 || err != nil {
				t.Fatalf("normalize: %d, %v", n, err)
			}
			if n, err := ValidateIntegrity(); n != 0 || err != nil {
				t.Fatalf("unexpected startup cleanup: %d, %v", n, err)
			}
			got, err := GetDownload(record.ID)
			if err != nil || got == nil || got.Status != wantStatus || got.Downloaded != wantBytes {
				t.Fatalf("recovery = %+v, %v, want %s at %d", got, err, wantStatus, wantBytes)
			}
			if wantStatus == "paused" && got.ErrorCode != types.Interrupted {
				t.Fatal("interruption lost")
			}
			if n, err := NormalizeStaleDownloads(); n != 0 || err != nil {
				t.Fatalf("second startup: %d, %v", n, err)
			}
		})
	}
}

func TestUpdateURLPreservesInterruptedCheckpoint(t *testing.T) {
	for _, status := range []string{"downloading", "error", "paused"} {
		t.Run(status, func(t *testing.T) { testCheckpointURLUpdate(t, status) })
	}
}

func testCheckpointURLUpdate(t *testing.T, status string) {
	dir := setupTestDB(t)
	const replacement = "https://example.org/file?token=fresh"
	job := types.DownloadRecord{
		ID: "renew", URL: "https://example.org/file?token=expired", DestPath: filepath.Join(dir, "file"),
		Status: status, TotalSize: 8,
	}
	if err := AddToMasterList(job); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(job.DestPath+types.IncompleteSuffix, []byte("keep...."), 0600); err != nil {
		t.Fatal(err)
	}
	job.Status = "downloading"
	job.Downloaded = 4
	job.Tasks = []types.Task{{Offset: 4, Length: 4}}
	if status == "paused" {
		job.Status = "verifying"
		job.Downloaded = job.TotalSize
		job.Tasks = nil
	}
	if err := SaveCheckpoint(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	if _, err := NormalizeStaleDownloads(); err != nil {
		t.Fatal(err)
	}
	entry, err := GetDownload(job.ID)
	if err != nil || entry == nil {
		t.Fatalf("load history: %v", err)
	}

	// Simulate a process exit between the detail rename and history commit.
	path, err := getDetailPath(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := readDetail(path, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := detail.withURL(replacement, URLHash(job.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(path, staged); err != nil {
		t.Fatal(err)
	}
	if _, err := NormalizeStaleDownloads(); err != nil {
		t.Fatal(err)
	}
	original, err := LoadStateByID(job.ID)
	if err != nil || original == nil || original.URL != job.URL || original.URLHash != URLHash(job.URL) ||
		original.Downloaded != job.Downloaded || original.Status != job.Status || !slices.Equal(original.Tasks, job.Tasks) {
		t.Fatalf("uncommitted replacement survived startup: %v", err)
	}

	got, err := GetDownload(job.ID)
	if err != nil || got == nil || got.Status != entry.Status || got.ErrorCode != entry.ErrorCode {
		t.Fatalf("history changed during reconciliation: %+v, %v", got, err)
	}
	if err := UpdateURL(job.ID, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := NormalizeStaleDownloads(); err != nil {
		t.Fatal(err)
	}
	entry, err = GetDownload(job.ID)
	if err != nil || entry == nil || entry.URL != replacement || entry.URLHash != URLHash(replacement) {
		t.Fatalf("history URL was not updated: %v", err)
	}
	saved, err := LoadStateByID(job.ID)
	if err != nil || saved == nil || saved.URL != replacement || saved.URLHash != entry.URLHash ||
		!slices.Equal(saved.Tasks, job.Tasks) || saved.Status != job.Status {
		t.Fatalf("replacement lost checkpoint identity or coverage: %v", err)
	}
	if err := ValidateRecovery(entry, saved); err != nil {
		t.Fatal(err)
	}
	saved.DestPath += ".other"
	if err := ValidateRecovery(entry, saved); err == nil {
		t.Fatal("accepted another destination after URL replacement")
	}
}

func TestCanceledCheckpointCannotReclaimRemovedID(t *testing.T) {
	dir := setupTestDB(t)
	job := types.DownloadRecord{ID: "reuse", URL: "https://example.org/file", DestPath: filepath.Join(dir, "a"), Status: "downloading", TotalSize: 8}
	if err := AddToMasterList(job); err != nil {
		t.Fatal(err)
	}
	path, err := getDetailPath(dir, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The old writer is blocked after staging, while cancellation and
	// removal finish and a replacement can claim the same ID.
	tmp, err := prepareWrite(path, DetailState{Version: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(tmp) }()
	cancel()
	if err := DeleteState(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := commitCheckpoint(ctx, dir, job.ID, tmp, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("removed download accepted staged write: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("removed detail recreated: %v", err)
	}
	if err := AddToMasterList(job); err != nil {
		t.Fatal(err)
	}
	job.Downloaded = 1
	job.Tasks = []types.Task{{Offset: 1, Length: 7}}
	if err := SaveCheckpoint(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	if err := commitCheckpoint(ctx, dir, job.ID, tmp, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale write committed over replacement: %v", err)
	}
	saved, err := LoadStateByID(job.ID)
	if err != nil || saved == nil || saved.Downloaded != 1 {
		t.Fatalf("lost replacement: %+v %v", saved, err)
	}
}
