package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

func TestRemoteAddPreservesRequestID(t *testing.T) {
	const callerID = "approval+1&x=2"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/download" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req["skip_approval"] != true || req["url"] != "https://example.org/file" {
			t.Errorf("unexpected payload %v", req)
		}
		id := r.URL.Query().Get("id")
		if id == "" {
			if r.URL.RawQuery != "" || req["workers"] != nil || req["min_chunk_size"] != nil {
				t.Errorf("unexpected defaults %s %v", r.URL, req)
			}
			id = "generated"
		} else if req["workers"] != float64(2) || req["min_chunk_size"] != float64(4096) {
			t.Errorf("missing transfer options %v", req)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}))
	defer ts.Close()
	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	id, err := svc.Add("https://example.org/file", ".", "", nil, nil, false, 0, 0)
	if err != nil || id != "generated" {
		t.Fatalf("Add returned %q, %v", id, err)
	}
	id, err = svc.AddWithID("https://example.org/file", ".", "", nil, nil, callerID, true, 2, 4096)
	if err != nil || id != callerID {
		t.Fatalf("AddWithID returned %q, %v", id, err)
	}
}

func TestRemoteDownloadService_SettingsRoundTrip(t *testing.T) {
	settings := config.DefaultSettings()
	settings.Categories.Categories = nil
	settings.General.AutoResume.Value = true
	putCalled := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(settings)
		case http.MethodPut:
			putCalled = true
			incoming := config.DefaultSettings()
			if err := json.NewDecoder(r.Body).Decode(incoming); err != nil {
				t.Errorf("Decode update: %v", err)
			}
			if !config.Resolve[bool](incoming.General.AutoResume) {
				t.Error("updated setting was not sent")
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	loaded, err := svc.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if !config.Resolve[bool](loaded.General.AutoResume) {
		t.Fatal("remote settings were not decoded")
	}
	if err := svc.UpdateSettings(loaded); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if !putCalled {
		t.Fatal("settings update was not sent")
	}
}

func TestRemoteDownloadService_RejectsNullSetting(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"general":{"auto_resume":null}}`))
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	if _, err := svc.GetSettings(); err == nil {
		t.Fatal("expected null remote setting to be rejected")
	}
}

func TestRemoteResumeBatch(t *testing.T) {
	ids := []string{"one", "two", "one"}
	for _, tc := range []struct {
		name string
		code int
		body string
		want []string
	}{
		{"ordered duplicates", 200, `{"results":[{"id":"one"},{"id":"two","error":"missing"},{"id":"one","error":"active"}]}`, []string{"", "missing", "active"}},
		{"legacy route", 404, "", []string{"", "missing", ""}},
		{"server failure", 503, "busy", nil},
		{"truncated", 200, `{"results":[`, nil},
		{"missing result", 200, `{"results":[{"id":"one"}]}`, nil},
		{"wrong order", 200, `{"results":[{"id":"two"},{"id":"one"},{"id":"one"}]}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if r.Method != http.MethodPost {
					t.Errorf("method %s", r.Method)
				}
				if n == 1 {
					var req struct {
						IDs []string `json:"ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !slices.Equal(req.IDs, ids) || r.URL.Path != "/resume/batch" {
						t.Errorf("batch request %s: %v, %v", r.URL, req.IDs, err)
					}
					w.WriteHeader(tc.code)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				if tc.code != 404 || n > 4 || r.URL.Path != "/resume" || r.URL.Query().Get("id") != ids[n-2] {
					t.Errorf("unexpected replay %s", r.URL)
				}
				if n == 3 {
					http.Error(w, "missing", http.StatusNotFound)
				}
			}))
			defer ts.Close()
			svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Shutdown() })
			if got := svc.ResumeBatch(nil); len(got) != 0 || calls.Load() != 0 {
				t.Fatalf("empty batch: %v, calls=%d", got, calls.Load())
			}
			got := svc.ResumeBatch(ids)
			if len(got) != len(ids) || calls.Load() == 0 {
				t.Fatalf("calls=%d results=%v", calls.Load(), got)
			}
			for i, err := range got {
				if tc.want == nil {
					if err == nil {
						t.Errorf("ambiguous result %d reported success", i)
					}
					continue
				}
				if want := tc.want[i]; (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
					t.Errorf("result %d = %v, want %q", i, err, want)
				}
			}
		})
	}
}

func TestRemoteDownloadService_SetRateLimit_ProxiesRequest(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate-limit" && r.URL.Query().Get("id") == "test-id" && r.URL.Query().Get("rate") == "100" {
			called = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	err := svc.SetRateLimit("test-id", 100)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !called {
		t.Errorf("expected rate limit endpoint to be called")
	}
}

func TestNewRemoteDownloadServiceRestrictsRedirectsToSameOrigin(t *testing.T) {
	svc, err := NewRemoteDownloadService("https://example.com", "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	if svc.Client.CheckRedirect == nil {
		t.Fatal("remote API client has no redirect policy")
	}
	if svc.SSEClient.CheckRedirect == nil {
		t.Fatal("remote SSE client has no redirect policy")
	}
}

func TestRemoteDownloadService_ClearRateLimit_ProxiesRequest(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate-limit" && r.URL.Query().Get("id") == "test-id" && r.URL.Query().Get("inherit") == "true" {
			called = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	err := svc.ClearRateLimit("test-id")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !called {
		t.Errorf("expected rate limit clear endpoint to be called")
	}
}

func TestRemoteDownloadService_SetGlobalRateLimit_ProxiesRequest(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate-limit/global" && r.URL.Query().Get("rate") == "200" {
			called = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	err := svc.SetGlobalRateLimit(200)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !called {
		t.Errorf("expected global rate limit endpoint to be called")
	}
}

func TestRemoteDownloadService_SetDefaultRateLimit_ProxiesRequest(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate-limit/default" && r.URL.Query().Get("rate") == "300" {
			called = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	err := svc.SetDefaultRateLimit(300)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !called {
		t.Errorf("expected default rate limit endpoint to be called")
	}
}

func TestRemoteDownloadService_NegativeRates_Rejected(t *testing.T) {
	svc, _ := NewRemoteDownloadService("http://localhost:0", "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	if err := svc.SetRateLimit("id", -1); err == nil {
		t.Errorf("expected error setting negative rate limit")
	}
	if err := svc.SetGlobalRateLimit(-1); err == nil {
		t.Errorf("expected error setting negative global rate limit")
	}
	if err := svc.SetDefaultRateLimit(-1); err == nil {
		t.Errorf("expected error setting negative default rate limit")
	}
}

func TestRemoteDownloadService_ListContextHonorsDeadline(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := svc.ListContext(ctx); err == nil {
		t.Fatal("expected ListContext to fail when its deadline expires")
	}
}

func TestRemoteStreamFailedHandshakeStopsReadingStalledBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "invalid token")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer ts.Close()
	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err = svc.StreamEvents(ctx)
	if ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), "invalid token") {
		t.Fatalf("expected bounded handshake error before deadline, got %v (context %v)", err, ctx.Err())
	}
}

func TestRemoteDownloadService_StreamEventsRejectsFailedHandshake(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid token", http.StatusUnauthorized)
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	stream, cleanup, err := svc.StreamEvents(context.Background())
	if err == nil {
		t.Fatal("expected failed SSE handshake to be returned")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid token") {
		t.Fatalf("unexpected handshake error: %v", err)
	}
	if stream != nil || cleanup != nil {
		t.Fatal("failed handshake returned live stream resources")
	}
}

func TestRemoteDownloadService_StreamEventsRejectsNonEventStreamResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	_, _, err = svc.StreamEvents(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected content type") {
		t.Fatalf("expected content-type handshake error, got %v", err)
	}
}

func TestRemoteDownloadService_StreamEventsBackpressuresWithoutDroppingEvents(t *testing.T) {
	const eventCount = 150
	written := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		for i := 0; i < eventCount; i++ {
			_, _ = fmt.Fprintf(w, "event: started\ndata: {\"download_id\":\"event-%d\"}\n\n", i)
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(written)
		<-r.Context().Done()
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	stream, cleanup, err := svc.StreamEvents(context.Background())
	if err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	defer cleanup()

	select {
	case <-written:
	case <-time.After(time.Second):
		t.Fatal("SSE server did not send the test events")
	}

	received := make(map[string]struct{}, eventCount)
	deadline := time.After(2 * time.Second)
	for len(received) < eventCount {
		select {
		case msg, ok := <-stream:
			if !ok {
				t.Fatalf("event stream closed after receiving %d of %d events", len(received), eventCount)
			}
			received[msg.DownloadID] = struct{}{}
		case <-deadline:
			t.Fatalf("timed out after receiving %d of %d events", len(received), eventCount)
		}
	}
}

func TestRemoteDownloadService_ConsumeSSECancellationUnblocksBackpressure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := make(chan types.DownloadEvent, 1)
	ch <- types.DownloadEvent{Type: types.EventStarted}
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("event: started\ndata: {\"download_id\":\"blocked\"}\n\n"))}
	done := make(chan error, 1)
	go func() {
		done <- (&RemoteDownloadService{}).consumeSSE(ctx, ch, resp)
	}()

	select {
	case err := <-done:
		t.Fatalf("consumeSSE returned before cancellation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("consumeSSE returned %v after cancellation, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("consumeSSE did not stop after cancellation")
	}
}

func TestRemoteDownloadService_StreamEventsReportsReconnect(t *testing.T) {
	var requests atomic.Int32
	secondConnected := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := requests.Add(1)
		if request == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, strings.Repeat("x", 1024))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("event: started\ndata: {\"download_id\":\"stream-event\"}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if request == 1 {
			return
		}
		close(secondConnected)
		<-r.Context().Done()
	}))
	defer ts.Close()

	svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService failed: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })

	stream, cleanup, err := svc.StreamEvents(context.Background())
	if err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	defer cleanup()

	var sawDisconnect, sawReconnect, sawReconnectFailure bool
	deadline := time.After(6 * time.Second)
	for !sawDisconnect || !sawReconnect || !sawReconnectFailure {
		select {
		case msg := <-stream:
			if msg.Type != types.EventSystem {
				continue
			}
			if wantResync := strings.Contains(msg.Message, "reconnected"); msg.ResyncRequired != wantResync {
				t.Fatalf("status %q: resync=%v, want %v", msg.Message, msg.ResyncRequired, wantResync)
			}
			sawDisconnect = sawDisconnect || strings.Contains(msg.Message, "disconnected")
			sawReconnect = sawReconnect || strings.Contains(msg.Message, "reconnected")
			sawReconnectFailure = sawReconnectFailure || strings.Contains(msg.Message, "reconnect failed")
		case <-deadline:
			t.Fatalf("timed out waiting for reconnect status; disconnect=%v reconnect failure=%v reconnect=%v", sawDisconnect, sawReconnectFailure, sawReconnect)
		}
	}
	select {
	case <-secondConnected:
	case <-time.After(time.Second):
		t.Fatal("second SSE connection was not established")
	}
}

func TestRemoteDownloadService_StreamEvents_ShutdownClosesChannel(t *testing.T) {
	blockCh := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(blockCh)

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{
		Timeout: 5 * time.Second,
	})

	ch, cleanup, err := svc.StreamEvents(context.Background())
	if err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}

	// Shutdown the service, which should cancel the context and close the channel
	if err := svc.Shutdown(); err != nil {
		t.Errorf("Shutdown failed: %v", err)
	}

	// The channel should be closed
	select {
	case _, ok := <-ch:
		if ok {
			t.Errorf("expected channel to be closed, but got message")
		}
	case <-time.After(2 * time.Second):
		t.Errorf("timed out waiting for channel to close after shutdown")
	}

	cleanup()
}

func TestRemoteDownloadService_StreamEvents_CleanupClosesChannel(t *testing.T) {
	blockCh := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(blockCh)

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	ch, cleanup, err := svc.StreamEvents(context.Background())
	if err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}

	// Cleanup should close the channel
	cleanup()

	// The channel should be closed
	select {
	case _, ok := <-ch:
		if ok {
			t.Errorf("expected channel to be closed, but got message")
		}
	case <-time.After(2 * time.Second):
		t.Errorf("timed out waiting for channel to close after cleanup")
	}
}

func TestRemoteDownloadService_StreamEvents_ReceivesMessages(t *testing.T) {
	blockCh := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		msg := "event: started\ndata: {\"download_id\":\"test-1\",\"filename\":\"test.txt\"}\n\n"
		_, _ = w.Write([]byte(msg))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(blockCh)

	svc, _ := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
	t.Cleanup(func() { _ = svc.Shutdown() })

	ch, cleanup, err := svc.StreamEvents(context.Background())
	if err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	defer cleanup()

	select {
	case msg := <-ch:
		startedMsg := msg
		ok := true
		if !ok {
			t.Errorf("expected DownloadStartedMsg, got %T", msg)
		}
		if startedMsg.DownloadID != "test-1" {
			t.Errorf("expected DownloadID test-1, got %s", startedMsg.DownloadID)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("timed out waiting for message")
	}
}

func TestRemoteSettingsKeepServerPaths(t *testing.T) {
	for _, category := range []bool{false, true} {
		t.Run(map[bool]string{false: "default_directory", true: "category_directory"}[category], func(t *testing.T) {
			s := config.DefaultSettings()
			s.General.DefaultDownloadDir.Value = ""
			s.Categories.Categories = nil
			serverPath := filepath.Join(t.TempDir(), "exists-only-on-server")
			if category {
				s.Categories.Categories = []config.Category{{Name: "Remote", Pattern: ".*", Path: serverPath}}
			} else {
				s.General.DefaultDownloadDir.Value = serverPath
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(s) }))
			defer ts.Close()
			svc, err := NewRemoteDownloadService(ts.URL, "token", HTTPClientOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = svc.Shutdown() }()
			if _, err := svc.GetSettings(); err != nil {
				t.Fatalf("client rejected server path: %v", err)
			}
		})
	}
}

func TestRemoteSettingsPatchPreservesConflictError(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch {
					t.Errorf("expected PATCH, got %s", r.Method)
				}
				http.Error(w, "daemon response details", status)
			}))
			defer server.Close()
			svc, err := NewRemoteDownloadService(server.URL, "test-token", HTTPClientOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = svc.Shutdown() }()
			_, err = svc.PatchSettings(config.SettingsPatch{})
			if errors.Is(err, config.ErrSettingsConflict) != (status == http.StatusConflict) {
				t.Fatalf("incorrect conflict classification: %v", err)
			}
			var responseErr *apiError
			if !errors.As(err, &responseErr) || responseErr.StatusCode != status || !strings.Contains(responseErr.Body, "daemon response details") {
				t.Fatalf("lost API status or response: %v", err)
			}
		})
	}
}

func newTestRemoteService(t *testing.T, handler http.HandlerFunc) *RemoteDownloadService {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	svc, err := NewRemoteDownloadService(ts.URL, "test-token", HTTPClientOptions{})
	if err != nil {
		t.Fatalf("NewRemoteDownloadService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	return svc
}

func assertRequestAuth(t *testing.T, r *http.Request, expectJSONContentType bool) {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer test-token")
	}
	gotCT := r.Header.Get("Content-Type")
	if expectJSONContentType {
		if gotCT != "application/json" {
			t.Errorf("Content-Type = %q, want %q", gotCT, "application/json")
		}
		return
	}
	if gotCT != "" {
		t.Errorf("Content-Type = %q, want empty", gotCT)
	}
}

func assertAPIError(t *testing.T, err error, wantStatus int, wantBodySubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with status %d, got nil", wantStatus)
	}
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *apiError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != wantStatus {
		t.Fatalf("apiError.StatusCode = %d, want %d", apiErr.StatusCode, wantStatus)
	}
	if wantBodySubstr != "" && !strings.Contains(apiErr.Body, wantBodySubstr) {
		t.Fatalf("apiError.Body = %q, want substring %q", apiErr.Body, wantBodySubstr)
	}
}

func TestRemoteDownloadService_RequestAuthHeadersAndErrorTruncation(t *testing.T) {
	t.Run("GET omits content type and sends bearer auth", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			_, _ = w.Write([]byte(`[]`))
		})
		if _, err := svc.List(); err != nil {
			t.Fatalf("List: %v", err)
		}
	})

	t.Run("POST with body sets JSON content type", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, true)
			_, _ = w.Write([]byte(`{"id":"dl-1"}`))
		})
		if _, err := svc.Add("https://example.com/file.bin", "/tmp", "file.bin", nil, nil, false, 0, 0); err != nil {
			t.Fatalf("Add: %v", err)
		}
	})

	t.Run("POST without body omits content type", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			w.WriteHeader(http.StatusOK)
		})
		if err := svc.Pause("dl-1"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
	})

	t.Run("error body truncated to 1 KiB", func(t *testing.T) {
		oversized := strings.Repeat("x", utils.KiB+250)
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, oversized)
		})
		_, err := svc.List()
		assertAPIError(t, err, http.StatusInternalServerError, "")
		var apiErr *apiError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *apiError, got %T", err)
		}
		if len(apiErr.Body) != utils.KiB {
			t.Fatalf("len(apiErr.Body) = %d, want %d", len(apiErr.Body), utils.KiB)
		}
		if apiErr.Body != strings.Repeat("x", utils.KiB) {
			t.Fatalf("apiErr.Body was not truncated cleanly to 1 KiB")
		}
		if !strings.HasPrefix(apiErr.Error(), "API error 500: ") {
			t.Fatalf("unexpected Error() string: %q", apiErr.Error())
		}
	})
}

func TestRemoteDownloadService_ListAndHistory(t *testing.T) {
	t.Run("List decodes statuses", func(t *testing.T) {
		want := []types.DownloadStatus{
			{
				ID:         "dl-1",
				URL:        "https://example.com/a.iso",
				Filename:   "a.iso",
				TotalSize:  2048,
				Downloaded: 1024,
				Progress:   50,
				Status:     "downloading",
			},
			{
				ID:         "dl-2",
				URL:        "https://example.com/b.iso",
				Filename:   "b.iso",
				TotalSize:  4096,
				Downloaded: 4096,
				Progress:   100,
				Status:     "completed",
			},
		}
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			if r.Method != http.MethodGet || r.URL.Path != "/list" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			_ = json.NewEncoder(w).Encode(want)
		})

		got, err := svc.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("List() = %+v, want %+v", got, want)
		}
	})

	t.Run("ListContext decodes statuses", func(t *testing.T) {
		want := []types.DownloadStatus{{ID: "dl-ctx", URL: "https://example.com/c.bin", Filename: "c.bin", Status: "paused"}}
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			if r.Method != http.MethodGet || r.URL.Path != "/list" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			_ = json.NewEncoder(w).Encode(want)
		})

		got, err := svc.ListContext(context.Background())
		if err != nil {
			t.Fatalf("ListContext: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ListContext() = %+v, want %+v", got, want)
		}
	})

	t.Run("ListContext honors service shutdown", func(t *testing.T) {
		started := make(chan struct{})
		// Deferred calls run before t.Cleanup, so this unblocks the handler before the server closes.
		release := make(chan struct{})
		defer close(release)
		var once sync.Once
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.ListContext(context.Background())
			errCh <- err
		}()

		select {
		case <-started:
		case err := <-errCh:
			t.Fatalf("ListContext returned before the request reached the server: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the ListContext request")
		}
		if err := svc.Shutdown(); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ListContext after Shutdown = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ListContext did not return after Shutdown")
		}
	})

	t.Run("List HTTP error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
		_, err := svc.List()
		assertAPIError(t, err, http.StatusUnauthorized, "unauthorized")
	})

	t.Run("List malformed JSON", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{not-json`))
		})
		if _, err := svc.List(); err == nil {
			t.Fatal("expected JSON decode error, got nil")
		}
	})

	t.Run("History decodes records", func(t *testing.T) {
		want := []types.DownloadRecord{
			{
				ID:         "hist-1",
				URLHash:    "hash-1",
				URL:        "https://example.com/archive.tar.gz",
				Filename:   "archive.tar.gz",
				OutputPath: "/downloads",
				DestPath:   "/downloads/archive.tar.gz",
				TotalSize:  8192,
				Downloaded: 8192,
				Status:     "completed",
				CreatedAt:  1700000000,
			},
		}
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			if r.Method != http.MethodGet || r.URL.Path != "/history" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			_ = json.NewEncoder(w).Encode(want)
		})

		got, err := svc.History()
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("History() = %+v, want %+v", got, want)
		}
	})

	t.Run("History HTTP error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		})
		_, err := svc.History()
		assertAPIError(t, err, http.StatusServiceUnavailable, "db unavailable")
	})

	t.Run("History malformed JSON", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[{"broken"`))
		})
		if _, err := svc.History(); err == nil {
			t.Fatal("expected JSON decode error, got nil")
		}
	})
}

func TestRemoteDownloadService_GetStatus(t *testing.T) {
	t.Run("decodes status and query escapes id", func(t *testing.T) {
		id := "id with/spaces&more=1+2"
		want := &types.DownloadStatus{
			ID:         id,
			URL:        "https://example.com/item.zip",
			Filename:   "item.zip",
			TotalSize:  1000,
			Downloaded: 250,
			Progress:   25,
			Status:     "downloading",
		}
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			assertRequestAuth(t, r, false)
			if r.Method != http.MethodGet || r.URL.Path != "/download" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			wantRawQuery := "id=" + url.QueryEscape(id)
			if r.URL.RawQuery != wantRawQuery {
				t.Errorf("RawQuery = %q, want %q", r.URL.RawQuery, wantRawQuery)
			}
			_ = json.NewEncoder(w).Encode(want)
		})

		got, err := svc.GetStatus(id)
		if err != nil {
			t.Fatalf("GetStatus: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("GetStatus() = %+v, want %+v", got, want)
		}
	})

	t.Run("HTTP error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		})
		_, err := svc.GetStatus("missing")
		assertAPIError(t, err, http.StatusNotFound, "not found")
	})

	t.Run("malformed JSON", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{bad-json`))
		})
		if _, err := svc.GetStatus("id-1"); err == nil {
			t.Fatal("expected JSON decode error, got nil")
		}
	})
}

