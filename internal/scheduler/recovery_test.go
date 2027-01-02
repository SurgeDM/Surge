package scheduler

import (
	"context"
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
				cfg.ErrorCode = ""
				cfg.Status = "downloading"
				cfg.Downloaded = 4
				testutil.SeedMasterList(t, types.DownloadRecord{ID: cfg.ID, URL: cfg.URL, DestPath: dest, Status: "error"})
				if err := store.SaveCheckpoint(t.Context(), &cfg); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, size); err != nil {
					t.Fatal(err)
				}
			}
			err := RunDownload(context.Background(), &cfg)
			if tt.partial {
				if err == nil {
					t.Fatal("reused partial download with incompatible source")
				}
				if tt.rejectWorker && ranges.Load() == 0 {
					t.Fatal("expected a worker request after the retry probe")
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
