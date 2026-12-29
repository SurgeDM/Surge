package concurrent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/transport"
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

func TestBootstrapRejectsWrongProbeAndUsesActiveMirror(t *testing.T) {
	const size = 8192
	dir := testutil.SetupStateDB(t)
	primary := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != "bytes=0-0" {
			t.Errorf("rejected primary received range %q", got)
		}
		w.Header().Set("Content-Range", "bytes 1-1/8192")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	defer primary.Close()
	missing := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != "bytes=0-0" {
			t.Errorf("missing mirror received a worker request %q", got)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer missing.Close()
	backup := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRequestedRange(w, r, size)
	}))
	defer backup.Close()

	path := filepath.Join(dir, "bootstrap.bin")
	if err := os.WriteFile(path+types.IncompleteSuffix, nil, 0600); err != nil {
		t.Fatal(err)
	}
	state := progress.New("bootstrap", 0)
	d := NewConcurrentDownloader("bootstrap", nil, state, nil)
	mirrors := []string{missing.URL, backup.URL}
	if err := d.Download(t.Context(), primary.URL, mirrors, mirrors, path, 0); err != nil {
		t.Fatal(err)
	}
	if d.TotalSize != size || state.Bytes.Downloaded.Load() != size {
		t.Fatalf("total=%d downloaded=%d, want %d", d.TotalSize, state.Bytes.Downloaded.Load(), size)
	}
}

// WaitN runs after the worker has read its buffer and before it takes RangeMu.
type stealAfterRead struct {
	active *ActiveTask
}

func (s stealAfterRead) WaitN(context.Context, int64) error {
	s.active.RangeMu.Lock()
	defer s.active.RangeMu.Unlock()
	s.active.StopAt.Store(s.active.Task.Length / 2)
	return nil
}

// The original response remains valid after another worker takes its tail.
func TestDownloadTaskValidatesDispatchedRangeAfterSteal(t *testing.T) {
	for _, timing := range []string{"before headers", "after read"} {
		t.Run(timing, func(t *testing.T) {
			const size = 8192
			active := &ActiveTask{Task: types.Task{Length: size}}
			active.StopAt.Store(size)
			server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if timing == "before headers" {
					active.StopAt.Store(size / 2)
				}
				serveRequestedRange(w, r, size)
			}))
			defer server.Close()

			out, err := os.CreateTemp(t.TempDir(), "stolen-*")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = out.Close() }()
			d := NewConcurrentDownloader("stolen", nil, nil, nil)
			if timing == "after read" {
				d.Limiter = stealAfterRead{active}
			}
			if err := d.downloadTask(t.Context(), server.URL, out, active, make([]byte, size), server.Client(), size); err != nil {
				t.Fatal(err)
			}
			info, err := out.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != size/2 {
				t.Fatalf("file size %d, want %d", info.Size(), size/2)
			}
			if got := active.CurrentOffset.Load(); got != size/2 {
				t.Fatalf("wrote through offset %d, want %d", got, size/2)
			}
		})
	}
}

