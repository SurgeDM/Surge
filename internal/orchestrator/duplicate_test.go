package orchestrator

import (
	"testing"

	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func TestCheckForDuplicateIgnoresSchemeCase(t *testing.T) {
	testutil.SetupStateDB(t)
	testutil.SeedMasterList(t, types.DownloadRecord{ID: "saved", URL: "https://example.com/saved.zip", Status: "paused"})
	testutil.SeedMasterList(t, types.DownloadRecord{ID: "upper", URL: "HTTPS://example.com/Upper/", Status: "completed"})
	active := func() map[string]*types.DownloadRecord {
		return map[string]*types.DownloadRecord{"active": {ID: "active", URL: "https://example.com/File.zip"}}
	}
	for url, want := range map[string]bool{
		"HTTPS://example.com/File.zip":  true,
		"HTTPS://example.com/saved.zip": true,
		"HTTPS://example.com/Upper/":    true,
		"https://example.com/Upper":     true,
		"https://example.com/upper":     false,
		"https://example.com/file.zip":  false,
	} {
		if got := CheckForDuplicate(url, active) != nil; got != want {
			t.Errorf("duplicate(%q) = %t, want %t", url, got, want)
		}
	}
}
