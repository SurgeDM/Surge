package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/types"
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
