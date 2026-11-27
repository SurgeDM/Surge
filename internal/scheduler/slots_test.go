package scheduler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestSlowTransferLetsQueuedDownloadStart(t *testing.T) {
	started := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const initialBytes = 32 << 20
		w.Header().Set("Content-Length", strconv.Itoa(initialBytes+64*1024))
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/slow" {
			_, _ = w.Write(make([]byte, initialBytes))
		}
		w.(http.Flusher).Flush()
		started <- r.URL.Path
		<-r.Context().Done()
	}))
	defer server.Close()

	pool := New(make(chan types.DownloadEvent, 16), 1)
	pool.SetSlowDownloadExemption(200, 5)
	defer pool.GracefulShutdown()
	dir := t.TempDir()
	for _, id := range []string{"slow", "next"} {
		filename := id + ".bin"
		if err := os.WriteFile(filepath.Join(dir, filename)+types.IncompleteSuffix, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if !pool.Add(types.DownloadRecord{
			ID: id, URL: server.URL + "/" + id, OutputPath: dir, Filename: filename,
			ProgressState: progress.New(id, 0),
		}) {
			t.Fatalf("could not queue %s", id)
		}
	}

	for _, want := range []string{"/slow", "/next"} {
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("started %s, want %s", got, want)
			}
		case <-time.After(12 * time.Second):
			t.Fatalf("%s did not start, slow status: %+v", want, pool.GetStatus("slow"))
		}
		if want == "/slow" {
			status := pool.GetStatus("next")
			if status == nil || status.Status != "queued" {
				t.Fatalf("next should wait until the slow transfer is sampled, got %+v", status)
			}
		}
	}
	if status := pool.GetStatus("slow"); status == nil || status.Status != "downloading" {
		t.Fatalf("slow transfer should still be downloading, got %+v", status)
	}
}

func TestTransferSlotRecoveryAndCompletion(t *testing.T) {
	pool := newTestSchedulerWithoutWorkers(nil)
	state := progress.New("download", 10<<20)
	start := time.Now()
	active := &activeDownload{
		config:    types.DownloadRecord{ProgressState: state},
		sampledAt: start,
	}
	active.running.Store(true)
	pool.downloads["download"] = active
	pool.setTransferSlotLocked(active, true)

	pool.SetSlowDownloadExemption(200, 5)
	state.Bytes.Downloaded.Store(1024)
	pool.updateTransferSlotsLocked(start.Add(transferSampleInterval))
	if pool.occupiedSlots != 1 {
		t.Fatal("slow transfer before the final percentage should still count")
	}

	state.Bytes.VerifiedProgress.Store(state.Bytes.TotalSize.Load() * 95 / 100)
	state.Bytes.Downloaded.Add(1024)
	pool.updateTransferSlotsLocked(start.Add(2 * transferSampleInterval))
	if pool.occupiedSlots != 0 {
		t.Fatal("slow transfer held its slot")
	}

	state.Bytes.Downloaded.Add(1 << 20)
	pool.updateTransferSlotsLocked(start.Add(3 * transferSampleInterval))
	if pool.occupiedSlots != 1 {
		t.Fatal("recovered transfer did not reclaim its slot")
	}

	state.Bytes.VerifiedProgress.Store(state.Bytes.TotalSize.Load())
	pool.updateTransferSlotsLocked(start.Add(3*transferSampleInterval + time.Second))
	if pool.occupiedSlots != 0 {
		t.Fatal("download with all bytes received held its slot")
	}
	if status := pool.GetStatus("download"); status.Progress >= 100 {
		t.Fatalf("unfinished download reported %v%%", status.Progress)
	}
}
