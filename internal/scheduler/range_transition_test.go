package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestProbe206ThenTransfer200RestartsSafely(t *testing.T) {
	for _, mode := range []string{"fresh", "partial-progress", "resume", "matching-etag"} {
		t.Run(mode, func(t *testing.T) {
			testutil.SetupStateDB(t)
			dir := t.TempDir()
			payload := bytes.Repeat([]byte("range-transition-content\n"), 32768)
			size := int64(len(payload))
			state := progress.New("transition-"+mode, size)
			var fullGets, progressBeforeFallback atomic.Int64
			server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rng := r.Header.Get("Range")
				if mode == "matching-etag" {
					w.Header().Set("ETag", `"stable"`)
					if rng != "" && rng != "bytes=0-0" && r.Header.Get("If-Range") != `"stable"` {
						t.Error("missing pinned If-Range")
					}
				}
				if rng == "bytes=0-0" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", size))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(payload[:1])
					return
				}
				if mode == "partial-progress" && rng != "" {
					var start, end int64
					_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
					if start == 0 {
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(payload[start : end+1])
						return
					}
					for state.Bytes.Downloaded.Load() == 0 {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(time.Millisecond):
						}
					}
					progressBeforeFallback.Store(state.Bytes.Downloaded.Load())
				}
				if rng == "" {
					fullGets.Add(1)
				}
				// Vendor headers must not change ordinary HTTP fallback behavior.
				w.Header().Set("Server", "cloudflare")
				w.Header().Set("Cf-Mitigated", "challenge")
				w.Header().Set("Content-Length", fmt.Sprint(size))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			metadata, err := probe.ProbeServer(ctx, server.URL+"/file.bin", "", nil)
			if err != nil || !metadata.SupportsRange || metadata.FileSize != size {
				t.Fatalf("probe metadata=%+v err=%v", metadata, err)
			}
			path := filepath.Join(dir, "file.bin")
			cfg := types.DownloadRecord{
				ID: "transition-" + mode, URL: server.URL + "/file.bin", Filename: "file.bin",
				OutputPath: dir, DestPath: path, TotalSize: size, SupportsRange: metadata.SupportsRange,
				ProgressState: state, Runtime: &types.RuntimeConfig{Workers: 2, MaxConnectionsPerDownload: 2, MinChunkSize: 32768},
			}
			cfg.Validators.Pin(cfg.URL, metadata.Validator)
			initial := []byte(nil)
			if mode == "resume" {
				initial = append(bytes.Clone(payload[:size/2]), bytes.Repeat([]byte("x"), int(size/2))...)
				cfg.IsResume = true
				cfg.Downloaded = size / 2
				cfg.Tasks = []types.Task{{Offset: size / 2, Length: size / 2}}
			}
			if err := os.WriteFile(path+types.IncompleteSuffix, initial, 0600); err != nil {
				t.Fatal(err)
			}
			cfg.Status = "queued"
			if err := store.AddToMasterList(cfg); err != nil {
				t.Fatal(err)
			}
			if mode == "resume" {
				if err := store.SaveStateWithOptions(cfg.URL, path, &cfg, store.SaveStateOptions{SkipFileHash: true}); err != nil {
					t.Fatal(err)
				}
			}
			if err := RunDownload(ctx, &cfg); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path + types.IncompleteSuffix)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("fallback file mismatch: %v", err)
			}
			if cfg.SupportsRange || fullGets.Load() != 1 || state.Bytes.Downloaded.Load() != size {
				t.Fatalf("range=%v full GETs=%d downloaded=%d", cfg.SupportsRange, fullGets.Load(), state.Bytes.Downloaded.Load())
			}
			if mode == "partial-progress" && progressBeforeFallback.Load() == 0 {
				t.Fatal("test did not exercise fallback after partial progress")
			}
			if mode == "resume" || mode == "partial-progress" {
				checkpoint, err := store.LoadState(cfg.URL, path)
				if err != nil || checkpoint == nil || len(checkpoint.Tasks) != 0 || len(checkpoint.ChunkBitmap) != 0 || checkpoint.Downloaded != 0 {
					t.Fatalf("stale range checkpoint survived fallback: %+v err=%v", checkpoint, err)
				}
			}
			if cfg.IsResume || len(cfg.Tasks) != 0 || state.TakePendingResumeState() != nil {
				t.Fatal("in-memory range checkpoint survived fallback")
			}
		})
	}
}

