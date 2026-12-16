package orchestrator

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/testutil"
	"github.com/SurgeDM/Surge/internal/types"
)

func replaceFinalizeHook[T any](t *testing.T, target *T, replacement T) {
	t.Helper()
	previous := *target
	*target = replacement
	t.Cleanup(func() { *target = previous })
}

func finalizeTestPaths(t *testing.T, name string) (dir, finalPath, surgePath string) {
	t.Helper()
	dir = t.TempDir()
	finalPath = filepath.Join(dir, name)
	return dir, finalPath, finalPath + types.IncompleteSuffix
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireFileContent(t *testing.T, path, expected string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != expected {
		t.Fatalf("%s content = %q, %v; want %q", path, data, err, expected)
	}
}

func requirePathNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists or is not readable as absent: %v", path, err)
	}
}

func TestFinalizeDefaultPolicyFailsClosedOnCollisionWithoutOverwrite(t *testing.T) {
	root := testutil.SetupStateDB(t)
	finalPath := filepath.Join(root, "episode.mp4")
	surgePath := finalPath + types.IncompleteSuffix
	writeTestFile(t, finalPath, "existing-v1")
	writeTestFile(t, surgePath, "new-v2")

	url := "https://example.com/episode.mp4"
	id := "collision-fail-closed"
	testutil.SeedMasterList(t, types.DownloadRecord{
		ID: id, URL: url, URLHash: store.URLHash(url), DestPath: finalPath,
		Filename: "episode.mp4", Status: "downloading", TotalSize: 6,
	})

	ch := make(chan types.DownloadEvent, 1)
	mgr := NewLifecycleManager(nil, nil, nil)
	defer mgr.Shutdown()
	ch <- types.DownloadEvent{Type: types.EventComplete, DownloadID: id, Filename: "episode.mp4", Total: 6, Elapsed: time.Second}
	close(ch)
	mgr.StartEventWorker(ch)

	got, err := store.GetDownload(id)
	if err != nil || got == nil {
		t.Fatalf("GetDownload(%s): rec=%v err=%v", id, got, err)
	}
	if got.Status != "error" || got.ErrorCode != "destination_exists" {
		t.Fatalf("Status/ErrorCode = %q/%q, want error/destination_exists", got.Status, got.ErrorCode)
	}
	if got.DestPath != finalPath || got.Filename != "episode.mp4" {
		t.Fatalf("DestPath/Filename mutated: %q / %q", got.DestPath, got.Filename)
	}
	requireFileContent(t, finalPath, "existing-v1")
	requireFileContent(t, surgePath, "new-v2")
	requirePathNotExist(t, filepath.Join(root, "episode(1).mp4"))
}

func TestFinalizeFailureAndIdempotence(t *testing.T) {
	t.Run("terminal error preserves both files", func(t *testing.T) {
		_, finalPath, surgePath := finalizeTestPaths(t, "locked.mp4")
		writeTestFile(t, finalPath, "locked-target")
		writeTestFile(t, surgePath, "unpromoted-work")

		renameErr := errors.New("sharing violation")
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return renameErr })
		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, renameErr) {
			t.Fatalf("finalizeArtifact err = %v, want %v", err, renameErr)
		}
		requireFileContent(t, finalPath, "locked-target")
		requireFileContent(t, surgePath, "unpromoted-work")
	})

	t.Run("missing source succeeds only after legacy publication", func(t *testing.T) {
		_, finalPath, _ := finalizeTestPaths(t, "already_done.mp4")
		writeTestFile(t, finalPath, "done")
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return os.ErrNotExist })
		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); err != nil {
			t.Fatalf("legacy idempotent finalize: %v", err)
		}
	})

	t.Run("artifact policy does not infer success from unrelated final file", func(t *testing.T) {
		_, finalPath, _ := finalizeTestPaths(t, "strict_done.mp4")
		writeTestFile(t, finalPath, "unrelated")
		digest := strings.Repeat("a", 64)
		policy := types.ArtifactPolicy{ExpectedSHA256: digest, SHA256: digest, Verification: "verified"}
		replaceFinalizeHook(t, &renameArtifactNoReplace, func(string, string) error { return os.ErrNotExist })
		if err := finalizeArtifact(finalPath, policy); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("artifact finalize err = %v, want os.ErrNotExist", err)
		}
		requireFileContent(t, finalPath, "unrelated")
	})

	t.Run("terminal errors are not idempotent success", func(t *testing.T) {
		for _, injected := range []error{os.ErrExist, os.ErrPermission} {
			_, finalPath, _ := finalizeTestPaths(t, "vanished_working.mp4")
			writeTestFile(t, finalPath, "existing")
			replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return injected })
			if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, injected) {
				t.Fatalf("injected %v: err=%v", injected, err)
			}
		}
	})

	t.Run("missing source error rejected while working file remains", func(t *testing.T) {
		_, finalPath, surgePath := finalizeTestPaths(t, "both_present.mp4")
		writeTestFile(t, finalPath, "existing")
		writeTestFile(t, surgePath, "working")
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return os.ErrNotExist })
		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("finalizeArtifact err = %v, want os.ErrNotExist", err)
		}
	})

	t.Run("non-regular final file is not idempotent success", func(t *testing.T) {
		_, finalPath, _ := finalizeTestPaths(t, "directory")
		if err := os.Mkdir(finalPath, 0o700); err != nil {
			t.Fatal(err)
		}
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return os.ErrNotExist })
		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("finalizeArtifact err = %v, want os.ErrNotExist", err)
		}
	})
}

