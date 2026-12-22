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
	dir := t.TempDir()
	create := func(name string) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	if err := utils.MarkSparse(create("probe")); err != nil {
		t.Skipf("filesystem does not support sparse files: %v", err)
	}

	const fileSize = int64(8 * utils.MiB)
	f := create("new.bin" + types.IncompleteSuffix)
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
