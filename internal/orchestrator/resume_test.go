package orchestrator

import (
	"encoding/gob"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/scheduler"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestResumeBatchPreservesMasterReadErrorForMissingDetails(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	mgr := NewLifecycleManager(scheduler.New(make(chan types.DownloadEvent, 16), 1), nil, nil)
	defer mgr.Shutdown()

	if err := mgr.ResumeBatch([]string{"missing"})[0]; !errors.Is(err, types.ErrNotFound) {
		t.Fatalf("missing download in readable store: %v", err)
	}
	saved := types.DownloadRecord{ID: "saved", Filename: "saved.bin", DestPath: filepath.Join(dir, "saved.bin"), Status: "paused"}
	if err := store.SaveState(saved.URL, saved.DestPath, &saved); err != nil {
		t.Fatal(err)
	}
	// Truncate the master record while leaving the detail snapshot readable.
	if err := os.WriteFile(filepath.Join(dir, "master.gob"), []byte{5, 1}, 0o600); err != nil {
		t.Fatal(err)
	}
	errs := mgr.ResumeBatch([]string{"missing", "saved", "missing"})
	if len(errs) != 3 || !errors.Is(errs[0], io.ErrUnexpectedEOF) || errs[1] != nil || !errors.Is(errs[2], types.ErrAlreadyActive) {
		t.Fatalf("batch results = %v, want master read error, success, duplicate", errs)
	}
}

func TestResumeBatchRespectsMaxConcurrentDownloads(t *testing.T) {
	tmpDir := testutil.SetupStateDB(t)

	var activeRequests atomic.Int64
	var peakRequests atomic.Int64
	handler := func(started chan<- struct{}, release <-chan struct{}) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			active := activeRequests.Add(1)
			for peak := peakRequests.Load(); active > peak && !peakRequests.CompareAndSwap(peak, active); peak = peakRequests.Load() {
			}
			defer activeRequests.Add(-1)

			started <- struct{}{}
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusOK)
			<-release
			_, _ = w.Write([]byte("x"))
		}
	}

	activeStarted := make(chan struct{}, 1)
	resumeAStarted := make(chan struct{}, 1)
	resumeBStarted := make(chan struct{}, 1)
	activeRelease := make(chan struct{})
	resumeARelease := make(chan struct{})
	resumeBRelease := make(chan struct{})

	activeServer := httptest.NewServer(handler(activeStarted, activeRelease))
	defer activeServer.Close()
	resumeAServer := httptest.NewServer(handler(resumeAStarted, resumeARelease))
	defer resumeAServer.Close()
	resumeBServer := httptest.NewServer(handler(resumeBStarted, resumeBRelease))
	defer resumeBServer.Close()

	releaseActive := sync.OnceFunc(func() { close(activeRelease) })
	releaseResumeA := sync.OnceFunc(func() { close(resumeARelease) })
	releaseResumeB := sync.OnceFunc(func() { close(resumeBRelease) })

	pool := scheduler.New(make(chan types.DownloadEvent, 64), 1)
	mgr := NewLifecycleManager(pool, nil, nil)
	defer mgr.Shutdown()
	defer func() {
		releaseActive()
		releaseResumeA()
		releaseResumeB()
	}()

	activeDest := filepath.Join(tmpDir, "active.bin")
	if err := os.WriteFile(activeDest+types.IncompleteSuffix, nil, 0o644); err != nil {
		t.Fatalf("failed to pre-create active working file: %v", err)
	}
	if !pool.Add(types.DownloadRecord{
		ID:            "active",
		URL:           activeServer.URL,
		OutputPath:    tmpDir,
		Filename:      "active.bin",
		ProgressState: progress.New("active", 1),
		Runtime:       &types.RuntimeConfig{},
	}) {
		t.Fatal("active download was refused")
	}
	select {
	case <-activeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("active download did not start")
	}

	for _, tc := range []struct {
		id       string
		filename string
		url      string
	}{
		{id: "resume-a", filename: "resume-a.bin", url: resumeAServer.URL},
		{id: "resume-b", filename: "resume-b.bin", url: resumeBServer.URL},
	} {
		destPath := filepath.Join(tmpDir, tc.filename)
		if err := os.WriteFile(destPath+types.IncompleteSuffix, nil, 0o644); err != nil {
			t.Fatalf("failed to pre-create resume working file: %v", err)
		}
		testutil.SeedMasterList(t, types.DownloadRecord{
			ID:       tc.id,
			URL:      tc.url,
			DestPath: destPath,
			Filename: tc.filename,
			Status:   "paused",
		})
	}

	errs := mgr.ResumeBatch([]string{"resume-a", "resume-b"})
	if len(errs) != 2 || errs[0] != nil || errs[1] != nil {
		t.Fatalf("ResumeBatch errors = %v, want two successful admissions", errs)
	}
	for _, id := range []string{"resume-a", "resume-b"} {
		status := pool.GetStatus(id)
		if status == nil || status.Status != "queued" {
			t.Fatalf("%s status = %+v, want queued", id, status)
		}
	}
	if got := peakRequests.Load(); got != 1 {
		t.Fatalf("peak active requests = %d, want 1 while worker is occupied", got)
	}
	select {
	case <-resumeAStarted:
		t.Fatal("first resumed download bypassed the occupied worker")
	case <-resumeBStarted:
		t.Fatal("second resumed download bypassed the occupied worker")
	default:
	}

	releaseActive()
	select {
	case <-resumeAStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first resumed download did not start after the worker became available")
	}
	if got := peakRequests.Load(); got != 1 {
		t.Fatalf("peak active requests = %d, want 1 after first resume started", got)
	}
	if status := pool.GetStatus("resume-b"); status == nil || status.Status != "queued" {
		t.Fatalf("resume-b status = %+v, want queued", status)
	}

	releaseResumeA()
	select {
	case <-resumeBStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("second resumed download did not start after the first resumed download finished")
	}
	if got := peakRequests.Load(); got != 1 {
		t.Fatalf("peak active requests = %d, want 1 after second resume started", got)
	}
	releaseResumeB()
}

