package probe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbeWaitingForHostDoesNotHoldPermit(t *testing.T) {
	const slowURL = "http://slow.example.test/file"
	releaseHost, err := lockProbeHost(context.Background(), slowURL)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseHost()

	permits := make(chan struct{}, 1)
	permits <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ProbeServerWithLimit(ctx, slowURL, "", nil, nil, permits)
		done <- err
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("blocked probe returned %v, want cancellation", err)
		}
	}()

	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		probeHostLocks.Lock()
		waiting := probeHostLocks.hosts["slow.example.test"].refs == 2
		probeHostLocks.Unlock()
		if waiting {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal("probe never waited on the host gate")
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "fast.bin", time.Time{}, strings.NewReader("data"))
	}))
	defer server.Close()
	fastCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if _, err := ProbeServerWithLimit(fastCtx, server.URL, "", nil, nil, permits); err != nil {
		t.Fatalf("another host could not use the permit: %v", err)
	}
}
