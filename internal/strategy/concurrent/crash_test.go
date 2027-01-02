package concurrent

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

// The child must die inside Download. A cancellation or pause would run
// cleanup handlers and could hide a missing periodic checkpoint.
func TestCrashRecovery(t *testing.T) {
	const size = 16 << 20
	const id = "crash-test"
	if dir := os.Getenv("SURGE_CRASH_TEST_DIR"); dir != "" {
		store.Configure(filepath.Join(dir, "surge.db"))
		d := NewConcurrentDownloader(id, nil, progress.New(id, size), &types.RuntimeConfig{Workers: 2})
		t.Fatal(d.Download(context.Background(), os.Getenv("SURGE_CRASH_TEST_URL"), nil, nil, filepath.Join(dir, "partial"), size))
	}

	dir := testutil.SetupStateDB(t)
	path := filepath.Join(dir, "partial")
	if err := os.WriteFile(path+types.IncompleteSuffix, nil, 0600); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*37 + i/4096)
	}
	var mu sync.Mutex
	var recovery *types.DownloadRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= size {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		mu.Lock()
		saved := recovery
		mu.Unlock()
		if saved != nil {
			covered := false
			for _, gap := range saved.Tasks {
				if start >= gap.Offset && end < gap.Offset+gap.Length {
					covered = true
					break
				}
			}
			if !covered {
				t.Errorf("request %d-%d re-read saved data, gaps %v", start, end, saved.Tasks)
			}
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		if saved == nil {
			// Leave a hole in each worker's task while the timer fires.
			_, _ = w.Write(payload[start:min(end+1, start+(3<<20))])
			w.(http.Flusher).Flush()
			<-req.Context().Done()
			return
		}
		_, _ = w.Write(payload[start : end+1])
	}))
	defer server.Close()
	testutil.SeedMasterList(t, types.DownloadRecord{ID: id, URL: server.URL, DestPath: path, Filename: "partial", TotalSize: size, Status: "downloading"})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashRecovery$")
	child.Env = append(os.Environ(), "SURGE_CRASH_TEST_DIR="+dir, "SURGE_CRASH_TEST_URL="+server.URL)
	var logs bytes.Buffer
	child.Stdout, child.Stderr = &logs, &logs
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		saved, err := store.LoadStateByID(id)
		if err == nil && saved != nil && saved.Downloaded > 0 {
			break
		}
		if ctx.Err() != nil {
			_ = child.Wait()
			t.Fatalf("timed out waiting for checkpoint: %v, %s", err, logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("download exited before forced termination")
	}
	if n, err := store.NormalizeStaleDownloads(); n != 1 || err != nil {
		t.Fatalf("startup: %d, %v", n, err)
	}
	saved, err := store.LoadStateByID(id)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.GetDownload(id)
	if err != nil || job == nil || job.Status != "paused" || job.ErrorCode != types.Interrupted || job.Downloaded != saved.Downloaded || job.Downloaded == 0 {
		t.Fatalf("recovered job = %+v, %v", job, err)
	}
	mu.Lock()
	recovery = saved
	mu.Unlock()
	d := NewConcurrentDownloader(id, nil, progress.New(id, size), &types.RuntimeConfig{Workers: 3})
	if err := d.Download(ctx, server.URL, nil, nil, path, size); err != nil {
		t.Fatal(err)
	}
	final, err := store.LoadStateByID(id)
	if err != nil || final == nil || final.Status != "verifying" || final.Downloaded != size || len(final.Tasks) > 0 {
		t.Fatalf("handoff to verification: %+v, %v", final, err)
	}
	got, err := os.ReadFile(path + types.IncompleteSuffix)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed bytes differ: %v", err)
	}
}
