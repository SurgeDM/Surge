package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
)

const checkpointVersion = 3

// SaveCheckpoint updates only the active transfer's detail file. The downloader
// joins its checkpoint helper before handing ownership to a lifecycle event.
func SaveCheckpoint(ctx context.Context, record *types.DownloadRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := StateDirectory()
	if dir == "" {
		return errors.New("state backend not configured")
	}
	path, err := getDetailPath(dir, record.ID)
	if err != nil {
		return err
	}
	detail := DetailState{Version: checkpointVersion, State: toPersistedDetail(record)}
	detail.State.URLHash = URLHash(record.URL)
	if len(detail.State.Mirrors) == 0 {
		detail.State.Mirrors = nil // gob decodes zero-length slices as nil
	}
	detail.Checksum, err = detail.checksum()
	if err != nil {
		return err
	}
	// The scheduler has already admitted this ID and initialized the store.
	// Keep encoding and disk latency outside the history lock.
	tmp, err := prepareWrite(path, detail)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := commitCheckpoint(ctx, dir, record.ID, tmp, path); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}

func commitCheckpoint(ctx context.Context, dir, id, tmp, path string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	// Cancel precedes removal. Recheck under the removal lock after staging:
	// by now a different transfer may already own the same ID.
	if err := ctx.Err(); err != nil {
		return err
	}
	if baseDir != dir || clearedFailures[id] {
		return types.ErrNotFound
	}
	if movingDownloads[id] {
		return types.ErrMoving
	}
	return os.Rename(tmp, path)
}

// JSON provides deterministic map key order, including request headers.
func (detail DetailState) checksum() ([sha256.Size]byte, error) {
	data, err := json.Marshal(detail.State)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func (detail DetailState) validateCheckpoint(id string) error {
	s := detail.State
	sum, err := detail.checksum()
	if err != nil || sum != detail.Checksum || s == nil || s.ID != id {
		return errors.New("invalid download checkpoint")
	}
	partial := s.Status == "downloading" && len(s.Tasks) > 0
	complete := s.Status == "verifying" && len(s.Tasks) == 0
	if s.TotalSize <= 0 || s.Downloaded <= 0 || (!partial && !complete) {
		return errors.New("invalid download checkpoint")
	}
	var end, missing int64
	for _, task := range s.Tasks {
		if task.Offset < end || task.Length <= 0 || task.Length > s.TotalSize-task.Offset {
			return errors.New("invalid checkpoint range")
		}
		end = task.Offset + task.Length
		missing += task.Length
	}
	if s.Downloaded != s.TotalSize-missing {
		return errors.New("inconsistent checkpoint progress")
	}
	return nil
}

// URL changes write the detail first. History is the commit point, so
// remember which previous URL may be restored without retaining its token.
func (detail DetailState) withURL(url, previousHash string) (DetailState, error) {
	next := *detail.State
	next.URL, next.URLHash = url, URLHash(url)
	next.PreviousURLHash = previousHash
	detail.State = &next
	if detail.Version == checkpointVersion {
		sum, err := detail.checksum()
		if err != nil {
			return DetailState{}, err
		}
		detail.Checksum = sum
	}
	return detail, nil
}

// The caller owns masterMu. Only roll back a validated replacement for the
// same job and destination when history still names its previous source.
func loadRecoveryDetail(entry *types.DownloadRecord) (*types.DownloadRecord, error) {
	path, err := getDetailPath(baseDir, entry.ID)
	if err != nil {
		return nil, err
	}
	detail, err := readDetail(path, entry.ID)
	if err != nil || detail.State == nil {
		return nil, err
	}
	saved := fromPersistedDetail(detail.State)
	// A failed probe or a pause can clear the history code while the
	// transfer still has a partial or verification-only checkpoint.
	if (entry.Status == "paused" || entry.Status == "error") && entry.ErrorCode != types.Interrupted && !saved.IsRecoveryCheckpoint() {
		return saved, nil
	}
	if saved.URL != entry.URL && saved.ID == entry.ID && saved.DestPath == entry.DestPath &&
		detail.State.PreviousURLHash == URLHash(entry.URL) {
		rolledBack, err := detail.withURL(entry.URL, "")
		if err != nil {
			return nil, err
		}
		if err := atomicWrite(path, rolledBack); err != nil {
			return nil, err
		}
		saved.URL, saved.URLHash = rolledBack.State.URL, rolledBack.State.URLHash
	}
	return saved, nil
}

// ValidateRecovery checks an interrupted transfer both at startup and again
// at manual resume, since the working file can change while paused.
func ValidateRecovery(entry, saved *types.DownloadRecord) error {
	if entry.Status == "error" && entry.ErrorCode == types.Interrupted {
		return errors.New(entry.Error)
	}
	if saved == nil && entry.Downloaded > 0 {
		return errors.New("missing recovery data, restart the download")
	}
	if saved != nil && (saved.ID != entry.ID || saved.DestPath != entry.DestPath ||
		saved.URL != entry.URL || (entry.TotalSize > 0 && saved.TotalSize > 0 && saved.TotalSize != entry.TotalSize)) {
		return errors.New("recovery data does not match this download, restart the download")
	}
	if saved != nil && saved.Status == "downloading" && len(saved.Tasks) == 0 {
		return errors.New("missing checkpoint ranges, restart the download")
	}
	if entry.DestPath == "" {
		return errors.New("missing download destination")
	}
	info, err := os.Lstat(entry.DestPath + types.IncompleteSuffix)
	if err != nil {
		return fmt.Errorf("cannot recover working file: %w", err)
	}
	hasCoverage := saved != nil && (saved.Status == "verifying" || len(saved.Tasks) != 0)
	if !info.Mode().IsRegular() || (hasCoverage && info.Size() != saved.TotalSize) {
		return errors.New("working file does not match recovery data, restart the download")
	}
	return nil
}

// A rename can succeed just before the process dies. Only a trusted digest
// can identify an already published file when the working name is gone.
func recoverPublished(entry, saved *types.DownloadRecord) bool {
	if saved == nil || saved.Status != "verifying" || entry.Artifact.ExpectedSHA256 == "" ||
		saved.DestPath != entry.DestPath || saved.TotalSize != entry.TotalSize {
		return false
	}
	if _, err := os.Lstat(entry.DestPath + types.IncompleteSuffix); !os.IsNotExist(err) {
		return false
	}
	info, err := os.Lstat(entry.DestPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != saved.TotalSize {
		return false
	}
	digest, err := computeFileHash(entry.DestPath)
	if err != nil || digest != entry.Artifact.ExpectedSHA256 {
		return false
	}
	entry.Artifact.SHA256 = digest
	entry.Artifact.Verification = "verified"
	entry.Error, entry.ErrorCode = "", ""
	entry.CompletedAt = time.Now().Unix()
	entry.Downloaded = saved.TotalSize
	entry.Status = "completed"
	return true
}