// Duplicate IDs inside one ResumeBatch must not double-enqueue: the first
// occurrence resumes normally, repeats report ErrAlreadyActive, and the pool
// ends up with exactly one entry.
func TestResumeBatch_DuplicateIDsGetAlreadyActive(t *testing.T) {
	tmpDir := testutil.SetupStateDB(t)

	// Block the response body so the resumed download stays in-flight and the
	// pool-size assertion below stays deterministic.
	unblock := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "16")
		w.WriteHeader(http.StatusOK)
		<-unblock
	}))
	defer ts.Close()

	const id = "dup-resume"
	testutil.SeedMasterList(t, types.DownloadRecord{
		ID:       id,
		URL:      ts.URL,
		DestPath: filepath.Join(tmpDir, "dup.bin"),
		Filename: "dup.bin",
		Status:   "paused",
	})

	pool := scheduler.New(make(chan types.DownloadEvent, 16), 1)
	mgr := NewLifecycleManager(pool, nil, nil)
	defer mgr.Shutdown()
	// Release the handler before shutdown so the worker cannot linger in
	// RunDownload while GracefulShutdown waits on the wait group.
	defer close(unblock)

	errs := mgr.ResumeBatch([]string{id, id})
	if len(errs) != 2 {
		t.Fatalf("len(errs) = %d, want 2", len(errs))
	}
	if errs[0] != nil {
		t.Fatalf("errs[0] = %v, want nil", errs[0])
	}
	if !errors.Is(errs[1], types.ErrAlreadyActive) {
		t.Fatalf("errs[1] = %v, want ErrAlreadyActive", errs[1])
	}

	if all := pool.GetAll(); len(all) != 1 {
		t.Fatalf("pool holds %d entries, want exactly 1", len(all))
	}
}

func TestResumeContinuesWhenEventPublicationFails(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			dir := testutil.SetupStateDB(t)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "16")
				w.WriteHeader(http.StatusOK)
				<-release
			}))
			defer server.Close()
			testutil.SeedMasterList(t, types.DownloadRecord{ID: "resume", URL: server.URL, DestPath: filepath.Join(dir, "file.bin"), Filename: "file.bin", Status: "paused"})
			bus := NewEventBus()
			pool := scheduler.New(bus.InputCh, 1)
			mgr := NewLifecycleManager(pool, bus, nil)
			defer mgr.Shutdown()
			defer close(release)
			// Cancel publishing without closing InputCh: the scheduler remains usable.
			bus.cancel()
			if batch {
				errs := mgr.ResumeBatch([]string{"resume"})
				if len(errs) != 1 || errs[0] != nil {
					t.Fatalf("resume failed on publication error: %v", errs)
				}
			} else if err := mgr.Resume("resume"); err != nil {
				t.Fatalf("resume failed on publication error: %v", err)
			}
			if pool.GetStatus("resume") == nil {
				t.Fatal("publication failure discarded the resumed download")
			}
		})
	}
}

func TestBuildResumeConfig_RestoresPersistedHeaders(t *testing.T) {
	entry := &types.DownloadRecord{
		URL:      "https://example.com/file.zip",
		DestPath: filepath.Join(t.TempDir(), "file.zip"),
		Filename: "file.zip",
		Status:   "paused",
	}
	savedState := &types.DownloadRecord{
		URL:      entry.URL,
		DestPath: entry.DestPath,
		Filename: entry.Filename,
		Headers: map[string]string{
			"Cookie":        "session=resume",
			"Authorization": "Bearer resume-token",
		},
		Tasks: []types.Task{{Offset: 100, Length: 100}},
	}

	cfg := buildResumeConfig("resume-id", t.TempDir(), entry, savedState, config.DefaultSettings())
	if cfg.Headers["Cookie"] != "session=resume" || cfg.Headers["Authorization"] != "Bearer resume-token" {
		t.Fatalf("resumed headers = %v, want persisted credentials", cfg.Headers)
	}

	savedState.Headers["Cookie"] = "session=mutated"
	if cfg.Headers["Cookie"] != "session=resume" {
		t.Fatalf("resumed headers alias saved state: %q", cfg.Headers["Cookie"])
	}
}

