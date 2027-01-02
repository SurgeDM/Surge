package concurrent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// TestConcurrentDownloader_CustomHeaders verifies that custom headers from browser
// extension are correctly forwarded to the download server.
func TestConcurrentDownloader_CustomHeaders(t *testing.T) {
	tmpDir, cleanup := initTestState(t)
	defer cleanup()

	fileSize := int64(64 * utils.KiB)

	// Track received headers
	var mu sync.Mutex
	var receivedCookie string
	var receivedAuth string
	var receivedReferer string
	var receivedUserAgent string
	requestCount := 0

	// Custom handler to capture headers
	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCount++
		// Capture headers from first request (all requests should have same custom headers)
		if requestCount == 1 {
			receivedCookie = r.Header.Get("Cookie")
			receivedAuth = r.Header.Get("Authorization")
			receivedReferer = r.Header.Get("Referer")
			receivedUserAgent = r.Header.Get("User-Agent")
		}
		mu.Unlock()

		// Serve the file content with range support
		w.Header().Set("Content-Length", "65536")
		w.Header().Set("Accept-Ranges", "bytes")

		// Handle range requests
		rangeHeader := r.Header.Get("Range")
		if rangeHeader != "" {
			w.Header().Set("Content-Range", "bytes 0-65535/65536")
			w.WriteHeader(http.StatusPartialContent)
		}

		// Write file content (zeros)
		data := make([]byte, fileSize)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	destPath := filepath.Join(tmpDir, "headers_test.bin")
	progState := progress.New("headers-test", fileSize)
	runtime := &types.RuntimeConfig{MaxConnectionsPerDownload: 2}

	downloader := NewConcurrentDownloader("headers-test", nil, progState, runtime)

	// Set custom headers from "browser extension"
	downloader.Headers = map[string]string{
		"Cookie":        "session_id=abc123; user_token=xyz789",
		"Authorization": "Bearer test-jwt-token",
		"Referer":       "https://example.com/downloads",
		"User-Agent":    "CustomBrowser/1.0",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Pre-create incomplete file (simulating processing layer)
	if f, err := os.Create(destPath + ".surge"); err == nil {
		_ = f.Close()
	}

	err := downloader.Download(ctx, server.URL, nil, nil, destPath, fileSize)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	// Verify headers were received
	mu.Lock()
	defer mu.Unlock()

	if receivedCookie != "session_id=abc123; user_token=xyz789" {
		t.Errorf("Cookie header not forwarded correctly. Got: %q", receivedCookie)
	}
	if receivedAuth != "Bearer test-jwt-token" {
		t.Errorf("Authorization header not forwarded correctly. Got: %q", receivedAuth)
	}
	if receivedReferer != "https://example.com/downloads" {
		t.Errorf("Referer header not forwarded correctly. Got: %q", receivedReferer)
	}
	if receivedUserAgent != "CustomBrowser/1.0" {
		t.Errorf("User-Agent header should use custom value. Got: %q", receivedUserAgent)
	}

	// Verify file was created
	if err := testutil.VerifyFileSize(destPath+types.IncompleteSuffix, fileSize); err != nil {
		t.Error(err)
	}
}

// TestConcurrentDownloader_DefaultUserAgent verifies that the default User-Agent
// is used when custom headers don't include one.
func TestConcurrentDownloader_DefaultUserAgent(t *testing.T) {
	tmpDir, cleanup := initTestState(t)
	defer cleanup()

	fileSize := int64(32 * utils.KiB)

	var mu sync.Mutex
	var receivedUserAgent string

	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if receivedUserAgent == "" {
			receivedUserAgent = r.Header.Get("User-Agent")
		}
		mu.Unlock()

		w.Header().Set("Content-Length", "32768")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-32767/32768")
			w.WriteHeader(http.StatusPartialContent)
		}
		data := make([]byte, fileSize)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	destPath := filepath.Join(tmpDir, "default_ua_test.bin")
	progState := progress.New("ua-test", fileSize)
	runtime := &types.RuntimeConfig{
		MaxConnectionsPerDownload: 1,
		UserAgent:                 "SurgeDownloader/1.0",
	}

	downloader := NewConcurrentDownloader("ua-test", nil, progState, runtime)

	// Set custom headers WITHOUT User-Agent
	downloader.Headers = map[string]string{
		"Cookie": "session=test",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Pre-create incomplete file (simulating processing layer)
	if f, err := os.Create(destPath + ".surge"); err == nil {
		_ = f.Close()
	}

	err := downloader.Download(ctx, server.URL, nil, nil, destPath, fileSize)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	// Should use default User-Agent from runtime config when not provided in headers
	if receivedUserAgent != "SurgeDownloader/1.0" {
		t.Errorf("Expected default User-Agent, got: %q", receivedUserAgent)
	}
}

// TestConcurrentDownloader_RangeHeaderNotOverridden verifies that custom Range
// headers from browser are ignored (we must use our own for parallel downloads).
func TestConcurrentDownloader_RangeHeaderNotOverridden(t *testing.T) {
	tmpDir, cleanup := initTestState(t)
	defer cleanup()

	fileSize := int64(32 * utils.KiB)

	var mu sync.Mutex
	var receivedRange string

	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if receivedRange == "" {
			receivedRange = r.Header.Get("Range")
		}
		mu.Unlock()

		w.Header().Set("Content-Length", "32768")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-32767/32768")
			w.WriteHeader(http.StatusPartialContent)
		}
		data := make([]byte, fileSize)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	destPath := filepath.Join(tmpDir, "range_test.bin")
	progState := progress.New("range-test", fileSize)
	runtime := &types.RuntimeConfig{MaxConnectionsPerDownload: 1}

	downloader := NewConcurrentDownloader("range-test", nil, progState, runtime)

	// Set custom Range header (should be ignored/overridden)
	downloader.Headers = map[string]string{
		"Range": "bytes=0-100", // This should NOT be used
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Pre-create incomplete file (simulating processing layer)
	if f, err := os.Create(destPath + ".surge"); err == nil {
		_ = f.Close()
	}

	err := downloader.Download(ctx, server.URL, nil, nil, destPath, fileSize)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	// Range should be set by our code, not the custom header
	if receivedRange == "bytes=0-100" {
		t.Errorf("Custom Range header should be ignored, but got: %q", receivedRange)
	}
	if receivedRange == "" {
		t.Errorf("Range header should have been set by downloader")
	}
}

// TestConcurrentDownloader_HeadersForwardedOnRedirect verifies that custom headers
// are preserved when the server redirects to the same domain.
func TestConcurrentDownloader_HeadersForwardedOnRedirect(t *testing.T) {
	tmpDir, cleanup := initTestState(t)
	defer cleanup()

	fileSize := int64(32 * utils.KiB)

	var mu sync.Mutex
	var receivedCookie string
	var receivedAuth string
	redirectCount := 0

	server := testutil.NewHTTPServerT(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			mu.Lock()
			redirectCount++
			mu.Unlock()
			http.Redirect(w, r, "/file.bin", http.StatusFound)
			return
		}

		mu.Lock()
		receivedCookie = r.Header.Get("Cookie")
		receivedAuth = r.Header.Get("Authorization")
		mu.Unlock()

		w.Header().Set("Content-Length", "32768")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-32767/32768")
			w.WriteHeader(http.StatusPartialContent)
		}
		data := make([]byte, fileSize)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	destPath := filepath.Join(tmpDir, "redirect_headers_test.bin")
	progState := progress.New("redirect-headers-test", fileSize)
	runtime := &types.RuntimeConfig{MaxConnectionsPerDownload: 1}

	downloader := NewConcurrentDownloader("redirect-headers-test", nil, progState, runtime)

	downloader.Headers = map[string]string{
		"Cookie":        "auth_session=secret123",
		"Authorization": "Basic dXNlcjpwYXNz",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if f, err := os.Create(destPath + ".surge"); err == nil {
		_ = f.Close()
	}

	err := downloader.Download(ctx, server.URL+"/redirect", nil, nil, destPath, fileSize)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	// Verify headers were forwarded to the final server after redirect
	mu.Lock()
	defer mu.Unlock()

	if redirectCount == 0 {
		t.Error("Expected at least one redirect")
	}

	if receivedCookie != "auth_session=secret123" {
		t.Errorf("Cookie header not forwarded after redirect. Got: %q", receivedCookie)
	}
	if receivedAuth != "Basic dXNlcjpwYXNz" {
		t.Errorf("Authorization header not forwarded after redirect. Got: %q", receivedAuth)
	}

	// Verify file was created
	if err := testutil.VerifyFileSize(destPath+types.IncompleteSuffix, fileSize); err != nil {
		t.Error(err)
	}
}

func TestDownloadTaskScopesHeadersToPrimaryOrigin(t *testing.T) {
	received := make(chan http.Header, 2)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	})
	primary := testutil.NewHTTPServerT(t, handler)
	defer primary.Close()
	mirror := testutil.NewHTTPServerT(t, handler)
	defer mirror.Close()

	d := NewConcurrentDownloader("header-scope", nil, nil, &types.RuntimeConfig{})
	d.URL = primary.URL
	d.Headers = map[string]string{"Authorization": "Bearer test", "Cookie": "session=test", "X-API-Key": "test-key"}
	file, err := os.CreateTemp(t.TempDir(), "range")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	for _, target := range []string{primary.URL + "/file", mirror.URL} {
		task := &ActiveTask{Task: types.Task{Length: 1}}
		task.StopAt.Store(1)
		if err := d.downloadTask(t.Context(), target, file, task, make([]byte, 1), primary.Client(), 1); err != nil {
			t.Fatal(err)
		}
		got := <-received
		for key, value := range d.Headers {
			if target == mirror.URL {
				value = ""
			}
			if got.Get(key) != value {
				t.Errorf("%s at %s = %q, want %q", key, target, got.Get(key), value)
			}
		}
		if got.Get("Range") != "bytes=0-0" || got.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected transfer headers %v", got)
		}
	}
}
