package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SurgeDM/Surge/internal/version"
)

func TestPrepareWindowsSetup(t *testing.T) {
	const setupName = "Surge_1.2.0_windows_setup.exe"
	const setupBody = "Windows installer fixture"
	for _, tc := range []struct {
		name      string
		wantError string
	}{
		{name: "verified"},
		{name: "checksum mismatch", wantError: "checksum mismatch"},
		{name: "missing setup", wantError: "no Windows Setup asset"},
		{name: "missing checksum", wantError: "no Windows Setup checksum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest":
					base := "http://" + r.Host
					assets := []version.GitHubAsset{{Name: "Surge_1.2.0_windows_amd64.zip"}}
					if tc.name != "missing setup" {
						assets = append(assets, version.GitHubAsset{Name: setupName, BrowserDownloadURL: base + "/setup"})
					}
					if tc.name != "missing checksum" {
						assets = append(assets, version.GitHubAsset{Name: setupName + ".sha256", BrowserDownloadURL: base + "/checksum"})
					}
					_ = json.NewEncoder(w).Encode(version.GitHubRelease{TagName: "v1.2.0", Assets: assets})
				case "/setup":
					_, _ = fmt.Fprint(w, setupBody)
				case "/checksum":
					body := setupBody
					if tc.name == "checksum mismatch" {
						body = "different installer"
					}
					_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte(body)), setupName)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			cache := t.TempDir()
			target := filepath.Join(cache, "surge-setup.exe")
			if err := os.WriteFile(target, []byte("previous setup"), 0o600); err != nil {
				t.Fatal(err)
			}
			opts := Options{
				CurrentVersion: "1.1.0",
				Client:         server.Client(),
				VersionUpdater: &version.Updater{Client: server.Client(), APIURL: server.URL + "/latest"},
			}
			got, err := prepareWindowsSetup(context.Background(), opts, cache)
			body, readErr := os.ReadFile(target)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || got != "" || string(body) != "previous setup" {
					t.Fatalf("got path %q, error %v, cached file %q", got, err, body)
				}
				return
			}
			if err != nil || got != target || string(body) != setupBody {
				t.Fatalf("got path %q, error %v, cached file %q", got, err, body)
			}
		})
	}
}