func TestRemoteDownloadService_AddAndAddWithID(t *testing.T) {
	tests := []struct {
		name               string
		withID             bool
		id                 string
		isExplicitCategory bool
		workers            int
		minChunkSize       int64
		wantID             string
	}{
		{
			name:               "Add omits id and non-positive optional fields",
			withID:             false,
			isExplicitCategory: false,
			workers:            0,
			minChunkSize:       0,
			wantID:             "server-gen-1",
		},
		{
			name:               "Add includes positive workers and minChunkSize",
			withID:             false,
			isExplicitCategory: true,
			workers:            4,
			minChunkSize:       1048576,
			wantID:             "server-gen-2",
		},
		{
			name:               "AddWithID sends id and omits negative optional fields",
			withID:             true,
			id:                 "custom-id-1",
			isExplicitCategory: true,
			workers:            -1,
			minChunkSize:       -512,
			wantID:             "custom-id-1",
		},
		{
			name:               "AddWithID includes id and positive optional fields",
			withID:             true,
			id:                 "custom-id-2",
			isExplicitCategory: false,
			workers:            8,
			minChunkSize:       524288,
			wantID:             "custom-id-2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mirrors := []string{"https://mirror.example.com/file.bin"}
			headers := map[string]string{"X-Test": "val"}

			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequestAuth(t, r, true)
				if r.Method != http.MethodPost || r.URL.Path != "/download" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
				}

				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode payload: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}

				if payload["url"] != "https://example.com/file.bin" {
					t.Errorf("payload url = %v", payload["url"])
				}
				if payload["path"] != "/downloads" {
					t.Errorf("payload path = %v", payload["path"])
				}
				if payload["filename"] != "file.bin" {
					t.Errorf("payload filename = %v", payload["filename"])
				}
				if want := []any{mirrors[0]}; !reflect.DeepEqual(payload["mirrors"], want) {
					t.Errorf("payload mirrors = %v, want %v", payload["mirrors"], want)
				}
				if want := map[string]any{"X-Test": headers["X-Test"]}; !reflect.DeepEqual(payload["headers"], want) {
					t.Errorf("payload headers = %v, want %v", payload["headers"], want)
				}
				if payload["skip_approval"] != true {
					t.Errorf("payload skip_approval = %v, want true", payload["skip_approval"])
				}
				if payload["is_explicit_category"] != tc.isExplicitCategory {
					t.Errorf("payload is_explicit_category = %v, want %v", payload["is_explicit_category"], tc.isExplicitCategory)
				}

				if id, ok := payload["id"]; ok {
					t.Errorf("payload unexpectedly contained id: %v", id)
				}
				wantQuery := ""
				if tc.withID {
					wantQuery = "id=" + url.QueryEscape(tc.id)
				}
				if r.URL.RawQuery != wantQuery {
					t.Errorf("RawQuery = %q, want %q", r.URL.RawQuery, wantQuery)
				}

				gotWorkers, hasWorkers := payload["workers"]
				if tc.workers > 0 {
					if !hasWorkers || gotWorkers != float64(tc.workers) {
						t.Errorf("payload workers = (%v, %v), want (%d, true)", gotWorkers, hasWorkers, tc.workers)
					}
				} else if hasWorkers {
					t.Errorf("payload unexpectedly contained workers: %v", gotWorkers)
				}

				gotChunk, hasChunk := payload["min_chunk_size"]
				if tc.minChunkSize > 0 {
					if !hasChunk || gotChunk != float64(tc.minChunkSize) {
						t.Errorf("payload min_chunk_size = (%v, %v), want (%d, true)", gotChunk, hasChunk, tc.minChunkSize)
					}
				} else if hasChunk {
					t.Errorf("payload unexpectedly contained min_chunk_size: %v", gotChunk)
				}

				_ = json.NewEncoder(w).Encode(map[string]string{"id": tc.wantID})
			})

			var (
				gotID string
				err   error
			)
			if tc.withID {
				gotID, err = svc.AddWithID("https://example.com/file.bin", "/downloads", "file.bin", mirrors, headers, tc.id, tc.isExplicitCategory, tc.workers, tc.minChunkSize)
			} else {
				gotID, err = svc.Add("https://example.com/file.bin", "/downloads", "file.bin", mirrors, headers, tc.isExplicitCategory, tc.workers, tc.minChunkSize)
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotID != tc.wantID {
				t.Fatalf("returned id = %q, want %q", gotID, tc.wantID)
			}
		})
	}

	t.Run("Add HTTP error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "invalid url", http.StatusBadRequest)
		})
		gotID, err := svc.Add("bad", "/downloads", "file.bin", nil, nil, false, 0, 0)
		if gotID != "" {
			t.Fatalf("expected empty id on error, got %q", gotID)
		}
		assertAPIError(t, err, http.StatusBadRequest, "invalid url")
	})

	t.Run("Add malformed JSON", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{invalid`))
		})
		if gotID, err := svc.Add("https://example.com/file.bin", "/downloads", "file.bin", nil, nil, false, 0, 0); err == nil || gotID != "" {
			t.Fatalf("expected decode error and empty id, got id=%q err=%v", gotID, err)
		}
	})

	t.Run("AddWithID HTTP error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "duplicate id", http.StatusConflict)
		})
		gotID, err := svc.AddWithID("https://example.com/file.bin", "/downloads", "file.bin", nil, nil, "dup-id", false, 0, 0)
		if gotID != "" {
			t.Fatalf("expected empty id on error, got %q", gotID)
		}
		assertAPIError(t, err, http.StatusConflict, "duplicate id")
	})

	t.Run("AddWithID malformed JSON", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{invalid`))
		})
		if gotID, err := svc.AddWithID("https://example.com/file.bin", "/downloads", "file.bin", nil, nil, "id-1", false, 0, 0); err == nil || gotID != "" {
			t.Fatalf("expected decode error and empty id, got id=%q err=%v", gotID, err)
		}
	})
}

