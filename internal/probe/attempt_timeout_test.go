package probe_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestProbeServer_InternalTimeoutWhileReadingBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Use a dedicated pool key and an in-memory connection so the probe
		// timeout advances on the test clock while the body is stalled.
		cfg := &types.RuntimeConfig{CustomDNS: "timeout.test"}
		tr := transport.DefaultNetworkPool.AcquireTransport("", cfg.CustomDNS, 0)
		defer transport.DefaultNetworkPool.ReleaseTransport(tr)
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() })
			go func() {
				if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
					t.Error(err)
					return
				}
				if _, err := io.WriteString(server, "HTTP/1.1 206 Partial Content\r\n"+
					"Content-Range: bytes 0-0/1000\r\nContent-Length: 1\r\n\r\n"); err != nil {
					t.Error(err)
				}
			}()
			return client, nil
		}

		result, err := probe.ProbeServerWithProxy(t.Context(), "http://example.test/file", "", nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !result.SupportsRange || result.FileSize != 1000 {
			t.Fatalf("expected range metadata after internal timeout, got %+v", result)
		}
	})
}
