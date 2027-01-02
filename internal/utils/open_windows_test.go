//go:build windows

package utils

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenWithSystem_DoesNotInterpretFilename(t *testing.T) {
	// The targets do not exist, so nothing is launched. If the name reached
	// cmd.exe, it would run payload.bat from the working directory.
	for _, name := range []string{
		"&payload&.pdf",
		"a%CMDCMDLINE%&payload&.pdf",
	} {
		t.Run(name, func(t *testing.T) {
			workDir := t.TempDir()
			t.Chdir(workDir)
			if err := os.WriteFile("payload.bat", []byte("@echo off\r\necho ran> marker\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := openWithSystem(filepath.Join(workDir, name)); err == nil {
				t.Error("expected an error for a file that does not exist")
			}
			if _, err := os.Stat("marker"); !os.IsNotExist(err) {
				t.Fatalf("filename was interpreted as a command: stat marker: %v", err)
			}
		})
	}
}
