package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestInterruptedTransferProbesBeforeChoosingStrategy(t *testing.T) {
	const size = 4 << 20
	for _, tt := range []struct {
		name         string
		size         int
		rangeSupport bool
		partial      bool
		rejectWorker bool
	}{
		{"range rejected after retry", size, true, true, true},
		{"before first checkpoint", size, true, false, false},
		{"new size", size + 1, true, true, false},
		{"no longer supports ranges", size, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := testutil.SetupStateDB(t)
			dest := filepath.Join(dir, "file")
			path := dest + types.IncompleteSuffix
			if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			var ranges atomic.Int32
			server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !tt.rangeSupport {
					w.Header().Set("Content-Length", fmt.Sprint(tt.size))
					w.WriteHeader(http.StatusOK)
					return
				}
				var start, end int
				if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
					http.Error(w, "range required", http.StatusBadRequest)
					return
				}
				if end > start {
					ranges.Add(1)
					if tt.rejectWorker {
						w.WriteHeader(http.StatusOK)
						return
					}
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, tt.size))
				w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, end-start+1))
			}))
			defer server.Close()
			cfg := types.DownloadRecord{
				ID: "interrupted", URL: server.URL, DestPath: dest, Filename: "file", TotalSize: size,
				IsResume: true, ErrorCode: types.Interrupted, ProgressState: progress.New("interrupted", size),
				Runtime: &types.RuntimeConfig{Workers: 2, MinChunkSize: 1 << 20},
			}
			if tt.partial {
				cfg.Tasks = []types.Task{{Offset: 4, Length: size - 4}}
			}
			if tt.rejectWorker {
				cfg.Status = "downloading"
				cfg.Downloaded = 4
				testutil.SeedMasterList(t, types.DownloadRecord{ID: cfg.ID, URL: cfg.URL, DestPath: dest, Status: "error"})
				if err := store.SaveCheckpoint(t.Context(), &cfg); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, size); err != nil {
					t.Fatal(err)
				}

				// A failed attempt replaces the history error code. Rebuild
				// the second request from the actual detail left by the worker.
				for attempt := 1; attempt <= 2; attempt++ {
					before := ranges.Load()
					if err := RunDownload(t.Context(), &cfg); !errors.Is(err, types.ErrRangeUnsupported) || ranges.Load() == before {
						t.Fatalf("attempt %d: expected worker rejection, got %v", attempt, err)
					}
					saved, err := store.LoadStateByID(cfg.ID)
					if err != nil || saved == nil || !saved.IsRecoveryCheckpoint() || len(saved.Tasks) == 0 || saved.Downloaded != 4 {
						t.Fatalf("attempt %d lost the recovery marker or saved ranges: %v", attempt, err)
					}
					data, err := testutil.ReadFileChunk(path, 0, 4)
					if err != nil || string(data) != "keep" {
						t.Fatalf("attempt %d damaged saved bytes: %v", attempt, err)
					}
					cfg.Status, cfg.ErrorCode = saved.Status, ""
					cfg.Tasks = saved.Tasks
					cfg.ProgressState = progress.New(cfg.ID, size)
				}
				return
			}
			err := RunDownload(context.Background(), &cfg)
			if tt.partial {
				if err == nil {
					t.Fatal("reused partial download with incompatible source")
				}
				if got, readErr := os.ReadFile(path); readErr != nil || len(got) < 4 || string(got[:4]) != "keep" {
					t.Fatalf("lost working file: %v", readErr)
				}
			} else if err != nil || !cfg.SupportsRange || ranges.Load() < 2 {
				t.Fatalf("parallel restart: range=%v, requests=%d, err=%v", cfg.SupportsRange, ranges.Load(), err)
			}
		})
	}
}

