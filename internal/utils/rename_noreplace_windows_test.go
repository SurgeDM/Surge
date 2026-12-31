package utils

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestRenameNoReplaceRetriesWindowsSharingViolation(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "working"), filepath.Join(dir, "final")
	if err := os.WriteFile(source, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	from, err := renamePathUTF16(source)
	if err != nil {
		t.Fatal(err)
	}
	to, err := renamePathUTF16(target)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(from, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = windows.CloseHandle(handle) })
	t.Cleanup(release)
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("native rename error = %v, want sharing violation", err)
	}
	timer := time.AfterFunc(100*time.Millisecond, release)
	t.Cleanup(func() { timer.Stop() })
	if err := RenameNoReplace(source, target); err != nil {
		t.Fatal(err)
	}
}