func TestBuildResumeConfigInterrupted(t *testing.T) {
	entry := &types.DownloadRecord{
		ID: "job", URL: "https://example.org/file", DestPath: filepath.Join(t.TempDir(), "file"),
		Status: "paused", ErrorCode: types.Interrupted, TotalSize: 100, Workers: 4,
	}
	snapshot := &types.DownloadRecord{
		ID: entry.ID, URL: entry.URL, DestPath: entry.DestPath, TotalSize: 100, Downloaded: 65,
		Status: "downloading", Elapsed: int64(7 * time.Second),
		Tasks: []types.Task{{Offset: 10, Length: 5}, {Offset: 70, Length: 30}},
	}
	cfg := buildResumeConfig(entry.ID, "", entry, snapshot, config.DefaultSettings())
	if cfg.ErrorCode != types.Interrupted || cfg.Status != snapshot.Status || !cfg.SupportsRange ||
		len(cfg.Tasks) != 2 || cfg.Runtime.Workers != 4 || cfg.DestPath != entry.DestPath {
		t.Fatalf("incorrect resume configuration: %+v", cfg)
	}
	state := progress.CfgProgress(&cfg)
	got, total, elapsed, _, _, _ := state.GetProgress()
	if got != 65 || total != 100 || elapsed < 7*time.Second {
		t.Fatalf("recovered %d/%d in %s", got, total, elapsed)
	}
}

func TestRecoveryAfterTransientError(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(dest+types.IncompleteSuffix, []byte("keep...."), 0600); err != nil {
		t.Fatal(err)
	}
	entry := &types.DownloadRecord{
		ID: "job", URL: "https://example.org/file", DestPath: dest, Status: "error", Error: "probe failed", TotalSize: 8,
	}
	saved := *entry
	saved.Status = "downloading"
	saved.Downloaded = 4
	saved.Tasks = []types.Task{{Offset: 4, Length: 4}}
	if err := store.ValidateRecovery(entry, &saved); err != nil {
		t.Fatalf("transient failure prevented retry: %v", err)
	}
	cfg := buildResumeConfig(entry.ID, "", entry, &saved, config.DefaultSettings())
	if !cfg.IsResume || !cfg.IsRecoveryCheckpoint() || !cfg.SupportsRange || len(cfg.Tasks) != 1 {
		t.Fatal("failed probe lost range recovery state")
	}
}

func TestResumeBatchRefusesUnsupportedHistoryWithReadableDetail(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	mgr := NewLifecycleManager(scheduler.New(make(chan types.DownloadEvent, 16), 1), nil, nil)
	defer mgr.Shutdown()
	saved := types.DownloadRecord{ID: "saved", Filename: "saved.bin", DestPath: filepath.Join(dir, "saved.bin"), Status: "paused"}
	if err := store.SaveState(saved.URL, saved.DestPath, &saved); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "master.gob"))
	if err != nil {
		t.Fatal(err)
	}
	if err := gob.NewEncoder(f).Encode(store.MasterState{Version: 3}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	err = mgr.ResumeBatch([]string{saved.ID})[0]
	if _, ok := errors.AsType[*store.UnsupportedMasterVersionError](err); !ok {
		t.Fatalf("resume returned %v, want unsupported master version", err)
	}
}

func TestResumeRejectsChangedETagAtSameSize(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Range") != `"v1"` || r.Header.Get("Range") != "bytes=2-3" {
			t.Errorf("unexpected resume headers: %v", r.Header)
		}
		w.Header().Set("ETag", `"v2"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("new!"))
	}))
	defer server.Close()

	paused := types.DownloadRecord{
		ID: "changed", URL: server.URL, Filename: "file", DestPath: filepath.Join(dir, "file"),
		Status: "paused", TotalSize: 4, Downloaded: 2, Tasks: []types.Task{{Offset: 2, Length: 2}},
	}
	paused.Validators.Pin(server.URL, types.HTTPValidator{IfRange: `"v1"`})
	path := paused.DestPath + types.IncompleteSuffix
	if err := os.WriteFile(path, []byte("ol.."), 0600); err != nil {
		t.Fatal(err)
	}
	testutil.SeedMasterList(t, paused)
	if err := store.SaveState(paused.URL, paused.DestPath, &paused); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadStateByID(paused.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg := buildResumeConfig(paused.ID, dir, nil, saved, config.DefaultSettings())
	if err := scheduler.RunDownload(t.Context(), &cfg); !errors.Is(err, types.ErrFileIdentityChanged) {
		t.Fatalf("resume returned %v, want identity change", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "ol.." {
		t.Fatalf("partial file changed: %q, %v", got, err)
	}
}