func TestRemoteDownloadService_LifecycleActions(t *testing.T) {
	specialID := "dl/with spaces&special=1"
	newURL := "https://example.com/updated.bin"

	actions := []struct {
		name     string
		method   string
		path     string
		wantJSON bool
		call     func(svc *RemoteDownloadService) error
	}{
		{
			name:     "Pause",
			method:   http.MethodPost,
			path:     "/pause",
			wantJSON: false,
			call:     func(svc *RemoteDownloadService) error { return svc.Pause(specialID) },
		},
		{
			name:     "Resume",
			method:   http.MethodPost,
			path:     "/resume",
			wantJSON: false,
			call:     func(svc *RemoteDownloadService) error { return svc.Resume(specialID) },
		},
		{
			name:     "Delete",
			method:   http.MethodPost,
			path:     "/delete",
			wantJSON: false,
			call:     func(svc *RemoteDownloadService) error { return svc.Delete(specialID) },
		},
		{
			name:     "Purge",
			method:   http.MethodPost,
			path:     "/purge",
			wantJSON: false,
			call:     func(svc *RemoteDownloadService) error { return svc.Purge(specialID) },
		},
		{
			name:     "UpdateURL",
			method:   http.MethodPut,
			path:     "/update-url",
			wantJSON: true,
			call:     func(svc *RemoteDownloadService) error { return svc.UpdateURL(specialID, newURL) },
		},
	}

	for _, tc := range actions {
		t.Run(tc.name+" success", func(t *testing.T) {
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequestAuth(t, r, tc.wantJSON)
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("request = %s %s, want %s %s", r.Method, r.URL.Path, tc.method, tc.path)
				}
				wantRawQuery := "id=" + url.QueryEscape(specialID)
				if r.URL.RawQuery != wantRawQuery {
					t.Errorf("RawQuery = %q, want %q", r.URL.RawQuery, wantRawQuery)
				}
				if tc.wantJSON {
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode body: %v", err)
					} else if body["url"] != newURL || len(body) != 1 {
						t.Errorf("body = %v, want map[url:%s]", body, newURL)
					}
				}
				w.WriteHeader(http.StatusOK)
			})

			if err := tc.call(svc); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
		})

		t.Run(tc.name+" HTTP error", func(t *testing.T) {
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, tc.name+" failed", http.StatusInternalServerError)
			})
			assertAPIError(t, tc.call(svc), http.StatusInternalServerError, tc.name+" failed")
		})
	}
}

