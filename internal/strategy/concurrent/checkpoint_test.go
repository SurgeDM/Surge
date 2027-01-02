package concurrent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestCheckpointPersistsOnlyWrittenRanges(t *testing.T) {
	dir := testutil.SetupStateDB(t)
	path := filepath.Join(dir, "partial")
	f, err := os.Create(path + types.IncompleteSuffix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	const size = 100
	state := progress.New("job", size)
	state.InitBitmap(size, 50)
	d := NewConcurrentDownloader("job", nil, state, nil)
	d.DestPath, d.URL, d.TotalSize = path, "https://example.org/file", size
	d.Headers = map[string]string{"X-Test": "saved"}
	d.Validators.Pin(d.URL, types.HTTPValidator{ETag: `"v1"`, IfRange: `"v1"`})
	testutil.SeedMasterList(t, types.DownloadRecord{ID: d.ID, Status: "downloading", URL: d.URL, DestPath: path})
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for _, r := range []types.Task{{Offset: 70, Length: 20}, {Offset: 5, Length: 10}, {Offset: 10, Length: 10}} {
		if _, err := f.WriteAt(make([]byte, r.Length), r.Offset); err != nil {
			t.Fatal(err)
		}
		state.UpdateChunkStatus(r.Offset, r.Length, types.ChunkCompleted)
	}
	if n, err := d.checkpoint(t.Context(), f, nil); err != nil || n != 35 {
		t.Fatalf("checkpoint = %d, %v", n, err)
	}
	want := []types.Task{{Offset: 0, Length: 5}, {Offset: 20, Length: 50}, {Offset: 90, Length: 10}}
	got, err := store.LoadStateByID(d.ID)
	if err != nil || got.Downloaded != 35 || !slices.Equal(got.Tasks, want) || got.Headers["X-Test"] != "saved" {
		t.Fatalf("checkpoint = %+v, %v", got, err)
	}
	if got.Validators[d.URL] != d.Validators[d.URL] {
		t.Fatal("lost checkpoint validator")
	}
	entry, err := store.GetDownload(d.ID)
	if err != nil || entry.Status != "downloading" || entry.Downloaded != 0 || state.TakePendingResumeState() != nil {
		t.Fatalf("periodic save mutated lifecycle state: %+v, %v", entry, err)
	}

	// A failed data sync must preserve the previous checkpoint.
	state.UpdateChunkStatus(20, 20, types.ChunkCompleted)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.checkpoint(t.Context(), f, nil); err == nil {
		t.Fatal("checkpoint succeeded on closed file")
	}
	got, err = store.LoadStateByID(d.ID)
	if err != nil || !slices.Equal(got.Tasks, want) {
		t.Fatalf("lost prior checkpoint: %+v, %v", got, err)
	}
}
