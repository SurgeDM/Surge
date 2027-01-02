package concurrent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
	"golang.org/x/sys/windows"
)

func TestSetupTasks_NewDownloadIsSparseOnWindows(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "new.bin"+types.IncompleteSuffix))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	var volumeFlags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, &volumeFlags, nil, 0); err != nil {
		t.Fatalf("failed to read volume flags: %v", err)
	}
	if volumeFlags&windows.FILE_SUPPORTS_SPARSE_FILES == 0 {
		t.Skip("filesystem does not support sparse files")
	}

	const fileSize = int64(8 * utils.MiB)
	d := &ConcurrentDownloader{Runtime: &types.RuntimeConfig{}}
	if _, err := d.setupTasks("", fileSize, fileSize/2, 2, f, nil, false); err != nil {
		t.Fatalf("setupTasks failed: %v", err)
	}

	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != fileSize {
		t.Errorf("file size = %d, want %d", info.Size(), fileSize)
	}
	attrs := info.Sys().(*syscall.Win32FileAttributeData).FileAttributes
	if attrs&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
		t.Error("working file is not sparse; NTFS zero-fills it up to the highest written offset")
	}
}