func TestFinalizeTwoTierFallback(t *testing.T) {
	linkErrors := []struct {
		name string
		err  error
	}{
		{"unsupported", errors.ErrUnsupported},
		{"eperm", syscall.EPERM},
	}

	for _, tc := range linkErrors {
		t.Run("legacy publishes with fallback rename on "+tc.name, func(t *testing.T) {
			_, finalPath, surgePath := finalizeTestPaths(t, "fallback.mp4")
			writeTestFile(t, surgePath, "renamed-payload")

			fallbackCalled := false
			realFallback := fallbackRenameCompletedFile
			replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return errors.ErrUnsupported })
			replaceFinalizeHook(t, &linkCompletedFile, func(string, string) error { return tc.err })
			replaceFinalizeHook(t, &fallbackRenameCompletedFile, func(src, dst string) error {
				fallbackCalled = true
				return realFallback(src, dst)
			})

			if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); err != nil {
				t.Fatalf("finalizeArtifact(%s): %v", tc.name, err)
			}
			if !fallbackCalled {
				t.Fatal("fallback rename was not invoked")
			}
			requireFileContent(t, finalPath, "renamed-payload")
			requirePathNotExist(t, surgePath)
		})
	}

	t.Run("legacy precheck fails closed when destination exists", func(t *testing.T) {
		_, finalPath, surgePath := finalizeTestPaths(t, "existing.mp4")
		writeTestFile(t, finalPath, "keep-original")
		writeTestFile(t, surgePath, "new-payload")

		fallbackCalled := false
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return errors.ErrUnsupported })
		replaceFinalizeHook(t, &linkCompletedFile, func(string, string) error { return syscall.EPERM })
		replaceFinalizeHook(t, &fallbackRenameCompletedFile, func(src, dst string) error {
			fallbackCalled = true
			return os.Rename(src, dst)
		})

		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, os.ErrExist) {
			t.Fatalf("finalizeArtifact err = %v, want os.ErrExist", err)
		}
		if fallbackCalled {
			t.Fatal("fallback rename ran despite existing destination")
		}
		requireFileContent(t, finalPath, "keep-original")
		requireFileContent(t, surgePath, "new-payload")
	})

	t.Run("artifact policy fails without non-atomic fallback", func(t *testing.T) {
		digest := strings.Repeat("a", 64)
		policies := []struct {
			name   string
			policy types.ArtifactPolicy
		}{
			{"on-exists", types.ArtifactPolicy{OnExists: "fail"}},
			{"digest", types.ArtifactPolicy{ExpectedSHA256: digest, SHA256: digest, Verification: "verified"}},
		}
		for _, tc := range policies {
			t.Run(tc.name, func(t *testing.T) {
				_, finalPath, surgePath := finalizeTestPaths(t, "strict.mp4")
				writeTestFile(t, surgePath, "strict-payload")

				fallbackCalled := false
				replaceFinalizeHook(t, &renameArtifactNoReplace, func(string, string) error { return errors.ErrUnsupported })
				replaceFinalizeHook(t, &linkCompletedFile, func(string, string) error { return syscall.EPERM })
				replaceFinalizeHook(t, &fallbackRenameCompletedFile, func(src, dst string) error {
					fallbackCalled = true
					return os.Rename(src, dst)
				})

				if err := finalizeArtifact(finalPath, tc.policy); !errors.Is(err, syscall.EPERM) {
					t.Fatalf("finalizeArtifact err = %v, want EPERM", err)
				}
				if fallbackCalled {
					t.Fatal("fallback rename ran for strict artifact policy")
				}
				requirePathNotExist(t, finalPath)
				requireFileContent(t, surgePath, "strict-payload")
			})
		}
	})
}

func TestFinalizeCrossDeviceFailsClosed(t *testing.T) {
	crossErrs := []error{syscall.EXDEV}
	if runtime.GOOS == "windows" {
		// Windows MoveFileEx reports ERROR_NOT_SAME_DEVICE rather than EXDEV.
		crossErrs = append(crossErrs, syscall.Errno(17))
	}
	for _, err := range crossErrs {
		if !isCrossDeviceErr(err) {
			t.Fatalf("isCrossDeviceErr(%v) = false", err)
		}
		if isLinkUnsupportedErr(err) {
			t.Fatalf("isLinkUnsupportedErr(%v) = true", err)
		}
	}

	t.Run("rename cross-device error preserves working file", func(t *testing.T) {
		_, finalPath, surgePath := finalizeTestPaths(t, "cross_rename.mp4")
		writeTestFile(t, surgePath, "unmoved")
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return syscall.EXDEV })

		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("finalizeArtifact err = %v, want EXDEV", err)
		}
		requirePathNotExist(t, finalPath)
		requireFileContent(t, surgePath, "unmoved")
	})

	t.Run("link cross-device error does not use fallback rename", func(t *testing.T) {
		_, finalPath, surgePath := finalizeTestPaths(t, "cross_link.mp4")
		writeTestFile(t, surgePath, "unmoved")

		fallbackCalled := false
		replaceFinalizeHook(t, &renameCompletedFile, func(string, string) error { return errors.ErrUnsupported })
		replaceFinalizeHook(t, &linkCompletedFile, func(string, string) error { return syscall.EXDEV })
		replaceFinalizeHook(t, &fallbackRenameCompletedFile, func(src, dst string) error {
			fallbackCalled = true
			return os.Rename(src, dst)
		})

		if err := finalizeArtifact(finalPath, types.ArtifactPolicy{}); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("finalizeArtifact err = %v, want EXDEV", err)
		}
		if fallbackCalled {
			t.Fatal("fallback rename ran for cross-device hard-link failure")
		}
		requirePathNotExist(t, finalPath)
		requireFileContent(t, surgePath, "unmoved")
	})
}
