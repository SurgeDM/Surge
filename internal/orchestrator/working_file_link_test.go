//go:build !windows

package orchestrator

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkingFileLinkReleaseSurvivesParentRename(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "downloads")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(parent, "file.surge")
	if err := os.WriteFile(partial, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := linkWorkingFile(partial)
	if err != nil {
		t.Fatal(err)
	}
	link := identity.(*workingFileLink)
	t.Cleanup(func() { _ = link.Close() })
	if err := os.Remove(partial); err != nil {
		t.Fatal(err)
	}
	renamed := filepath.Join(root, "renamed")
	if err := os.Rename(parent, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Stat(); err != nil {
		t.Fatalf("stat identity after rename: %v", err)
	}
	if err := link.release(); err != nil {
		t.Fatalf("release identity after rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(renamed, link.name)); !os.IsNotExist(err) {
		t.Fatalf("cleanup directory remains: %v", err)
	}
}

func TestRemovalRetriesHardLinkReleaseWithoutRemovingReplacement(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove entries from a read-only directory")
	}
	dir := t.TempDir()
	partial := filepath.Join(dir, "file.surge")
	if err := os.WriteFile(partial, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := linkWorkingFile(partial)
	if err != nil {
		t.Fatal(err)
	}
	link := identity.(*workingFileLink)
	cleanup := &removalCleanup{metadataDeleted: true, files: []removalFile{{path: partial, identity: link}}}
	t.Cleanup(cleanup.close)
	private := filepath.Join(dir, link.name)
	if err := os.Chmod(private, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0700) })

	if err := cleanup.remove(retryFileRemoval); err == nil {
		t.Fatal("removal succeeded with the private link still present")
	}
	if _, err := os.Lstat(partial); !os.IsNotExist(err) {
		t.Fatalf("original path remains: %v", err)
	}
	if _, err := link.Stat(); err != nil {
		t.Fatalf("failed release lost the identity: %v", err)
	}

	if err := os.WriteFile(partial, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.remove(retryFileRemoval); err != nil {
		t.Fatalf("retry cleanup: %v", err)
	}
	if data, err := os.ReadFile(partial); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement = %q, %v", data, err)
	}
	if _, err := os.Stat(private); !os.IsNotExist(err) {
		t.Fatalf("cleanup directory survives retry: %v", err)
	}
}
