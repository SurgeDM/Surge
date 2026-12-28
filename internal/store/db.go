package store

import (
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	baseDir     string
	configured  bool
	masterMu    sync.RWMutex
	cleanupMu   sync.Mutex
	cleanupOnce sync.Once
)

// Failure events write history and resume details separately. Reject late
// checkpoints after a clear until the ID is admitted again or the store closes.
// Other IDs can still save a standalone checkpoint before a master record exists.
var clearedFailures = make(map[string]bool)

// Configure sets the base directory for the custom state backend.
// It accepts a file path (e.g., legacy downloads.db) for backward compatibility,
// avoiding a massive refactor of all startup paths that pass a database file path.
// It extracts and uses the parent directory for Gob state.
func Configure(path string) {
	masterMu.Lock()
	defer masterMu.Unlock()
	dir := filepath.Dir(path)
	if dir != baseDir {
		clear(clearedFailures)
		clear(hookStates)
		clear(runningHooks)
	}
	baseDir = dir
	configured = true
}

func ensureDirs() error {
	masterMu.RLock()
	isConfigured := configured
	dir := baseDir
	masterMu.RUnlock()
	return ensureDirsInternal(isConfigured, dir)
}

func ensureDirsLocked() error {
	return ensureDirsInternal(configured, baseDir)
}

func ensureDirsInternal(isConfigured bool, dir string) error {
	if !isConfigured || dir == "" {
		return fmt.Errorf("state backend not configured")
	}
	detailsDir := filepath.Join(dir, "details")
	if err := os.MkdirAll(detailsDir, 0o755); err != nil {
		return err
	}
	cleanupMu.Lock()
	cleanupOnce.Do(func() {
		cleanupOrphans(dir)
		cleanupOrphans(detailsDir)
	})
	cleanupMu.Unlock()
	return nil
}

func cleanupOrphans(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".tmp-") {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func CloseDB() {
	masterMu.Lock()
	defer masterMu.Unlock()
	clear(clearedFailures)
	clear(hookStates)
	clear(runningHooks)
	baseDir = ""
	configured = false
	// Reset cleanupOnce under its own dedicated mutex so it is safe to call
	// concurrently with ensureDirs, which also holds cleanupMu when it reads it.
	cleanupMu.Lock()
	cleanupOnce = sync.Once{}
	cleanupMu.Unlock()
}

func atomicWrite(targetPath string, data interface{}) error {
	return atomicWriteContext(context.Background(), targetPath, data)
}

func atomicWriteContext(ctx context.Context, targetPath string, data interface{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(targetPath)
	f, err := os.CreateTemp(dir, ".tmp-*.gob")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer func() { _ = os.Remove(tmpName) }() // cleans up if we fail before rename

	if err := gob.NewEncoder(f).Encode(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Honor cancellation up to the rename. Once it succeeds, the write is committed.
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmpName, targetPath)
}

func loadGob(path string, v interface{}) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return gob.NewDecoder(f).Decode(v)
}

// StateDirectory lets invocation-scoped clients restore the previous backend
// after their workers have stopped. It does not create or scan any state.
func StateDirectory() string { masterMu.RLock(); defer masterMu.RUnlock(); return baseDir }
