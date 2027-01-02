//go:build windows

package utils

import (
	"runtime"

	"golang.org/x/sys/windows"
)

// openWithSystem opens a path or URL with its default application. Target can
// contain a server-supplied filename, so it goes to the shell API as a single
// value. Never pass it through cmd.exe, which would interpret characters such
// as & and %.
func openWithSystem(target string) error {
	// COM is initialized per OS thread, and shell handlers may need it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const coinitApartmentThreaded = 0x2
	if hr, _, _ := ole32.NewProc("CoInitializeEx").Call(0, coinitApartmentThreaded); int32(hr) >= 0 {
		defer ole32.NewProc("CoUninitialize").Call()
	}

	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}
