package concurrent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestWrongRangeRejectedBeforeWrite(t *testing.T) {
	dir := testutil.SetupStateDB(t)

	const size = 128 << 10
	for _, mode := range []string{"only bad", "bad and ignored", "healthy backup"} {
		t.Run(mode, func(t *testing.T) {
			var badRequests atomic.Int32
			bad := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badRequests.Add(1)
				// Return the other half of the file with a plausible length and total.
				start, end, err := parseInclusiveByteRange(r.Header.Get("Range"), size)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				length := end - start + 1
				if length != size/2 {
					t.Errorf("expected a half-file request, got %d bytes", length)
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", size-end-1, size-start-1, size))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(bytes.Repeat([]byte{0xff}, int(length)))
			}))
			defer bad.Close()

			var mirrors []string
			if mode != "only bad" {
				backup := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "bad and ignored" {
						w.WriteHeader(http.StatusOK)
						return
					}
					serveRequestedRange(w, r, size)
				}))
				defer backup.Close()
				mirrors = []string{backup.URL}
			}

			path := filepath.Join(dir, mode+".bin")
			working := path + types.IncompleteSuffix
			if err := os.WriteFile(working, nil, 0600); err != nil {
				t.Fatal(err)
			}
			state := progress.New(mode, size)
			d := NewConcurrentDownloader(mode, nil, state, &types.RuntimeConfig{
				Workers: 1, MaxConnectionsPerDownload: 1, SequentialDownload: true, MinChunkSize: size / 2,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := d.Download(ctx, bad.URL, mirrors, mirrors, path, size)
			if mode == "healthy backup" {
				if err != nil || state.Bytes.Downloaded.Load() != size {
					t.Fatalf("backup download: bytes=%d err=%v", state.Bytes.Downloaded.Load(), err)
				}
			} else {
				if !errors.Is(err, types.ErrInvalidRange) || errors.Is(err, types.ErrRangeUnsupported) {
					t.Fatalf("expected a range validation error, got %v", err)
				}
				if state.Bytes.Downloaded.Load() != 0 || state.Bytes.VerifiedProgress.Load() != 0 {
					t.Fatal("invalid response advanced progress")
				}
			}
			if badRequests.Load() != 1 {
				t.Fatalf("bad source received %d requests, want 1", badRequests.Load())
			}
			got, err := os.ReadFile(working)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, make([]byte, size)) {
				t.Fatal("wrong-range bytes reached the working file")
			}
		})
	}
}

// The original response remains valid after another worker takes its tail.
func TestDownloadTaskValidatesDispatchedRangeAfterSteal(t *testing.T) {
	const size = 8192
	active := &ActiveTask{Task: types.Task{Length: size}}
	active.StopAt.Store(size)
	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.StopAt.Store(size / 2)
		serveRequestedRange(w, r, size)
	}))
	defer server.Close()

	out, err := os.CreateTemp(t.TempDir(), "stolen-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	d := NewConcurrentDownloader("stolen", nil, nil, nil)
	if err := d.downloadTask(t.Context(), server.URL, out, active, make([]byte, size), server.Client(), size); err != nil {
		t.Fatal(err)
	}
	if got := active.CurrentOffset.Load(); got != size/2 {
		t.Fatalf("wrote through offset %d, want %d", got, size/2)
	}
}