func TestRemoteDownloadService_ResumeBatch(t *testing.T) {
	t.Run("empty slice makes no requests", func(t *testing.T) {
		var hit atomic.Bool
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			hit.Store(true)
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.String())
		})

		if errs := svc.ResumeBatch(nil); len(errs) != 0 {
			t.Fatalf("ResumeBatch(nil) len = %d, want 0", len(errs))
		}
		if errs := svc.ResumeBatch([]string{}); len(errs) != 0 {
			t.Fatalf("ResumeBatch([]) len = %d, want 0", len(errs))
		}
		if hit.Load() {
			t.Fatal("expected zero HTTP requests for empty ResumeBatch")
		}
	})

	t.Run("legacy fallback preserves order and continues after errors", func(t *testing.T) {
		ids := []string{"ok-1", "fail/2", "ok-3", "fail 4"}
		wantQueries := make([]string, 0, len(ids))
		for _, id := range ids {
			wantQueries = append(wantQueries, "id="+url.QueryEscape(id))
		}

		var mu sync.Mutex
		var gotQueries []string
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resume/batch" {
				assertRequestAuth(t, r, true)
				if r.Method != http.MethodPost {
					t.Errorf("batch method = %s, want POST", r.Method)
				}
				http.Error(w, "batch unsupported", http.StatusMethodNotAllowed)
				return
			}
			assertRequestAuth(t, r, false)
			if r.Method != http.MethodPost || r.URL.Path != "/resume" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			mu.Lock()
			gotQueries = append(gotQueries, r.URL.RawQuery)
			mu.Unlock()

			switch r.URL.Query().Get("id") {
			case "fail/2":
				http.Error(w, "missing download", http.StatusNotFound)
			case "fail 4":
				http.Error(w, "resume error", http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusOK)
			}
		})

		errs := svc.ResumeBatch(ids)
		if len(errs) != len(ids) {
			t.Fatalf("len(errs) = %d, want %d", len(errs), len(ids))
		}
		if errs[0] != nil {
			t.Fatalf("errs[0] = %v, want nil", errs[0])
		}
		assertAPIError(t, errs[1], http.StatusNotFound, "missing download")
		if errs[2] != nil {
			t.Fatalf("errs[2] = %v, want nil", errs[2])
		}
		assertAPIError(t, errs[3], http.StatusInternalServerError, "resume error")

		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(gotQueries, wantQueries) {
			t.Fatalf("observed raw queries = %v, want %v", gotQueries, wantQueries)
		}
	})
}

