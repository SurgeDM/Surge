package store

import (
	"testing"

	"github.com/SurgeDM/Surge/internal/types"
)

func TestCheckDownloadExistsPreservesQuerySlashes(t *testing.T) {
	setupTestDB(t)
	entry := types.DownloadRecord{ID: "query-test", Status: "paused", URL: "https://example.com/file/?token=/"}
	if err := AddToMasterList(entry); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://example.com/file?token=/", true},
		{"https://example.com/file?token=", false},
	} {
		got, err := CheckDownloadExists(tc.url)
		if err != nil || got != tc.want {
			t.Errorf("CheckDownloadExists(%q) = %v, %v; want %v, nil", tc.url, got, err, tc.want)
		}
	}
}
