//go:build windows

package utils

import (
	"os"

	"golang.org/x/sys/windows"
)

// MarkSparse flags the file as sparse so that a write past the last written
// byte does not make NTFS zero-fill everything before it. It returns an error
// on filesystems without sparse support (FAT32, exFAT, some network shares).
func MarkSparse(file *os.File) error {
	var returned uint32
	return windows.DeviceIoControl(windows.Handle(file.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil)
}