func TestInterruptedVerificationUsesLocalBytes(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "payload")
	if err := os.WriteFile(dest+types.IncompleteSuffix, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := types.DownloadRecord{
		ID: "verifying", DestPath: dest, TotalSize: 3, IsResume: true, Status: "verifying", ErrorCode: types.Interrupted,
		ProgressState: progress.New("verifying", 3),
		Artifact:      types.ArtifactPolicy{ExpectedSHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}
	if err := RunDownload(context.Background(), &cfg); err != nil || cfg.Artifact.Verification != "verified" {
		t.Fatalf("verification = %+v, %v", cfg.Artifact, err)
	}
}

func TestVerifyOnlyRechecksWorkingFile(t *testing.T) {
	for _, change := range []string{"truncated", "missing", "directory"} {
		t.Run(change, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "payload")
			path := dest + types.IncompleteSuffix
			// An unrelated destination must never substitute for the partial.
			if err := os.WriteFile(dest, []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "truncated":
				if err := os.WriteFile(path, []byte("a"), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			cfg := types.DownloadRecord{ID: "job", DestPath: dest, TotalSize: 3, IsResume: true, Status: "verifying"}
			if err := RunDownload(context.Background(), &cfg); err == nil || cfg.TotalSize != 3 {
				t.Fatalf("accepted changed working file: size=%d err=%v", cfg.TotalSize, err)
			}
		})
	}
}

func TestDigestMismatchRetiresVerificationCheckpoint(t *testing.T) {
	dest := filepath.Join(testutil.SetupStateDB(t), "payload")
	cfg := types.DownloadRecord{
		ID: "job", URL: "https://example.org/file", DestPath: dest, TotalSize: 3, Downloaded: 3,
		IsResume: true, Status: "verifying", Artifact: types.ArtifactPolicy{ExpectedSHA256: "0000000000000000000000000000000000000000000000000000000000000000"},
	}
	testutil.SeedMasterList(t, cfg)
	if err := os.WriteFile(dest+types.IncompleteSuffix, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCheckpoint(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunDownload(ctx, &cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted verification: %v", err)
	}
	saved, err := store.LoadStateByID(cfg.ID)
	if err != nil || saved == nil || saved.Status != "verifying" {
		t.Fatalf("interrupted verification lost its checkpoint: %v", err)
	}
	if err := RunDownload(context.Background(), &cfg); !errors.Is(err, types.ErrIntegrityMismatch) {
		t.Fatalf("unexpected verification outcome: %v", err)
	}
	saved, err = store.LoadStateByID(cfg.ID)
	if err != nil || saved == nil || saved.IsRecoveryCheckpoint() || saved.Downloaded != 0 || len(saved.Tasks) > 0 {
		t.Fatalf("rejected bytes remain resumable: %+v, %v", saved, err)
	}
}

// A crash just after resume can leave the previous pause snapshot on disk.
func TestInterruptedPauseSurvivesFailedProbe(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	var requests atomic.Int32
	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", "8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("replaced"))
	}))
	defer server.Close()

	job := types.DownloadRecord{
		ID: "resume", URL: server.URL, DestPath: filepath.Join(dir, "file"), Filename: "file",
		TotalSize: 8, Downloaded: 4, Tasks: []types.Task{{Offset: 4, Length: 4}},
	}
	path := job.DestPath + types.IncompleteSuffix
	if err := os.WriteFile(path, []byte("keep...."), 0600); err != nil {
		t.Fatal(err)
	}
	testutil.SeedMasterList(t, types.DownloadRecord{ID: job.ID, URL: job.URL, DestPath: job.DestPath, Status: "downloading"})
	if err := store.SaveState(job.URL, job.DestPath, &job); err != nil {
		t.Fatal(err)
	}
	if n, err := store.NormalizeStaleDownloads(); err != nil || n != 1 {
		t.Fatalf("normalize: %d, %v", n, err)
	}

	// Only the first attempt has the interruption code in history.
	for _, code := range []string{types.Interrupted, ""} {
		cfg, err := store.LoadStateByID(job.ID)
		if err != nil || cfg == nil {
			t.Fatalf("load snapshot: %v", err)
		}
		cfg.IsResume, cfg.SupportsRange, cfg.ErrorCode = true, true, code
		cfg.ProgressState = progress.New(job.ID, job.TotalSize)
		cfg.Runtime = &types.RuntimeConfig{Workers: 2, MinChunkSize: 1 << 20}
		before := requests.Load()
		if err := RunDownload(t.Context(), cfg); err == nil || requests.Load() == before {
			t.Fatalf("expected range probe rejection with history code %q, got %v", code, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep...." {
			t.Fatalf("working file changed: %q, %v", data, err)
		}
	}
}