func TestBootstrapFailurePrecedence(t *testing.T) {
	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			w.Header().Set("Content-Range", "bytes 1-1/8192")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/over-budget":
			w.Header().Set("Retry-After", "900")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		name    string
		sources []string
		want    error
	}{
		{"validation first", []string{"/bad", "/missing", "/ignored"}, types.ErrInvalidRange},
		{"validation last", []string{"/missing", "/bad"}, types.ErrInvalidRange},
		{"only unsupported", []string{"/ignored"}, types.ErrRangeUnsupported},
		{"missing and ignored", []string{"/missing", "/ignored"}, types.ErrPermanentHTTP},
		{"budget", []string{"/bad", "/over-budget", "/ignored"}, types.ErrRetryBudgetExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewConcurrentDownloader("probe", nil, nil, nil)
			d.hostLimiter = transport.NewHostRateLimiter()
			d.rangeErrors = make(map[string]error)
			urls := make([]string, len(tc.sources))
			for i, path := range tc.sources {
				urls[i] = server.URL + path
			}
			_, err := d.bootstrapMetadata(t.Context(), server.Client(), urls)
			if !errors.Is(err, tc.want) || (tc.want != types.ErrRangeUnsupported && errors.Is(err, types.ErrRangeUnsupported)) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestWholeFileRangeResponse(t *testing.T) {
	const size = 8
	for _, tc := range []struct {
		name     string
		length   int
		encoding string
		valid    bool
	}{
		{"identity", size, "identity", true},
		{"chunked", -1, "", true},
		{"short", size - 1, "", false},
		{"long", size + 1, "", false},
		{"compressed", size, "gzip", false},
		{"encoded chunked", -1, "br", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				if tc.length < 0 {
					w.(http.Flusher).Flush()
					_, _ = w.Write([]byte("12345678"))
					return
				}
				_, _ = w.Write(bytes.Repeat([]byte("x"), tc.length))
			}))
			defer srv.Close()
			out, err := os.CreateTemp(t.TempDir(), "whole-*")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = out.Close() }()
			task := &ActiveTask{Task: types.Task{Length: size}}
			task.StopAt.Store(size)
			d := NewConcurrentDownloader("whole", nil, nil, nil)
			err = d.downloadTask(t.Context(), srv.URL, out, task, make([]byte, size), srv.Client(), size)
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, types.ErrInvalidRange) {
				t.Fatalf("valid=%v, got %v", tc.valid, err)
			}
			info, err := out.Stat()
			if err != nil {
				t.Fatal(err)
			}
			want := int64(0)
			if tc.valid {
				want = size
			}
			if info.Size() != want || task.CurrentOffset.Load() != want {
				t.Fatalf("size=%d offset=%d, want %d", info.Size(), task.CurrentOffset.Load(), want)
			}
		})
	}
}

type rangeRoundTrip func(*http.Request) (*http.Response, error)

func (fn rangeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type blockingRangeBody struct {
	io.Reader
	onClose func()
}

func (b blockingRangeBody) Close() error {
	b.onClose()
	return nil
}

func TestRangeValidationHonorsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &http.Client{Transport: rangeRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Body:       blockingRangeBody{http.NoBody, cancel},
		}, nil
	})}
	d := NewConcurrentDownloader("canceled", nil, nil, nil)
	d.rangeErrors = make(map[string]error)
	queue := NewTaskQueue()
	queue.Push(types.Task{Length: 4})
	err := d.worker(ctx, 0, []string{"https://example.invalid/file"}, nil, queue, 8, client)
	if !errors.Is(err, context.Canceled) || errors.Is(err, types.ErrInvalidRange) {
		t.Fatalf("caller cancellation returned %v", err)
	}
}

func TestInvalidRangeSurvivesSiblingCancellation(t *testing.T) {
	// Hold the malformed response in downloadTask's deferred Close after
	// validation. The other worker must exhaust the source and cancel first.
	closing := make(chan struct{})
	parent, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	client := &http.Client{Transport: rangeRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "bytes=0-3" {
			return &http.Response{
				StatusCode:    http.StatusPartialContent,
				Header:        http.Header{"Content-Range": {"bytes 4-7/8"}},
				ContentLength: 4,
				Body: blockingRangeBody{strings.NewReader("xxxx"), func() {
					close(closing)
					<-ctx.Done()
				}},
			}, nil
		}
		select {
		case <-closing:
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})}
	const url = "https://example.invalid/file"
	d := NewConcurrentDownloader("mixed", nil, nil, nil)
	d.rangeErrors = make(map[string]error)
	queue := NewTaskQueue()
	queue.Push(types.Task{Length: 4})
	queue.Push(types.Task{Offset: 4, Length: 4})
	err := d.executeWorkers(ctx, cancel, client, nil, queue, 8, []string{url}, 2)
	if !errors.Is(err, types.ErrInvalidRange) || !errors.Is(err, types.ErrRangeUnsupported) || !errors.Is(d.rangeErrors[url], types.ErrInvalidRange) {
		t.Fatalf("worker error=%v, source error=%v, want both worker errors and a rejected source", err, d.rangeErrors[url])
	}
}
