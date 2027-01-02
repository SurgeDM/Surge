package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenFile opens a file in the system's default file explorer or editor.
func OpenFile(path string) error {
	if path == "" {
		return fmt.Errorf("path is empty")
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if info.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}

	return openWithSystem(path)
}

// OpenContainingFolder opens the containing folder of a file in the system's
// default file explorer, with the file selected where the platform supports it.
func OpenContainingFolder(path string) error {
	if path == "" {
		return fmt.Errorf("path is empty")
	}

	targetPath := path
	if info, err := os.Stat(path); err == nil {
		if !info.IsDir() {
			if revealFile(path) == nil {
				return nil
			}
			targetPath = filepath.Dir(path)
		}
	} else {
		targetPath = filepath.Dir(path)
	}

	if targetPath == "" || targetPath == "." {
		return fmt.Errorf("cannot resolve containing folder for %q", path)
	}

	if _, err := os.Stat(targetPath); err != nil {
		return err
	}

	return openWithSystem(targetPath)
}

// OpenBrowser opens a URL in the system's default web browser.
func OpenBrowser(url string) error {
	if strings.TrimSpace(url) == "" {
		return fmt.Errorf("url is empty")
	}
	return openWithSystem(url)
}

// Run executes an executable with the given arguments and environment.
// On Unix-like systems, it replaces the current process using syscall.Exec.
// On Windows, it starts a new process and exits the current one.
func Run(executable string, args []string, env []string) error {
	return run(executable, args, env)
}