func TestRangeFallbackPreservesWorkingBytesOnCheckpointFailure(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	path := filepath.Join(dir, "file")
	cfg := types.DownloadRecord{
		ID: "range-failure", URL: "https://example.com/file", DestPath: path, Status: "paused",
		SupportsRange: true, IsResume: true, Downloaded: 4, Tasks: []types.Task{{Offset: 4, Length: 4}},
	}
	testutil.SeedMasterList(t, cfg)
	if err := store.SaveStateWithOptions(cfg.URL, path, &cfg, store.SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	work := path + types.IncompleteSuffix
	if err := os.WriteFile(work, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "details", cfg.ID+".gob"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := resetForSingle(&cfg, path); err == nil {
		t.Fatal("ignored unreadable checkpoint")
	}
	if data, err := os.ReadFile(work); err != nil || string(data) != "data" {
		t.Fatalf("working bytes after failed invalidation: %q, %v", data, err)
	}
	if !cfg.SupportsRange || !cfg.IsResume || len(cfg.Tasks) != 1 || cfg.Downloaded != 4 {
		t.Fatal("failed fallback discarded the current range state")
	}
}

func TestRangeFallbackKeepsAcceptedPause(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	path := filepath.Join(dir, "file")
	state := progress.New("fallback-pause", 8)
	state.Bytes.Downloaded.Store(4)
	state.Bytes.VerifiedProgress.Store(4)
	cfg := types.DownloadRecord{
		ID: "fallback-pause", URL: "https://example.com/file", DestPath: path,
		SupportsRange: true, Downloaded: 4, Tasks: []types.Task{{Offset: 4, Length: 4}},
		ProgressState: state,
	}
	testutil.SeedMasterList(t, cfg)
	if err := store.SaveStateWithOptions(cfg.URL, path, &cfg, store.SaveStateOptions{SkipFileHash: true}); err != nil {
		t.Fatal(err)
	}
	state.SetPendingResumeState(&cfg)
	if err := os.WriteFile(path+types.IncompleteSuffix, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	// The range attempt has exited and fallback has begun. Accept the pause
	// before the checkpoint reset commits, without racing a filesystem timer.
	pool := newTestSchedulerWithoutWorkers(map[string]types.DownloadRecord{cfg.ID: cfg})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.downloads[cfg.ID].cancel = cancel
	if !pool.Pause(cfg.ID).Found || ctx.Err() != context.Canceled {
		t.Fatal("pause did not cancel the current attempt")
	}
	if err := resetForSingle(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if !state.IsPaused() || !state.IsPausing() {
		t.Fatal("fallback cleared the pause before the worker could publish it")
	}
	if state.Bytes.Downloaded.Load() != 0 || state.Bytes.VerifiedProgress.Load() != 0 || state.TakePendingResumeState() != nil {
		t.Fatal("fallback retained discarded range progress")
	}
	if pool.ExtractPausedConfig(cfg.ID) != nil {
		t.Fatal("resume overtook pause publication")
	}
}

func TestPinnedRangeRejectsChangedSource(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusPartialContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			testutil.SetupStateDB(t)
			dir := t.TempDir()
			const tag = `"v1"`
			var requests atomic.Int32
			server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-0" {
					w.Header().Set("ETag", tag)
					w.Header().Set("Content-Range", "bytes 0-0/4")
					w.WriteHeader(206)
					_, _ = w.Write([]byte("s"))
					return
				}
				requests.Add(1)
				if r.Header.Get("If-Range") != tag || r.Header.Get("Range") != "bytes=0-3" {
					t.Errorf("unexpected headers %v", r.Header)
				}
				w.Header().Set("ETag", `"v2"`)
				if status == 206 {
					w.Header().Set("Content-Range", "bytes 0-3/4")
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte("oops"))
			}))
			defer server.Close()
			meta, err := probe.ProbeServer(t.Context(), server.URL, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg := types.DownloadRecord{ID: "pinned", URL: server.URL, Filename: "file", OutputPath: dir, TotalSize: 4, SupportsRange: true, ProgressState: progress.New("pinned", 4), Headers: map[string]string{"If-Range": "ignored"}}
			cfg.Validators.Pin(server.URL, meta.Validator)
			cfg.Validators.Pin(server.URL, types.HTTPValidator{IfRange: `"v2"`})
			path := filepath.Join(dir, "file") + types.IncompleteSuffix
			if err := os.WriteFile(path, []byte("safe"), 0600); err != nil {
				t.Fatal(err)
			}
			err = RunDownload(t.Context(), &cfg)
			if !errors.Is(err, types.ErrFileIdentityChanged) || shouldRetryFailedDownload(false, err, 0) || requests.Load() != 1 {
				t.Fatalf("requests=%d err=%v", requests.Load(), err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "safe" {
				t.Fatalf("file=%q err=%v", got, err)
			}
		})
	}
}

func TestRejectDifferentSizeMirrorBeforeDispatch(t *testing.T) {
	testutil.SetupStateDB(t)
	dir := t.TempDir()
	primary := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("safe"))
	}))
	defer primary.Close()
	var probes atomic.Int32
	mirror := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Error("mismatched mirror received a worker request")
		}
		probes.Add(1)
		w.Header().Set("ETag", `"other"`)
		w.Header().Set("Content-Range", "bytes 0-0/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	defer mirror.Close()
	state := progress.New("mirror-size", 4)
	cfg := types.DownloadRecord{
		ID: "mirror-size", URL: primary.URL, Mirrors: []string{mirror.URL},
		Filename: "file", OutputPath: dir, TotalSize: 4, SupportsRange: true,
		ProgressState: state,
		Artifact:      types.ArtifactPolicy{ExpectedSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("safe")))},
	}
	if err := os.WriteFile(filepath.Join(dir, "file")+types.IncompleteSuffix, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := RunDownload(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	mirrors := state.GetMirrors()
	if probes.Load() != 1 || len(mirrors) != 2 || mirrors[1].Active || !mirrors[1].Error || cfg.Validators[mirror.URL].IfRange != "" {
		t.Fatalf("probes=%d mirrors=%+v validators=%v", probes.Load(), mirrors, cfg.Validators)
	}
}
