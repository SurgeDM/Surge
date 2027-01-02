//go:build !windows

package utils

import (
	"os/exec"
	"runtime"
)

// openWithSystem opens a path or URL with its default application.
func openWithSystem(target string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	cmd := exec.Command(opener, target)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap the opener without blocking the caller.
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