func TestRemoteDownloadService_ClearCompletedAndFailed(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		call     func(svc *RemoteDownloadService) (int64, error)
	}{
		{
			name:     "ClearCompleted",
			endpoint: "/clear-completed",
			call:     func(svc *RemoteDownloadService) (int64, error) { return svc.ClearCompleted() },
		},
		{
			name:     "ClearFailed",
			endpoint: "/clear-failed",
			call:     func(svc *RemoteDownloadService) (int64, error) { return svc.ClearFailed() },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+" success", func(t *testing.T) {
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequestAuth(t, r, false)
				if r.Method != http.MethodPost || r.URL.Path != tc.endpoint {
					t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, tc.endpoint)
				}
				_, _ = w.Write([]byte(`{"deleted":7}`))
			})

			deleted, err := tc.call(svc)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if deleted != 7 {
				t.Fatalf("deleted = %d, want 7", deleted)
			}
		})

		t.Run(tc.name+" HTTP error", func(t *testing.T) {
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "clear failed", http.StatusInternalServerError)
			})
			deleted, err := tc.call(svc)
			if deleted != 0 {
				t.Fatalf("deleted = %d, want 0", deleted)
			}
			assertAPIError(t, err, http.StatusInternalServerError, "clear failed")
		})

		t.Run(tc.name+" malformed JSON", func(t *testing.T) {
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{invalid`))
			})
			if deleted, err := tc.call(svc); err == nil || deleted != 0 {
				t.Fatalf("expected decode error and 0 deleted, got deleted=%d err=%v", deleted, err)
			}
		})
	}
}

func TestRemoteDownloadService_AssignCategory(t *testing.T) {
	t.Run("200 OK sends escaped id and JSON body", func(t *testing.T) {
		for _, move := range []bool{true, false} {
			id := "dl/cat spaces&1"
			category := "archives"
			svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
				assertRequestAuth(t, r, true)
				if r.Method != http.MethodPut || r.URL.Path != "/category" {
					t.Errorf("request = %s %s, want PUT /category", r.Method, r.URL.String())
				}
				wantRawQuery := "id=" + url.QueryEscape(id)
				if r.URL.RawQuery != wantRawQuery {
					t.Errorf("RawQuery = %q, want %q", r.URL.RawQuery, wantRawQuery)
				}
				var payload struct {
					Category string `json:"category"`
					Move     bool   `json:"move"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode payload: %v", err)
				} else if payload.Category != category || payload.Move != move {
					t.Errorf("payload = %+v, want category=%q move=%v", payload, category, move)
				}
				w.WriteHeader(http.StatusOK)
			})

			if err := svc.AssignCategory(id, category, move); err != nil {
				t.Fatalf("AssignCategory(move=%v): %v", move, err)
			}
		}
	})

	t.Run("4xx returns apiError", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unknown download", http.StatusNotFound)
		})
		assertAPIError(t, svc.AssignCategory("missing", "videos", false), http.StatusNotFound, "unknown download")
	})

	t.Run("204 No Content returns formatted category error", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		err := svc.AssignCategory("dl-1", "videos", true)
		if err == nil {
			t.Fatal("expected error for 204 No Content, got nil")
		}
		if err.Error() != "category update failed (HTTP 204): " {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), "category update failed (HTTP 204): ")
		}
	})

	t.Run("non-200 2xx trims response body", func(t *testing.T) {
		svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "  pending move \n")
		})
		err := svc.AssignCategory("dl-1", "videos", true)
		if err == nil {
			t.Fatal("expected error for 202 Accepted, got nil")
		}
		if err.Error() != "category update failed (HTTP 202): pending move" {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), "category update failed (HTTP 202): pending move")
		}
	})
}

func TestRemoteDownloadService_PublishUnsupported(t *testing.T) {
	var hit atomic.Bool
	svc := newTestRemoteService(t, func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.String())
	})

	err := svc.Publish(types.DownloadEvent{
		Type:       types.EventStarted,
		DownloadID: "dl-1",
	})
	if err == nil {
		t.Fatal("expected error from Publish, got nil")
	}
	if err.Error() != "publish not supported for remote service" {
		t.Fatalf("err.Error() = %q, want %q", err.Error(), "publish not supported for remote service")
	}
	if hit.Load() {
		t.Fatal("Publish unexpectedly issued an HTTP request")
	}
}
