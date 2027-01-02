package store

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
	"github.com/google/uuid"
)

const (
	DefaultInlineHashTimeout = 10 * time.Second
	hashPrefixMD5            = "md5:"
	hashPrefixSHA256         = "sha256:"
)

type SaveStateOptions struct {
	// SkipFileHash disables file_hash computation entirely for this save.
	SkipFileHash bool
	// InlineHashTimeout limits synchronous hashing time. If zero or negative, DefaultInlineHashTimeout is used.
	InlineHashTimeout time.Duration
}

type MasterState struct {
	Version   int
	Downloads []types.DownloadRecord
}

// persistedDetailRecord is the explicit gob wire format for per-download
// resume state. It retains only fields needed to reconstruct a paused download,
// including request headers, while excluding runtime handles and output paths.
type persistedDetailRecord struct {
	Artifact  types.ArtifactPolicy
	ErrorCode string
	ID        string
	// Omit this optional intent from legacy v3 checksums.
	PreviousURLHash string `json:",omitempty"`
	URLHash         string
	URL             string
	Filename        string
	DestPath        string
	TotalSize       int64
	Downloaded      int64
	Status          string
	Error           string
	CreatedAt       int64
	PausedAt        int64
	CompletedAt     int64
	TimeTaken       int64
	Elapsed         int64
	AvgSpeed        float64
	Tasks           []types.Task
	ChunkBitmap     []byte
	ActualChunkSize int64
	FileHash        string
	Mirrors         []string
	RateLimit       int64
	RateLimitSet    bool
	Workers         int
	MinChunkSize    int64
	Validators      types.SourceValidators `json:",omitempty"` // Preserve checksums of pre-validator checkpoints.
	Headers         map[string]string
}

func toPersistedDetail(state *types.DownloadRecord) *persistedDetailRecord {
	if state == nil {
		return nil
	}

	return &persistedDetailRecord{
		ID:              state.ID,
		Artifact:        state.Artifact,
		ErrorCode:       state.ErrorCode,
		URLHash:         state.URLHash,
		URL:             state.URL,
		Filename:        state.Filename,
		DestPath:        state.DestPath,
		TotalSize:       state.TotalSize,
		Downloaded:      state.Downloaded,
		Status:          state.Status,
		Error:           state.Error,
		CreatedAt:       state.CreatedAt,
		PausedAt:        state.PausedAt,
		CompletedAt:     state.CompletedAt,
		TimeTaken:       state.TimeTaken,
		Elapsed:         state.Elapsed,
		AvgSpeed:        state.AvgSpeed,
		Tasks:           append([]types.Task(nil), state.Tasks...),
		ChunkBitmap:     append([]byte(nil), state.ChunkBitmap...),
		ActualChunkSize: state.ActualChunkSize,
		FileHash:        state.FileHash,
		Mirrors:         append([]string(nil), state.Mirrors...),
		RateLimit:       state.RateLimit,
		RateLimitSet:    state.RateLimitSet,
		Workers:         state.Workers,
		MinChunkSize:    state.MinChunkSize,
		Validators:      maps.Clone(state.Validators),
		Headers:         maps.Clone(state.Headers),
	}
}

func fromPersistedDetail(state *persistedDetailRecord) *types.DownloadRecord {
	if state == nil {
		return nil
	}

	return &types.DownloadRecord{
		ID:              state.ID,
		Artifact:        state.Artifact,
		ErrorCode:       state.ErrorCode,
		URLHash:         state.URLHash,
		URL:             state.URL,
		Filename:        state.Filename,
		DestPath:        state.DestPath,
		TotalSize:       state.TotalSize,
		Downloaded:      state.Downloaded,
		Status:          state.Status,
		Error:           state.Error,
		CreatedAt:       state.CreatedAt,
		PausedAt:        state.PausedAt,
		CompletedAt:     state.CompletedAt,
		TimeTaken:       state.TimeTaken,
		Elapsed:         state.Elapsed,
		AvgSpeed:        state.AvgSpeed,
		Tasks:           append([]types.Task(nil), state.Tasks...),
		ChunkBitmap:     append([]byte(nil), state.ChunkBitmap...),
		ActualChunkSize: state.ActualChunkSize,
		FileHash:        state.FileHash,
		Mirrors:         append([]string(nil), state.Mirrors...),
		RateLimit:       state.RateLimit,
		RateLimitSet:    state.RateLimitSet,
		Workers:         state.Workers,
		MinChunkSize:    state.MinChunkSize,
		Validators:      maps.Clone(state.Validators),
		Headers:         maps.Clone(state.Headers),
	}
}

type DetailState struct {
	Checksum [sha256.Size]byte
	Version  int
	State    *persistedDetailRecord
}

func URLHash(url string) string {
	h := sha256.Sum256([]byte(url))
	return hex.EncodeToString(h[:8])
}

func getMasterPath() string {
	return filepath.Join(baseDir, "master.gob")
}

// ValidateDownloadID checks that an ID can be used as a detail filename.
func ValidateDownloadID(id string) error {
	if !filepath.IsLocal(id) || strings.ContainsAny(id, "/\\:\x00") || id == "." {
		return fmt.Errorf("invalid download ID %q", id)
	}
	return nil
}

func getDetailPath(dir, id string) (string, error) {
	if err := ValidateDownloadID(id); err != nil {
		return "", err
	}
	return filepath.Join(dir, "details", id+".gob"), nil
}

func SaveState(url string, destPath string, state *types.DownloadRecord) error {
	return SaveStateWithOptions(url, destPath, state, SaveStateOptions{})
}

func SaveStateWithOptions(url string, destPath string, state *types.DownloadRecord, opts SaveStateOptions) error {
	if state.ID == "" {
		state.ID = uuid.New().String()
	}

	state.URLHash = URLHash(url)
	state.PausedAt = time.Now().Unix()
	if state.CreatedAt == 0 {
		state.CreatedAt = time.Now().Unix()
	}

	hashTimeout := opts.InlineHashTimeout
	if hashTimeout <= 0 {
		hashTimeout = DefaultInlineHashTimeout
	}
	if opts.SkipFileHash {
		state.FileHash = ""
	} else {
		fileHash, timedOut, err := computeFileHashMD5WithTimeout(state.DestPath+types.IncompleteSuffix, hashTimeout)
		if err != nil {
			utils.Debug("SaveState: skipping file hash for %s due to error: %v", state.DestPath, err)
		} else if timedOut {
			utils.Debug("SaveState: skipping file hash for %s after timeout %v", state.DestPath, hashTimeout)
		}
		state.FileHash = fileHash
	}

	if state.ChunkBitmap == nil {
		state.ChunkBitmap = []byte{}
	}
	if state.Mirrors == nil {
		state.Mirrors = []string{}
	}
	if state.Tasks == nil {
		state.Tasks = []types.Task{}
	}

	detail := DetailState{Version: 2, State: toPersistedDetail(state)}

	masterMu.Lock()
	defer masterMu.Unlock()
	if clearedFailures[state.ID] {
		return fmt.Errorf("%w: %s", types.ErrNotFound, state.ID)
	}
	if err := ensureDirsLocked(); err != nil {
		return err
	}
	if movingDownloads[state.ID] {
		return types.ErrMoving
	}

	if err := writeDetailLocked(detail); err != nil {
		return err
	}

	// Update the lightweight index (MasterList)
	list, needsScrub, err := readMasterListLocked(true)
	if err != nil {
		return fmt.Errorf("failed to load master list: %w", err)
	}
	found := false
	for i, e := range list.Downloads {
		if e.ID == state.ID {
			if !needsScrub && e.URL == state.URL && e.DestPath == state.DestPath &&
				e.Filename == state.Filename && e.TotalSize == state.TotalSize &&
				e.Downloaded == state.Downloaded && e.TimeTaken == state.Elapsed/int64(time.Millisecond) &&
				e.Workers == state.Workers && e.MinChunkSize == state.MinChunkSize {
				return nil
			}
			list.Downloads[i].URL = state.URL
			list.Downloads[i].DestPath = state.DestPath
			list.Downloads[i].Filename = state.Filename
			list.Downloads[i].TotalSize = state.TotalSize
			list.Downloads[i].Downloaded = state.Downloaded
			list.Downloads[i].TimeTaken = state.Elapsed / int64(time.Millisecond)
			list.Downloads[i].Workers = state.Workers
			list.Downloads[i].MinChunkSize = state.MinChunkSize
			if err := saveMasterListLocked(list); err != nil {
				return fmt.Errorf("failed to update master list: %w", err)
			}
			found = true
			break
		}
	}
	if !found {
		utils.Debug("SaveState: ID %s not found in master list; call AddToMasterList first", state.ID)
	}

	return nil
}

func writeDetailLocked(detail DetailState) error {
	detailPath, err := getDetailPath(baseDir, detail.State.ID)
	if err != nil {
		return err
	}
	if err := atomicWrite(detailPath, detail); err != nil {
		return fmt.Errorf("failed to write detail state: %w", err)
	}
	return nil
}

func computeFileHashMD5WithTimeout(path string, timeout time.Duration) (string, bool, error) {
	if timeout <= 0 {
		timeout = DefaultInlineHashTimeout
	}
	if timeout < time.Microsecond {
		return "", true, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()

	h := md5.New()
	buf := make([]byte, utils.MiB)
	deadline := time.Now().Add(timeout)

	for {
		if time.Now().After(deadline) {
			return "", true, nil
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			if _, err := h.Write(buf[:n]); err != nil {
				return "", false, fmt.Errorf("failed to update md5 hash: %w", err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", false, fmt.Errorf("failed to read file for md5 hash: %w", readErr)
		}
	}

	return hashPrefixMD5 + hex.EncodeToString(h.Sum(nil)), false, nil
}

func compareAgainstStoredFileHash(path string, storedHash string) (bool, error) {
	algo, expected := parseStoredHash(storedHash)
	switch algo {
	case "md5":
		current, timedOut, err := computeFileHashMD5WithTimeout(path, DefaultInlineHashTimeout)
		if err != nil {
			return false, err
		}
		if timedOut {
			utils.Debug("Integrity: hash timed out for %s, skipping verification", path)
			return true, nil
		}
		return strings.EqualFold(strings.TrimPrefix(current, hashPrefixMD5), expected), nil
	case "sha256":
		current, err := computeFileHash(path)
		if err != nil {
			return false, err
		}
		return strings.EqualFold(current, expected), nil
	default:
		return false, fmt.Errorf("unsupported hash format: %q", storedHash)
	}
}

func parseStoredHash(storedHash string) (algo, value string) {
	trimmed := strings.TrimSpace(storedHash)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, hashPrefixMD5):
		return "md5", trimmed[len(hashPrefixMD5):]
	case strings.HasPrefix(lower, hashPrefixSHA256):
		return "sha256", trimmed[len(hashPrefixSHA256):]
	case len(trimmed) == 32:
		return "md5", trimmed
	case len(trimmed) == 64:
		return "sha256", trimmed
	default:
		return "", trimmed
	}
}

func LoadState(url, destPath string) (*types.DownloadRecord, error) {
	downloads, err := ListAllDownloads()
	if err != nil {
		return nil, err
	}
	for _, entry := range downloads {
		if entry.URL == url && entry.DestPath == destPath && entry.Status != "completed" {
			return LoadStateByID(entry.ID)
		}
	}
	return nil, fmt.Errorf("state not found: %w", os.ErrNotExist)
}

// LoadStateByID reads a detail snapshot without scanning or writing history.
func LoadStateByID(id string) (*types.DownloadRecord, error) {
	masterMu.RLock()
	dir := baseDir
	masterMu.RUnlock()
	return loadStateByID(dir, id)
}

func loadStateByID(dir, id string) (*types.DownloadRecord, error) {
	if dir == "" {
		return nil, os.ErrNotExist
	}
	path, err := getDetailPath(dir, id)
	if err != nil {
		return nil, err
	}
	detail, err := readDetail(path, id)
	if err != nil {
		return nil, err
	}
	state := fromPersistedDetail(detail.State)
	if state != nil && state.ChunkBitmap == nil {
		state.ChunkBitmap = []byte{}
	}
	return state, nil
}

func readDetail(path, id string) (*DetailState, error) {
	var detail DetailState
	if err := loadGob(path, &detail); err != nil {
		return nil, fmt.Errorf("failed to load detail state: %w", err)
	}
	if detail.Version > checkpointVersion || (detail.Version != checkpointVersion && detail.Checksum != [sha256.Size]byte{}) {
		return nil, fmt.Errorf("unsupported download detail version %d", detail.Version)
	}
	if detail.Version == checkpointVersion {
		if err := detail.validateCheckpoint(id); err != nil {
			return nil, err
		}
	}
	return &detail, nil
}

func LoadStates(ids []string) (map[string]*types.DownloadRecord, error) {
	states := make(map[string]*types.DownloadRecord)
	var errs []error

	masterMu.RLock()
	dir := baseDir
	masterMu.RUnlock()

	for _, id := range ids {
		state, err := loadStateByID(dir, id)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				utils.Debug("LoadStates: failed to load state for %s: %v", id, err)
				errs = append(errs, fmt.Errorf("id %s: %w", id, err))
			}
			continue
		}
		if state != nil {
			states[id] = state
		}
	}
	return states, errors.Join(errs...)
}

func DeleteState(id string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	invalidID := ValidateDownloadID(id)
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	out := make([]types.DownloadRecord, 0, len(list.Downloads))
	for _, e := range list.Downloads {
		if e.ID != id {
			out = append(out, e)
		}
	}
	// Legacy IDs can only have an index entry. Never derive a detail path for them.
	if invalidID != nil && len(out) == len(list.Downloads) {
		return invalidID
	}
	if err := saveMasterListLocked(&types.MasterList{Downloads: out}); err != nil {
		return err
	}
	// A purge needs the recorded destination to retry after a restart. Restore
	// the original index before releasing the lock if the checkpoint is blocked.
	err = removeDownloadDetail(id)
	if err != nil && len(out) != len(list.Downloads) {
		restoreErr := saveMasterListLocked(list)
		if restoreErr == nil {
			return err
		}
		err = errors.Join(err, fmt.Errorf("restore download history: %w", restoreErr))
	}
	delete(hookStates, id)
	if err != nil {
		return &RemovalCleanupError{err}
	}
	return nil
}

// RemovalCleanupError reports a committed removal with files left to clean up.
type RemovalCleanupError struct{ err error }

func (e *RemovalCleanupError) Error() string { return e.err.Error() }
func (e *RemovalCleanupError) Unwrap() error { return e.err }

// RetryDetailCleanup retries a committed DeleteState without deleting a new
// download that has since claimed the same ID.
func RetryDetailCleanup(id string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	list, err := loadMasterListReadOnlyUnlocked()
	if err != nil {
		return err
	}
	for _, entry := range list.Downloads {
		if entry.ID == id {
			return types.ErrIDExists
		}
	}
	return removeDownloadDetail(id)
}

type downloadRemoval struct {
	id      string
	partial string
}

func removeDownloadDetail(id string) error {
	path, err := getDetailPath(baseDir, id)
	if err != nil {
		return nil // Legacy IDs have no detail path.
	}
	if err := utils.RemoveFile(path); err != nil {
		return fmt.Errorf("remove detail for %s: %w", id, err)
	}
	return nil
}

// Called with masterMu held after committing the new master list.
func cleanupRemovedDownloads(removals []downloadRemoval) error {
	var errs []error
	for _, removal := range removals {
		delete(hookStates, removal.id)
		if err := removeDownloadDetail(removal.id); err != nil {
			errs = append(errs, err)
		}
		if removal.partial != "" {
			if err := utils.RemoveFile(removal.partial); err != nil {
				errs = append(errs, fmt.Errorf("remove invalid partial for %s: %w", removal.id, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return &RemovalCleanupError{err}
	}
	return nil
}

func DeleteTasks(id string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	var ds DetailState
	detailPath, err := getDetailPath(baseDir, id)
	if err != nil {
		return err
	}
	if err := loadGob(detailPath, &ds); err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to clear
		}
		return fmt.Errorf("failed to load detail state: %w", err)
	}
	if ds.State == nil {
		return nil
	}
	// Completion retires the active, checksummed range record.
	ds.Version = 2
	ds.Checksum = [sha256.Size]byte{}
	ds.State.Status = "completed"
	ds.State.Tasks = nil
	if err := atomicWrite(detailPath, ds); err != nil {
		return fmt.Errorf("failed to clear tasks: %w", err)
	}
	return nil
}

func LoadMasterList() (*types.MasterList, error) {
	masterMu.Lock()
	defer masterMu.Unlock()

	list, needsScrub, err := readMasterListLocked(true)
	if err != nil {
		return nil, err
	}
	if needsScrub {
		if err := saveMasterListLocked(list); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func sanitizeMasterDownload(download *types.DownloadRecord) bool {
	needsScrub := download.Validators != nil || download.Headers != nil || download.ProgressState != nil || download.Runtime != nil ||
		download.IsResume || download.IsExplicitCategory || download.SupportsRange
	download.Validators = nil
	download.Headers = nil
	download.ProgressCh = nil
	download.ProgressState = nil
	download.Runtime = nil
	download.Limiter = nil
	download.IsResume = false
	download.IsExplicitCategory = false
	download.SupportsRange = false
	return needsScrub
}

func saveMasterListLocked(list *types.MasterList) error {
	return saveMasterListContextLocked(context.Background(), list)
}

func saveMasterListContextLocked(ctx context.Context, list *types.MasterList) error {
	if err := ensureDirsLocked(); err != nil {
		return err
	}
	downloads := make([]types.DownloadRecord, len(list.Downloads))
	for index, download := range list.Downloads {
		sanitizeMasterDownload(&download)
		downloads[index] = download
	}
	ms := MasterState{
		Version:   2,
		Downloads: downloads,
	}
	return atomicWriteContext(ctx, getMasterPath(), ms)
}

func AddToMasterList(entry types.DownloadRecord, onMoving ...func(bool)) error {
	notify := moveNotifier(onMoving)
	defer notify(false)
	masterMu.Lock()
	defer masterMu.Unlock()
	// Lifecycle events can arrive after history is cleared. Only a new
	// admission through InsertToMasterList can reclaim a cleared ID.
	if clearedFailures[entry.ID] {
		return fmt.Errorf("%w: %s", types.ErrNotFound, entry.ID)
	}
	if movingDownloads[entry.ID] {
		return types.ErrMoving
	}

	if entry.ID == "" {
		entry.ID = uuid.New().String()
	}
	if entry.Mirrors == nil {
		entry.Mirrors = []string{}
	}

	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	found := false
	for i, e := range list.Downloads {
		if e.ID == entry.ID {
			if entry.Artifact == (types.ArtifactPolicy{}) {
				entry.Artifact = e.Artifact
			}
			entry.CategoryOverride = e.CategoryOverride
			entry.CategoryAssigned = e.CategoryAssigned
			entry.PendingCategoryMove = e.PendingCategoryMove
			if e.Status == "completed" {
				entry.DestPath = e.DestPath
			}
			if entry.Status == "completed" && e.PendingCategoryMove != "" {
				// Copy and unlink the same reserved file, even on a stale completion.
				if entry.DestPath != e.DestPath {
					return fmt.Errorf("download destination changed before category move")
				}
				target, err := categoryMoveTarget(e.PendingCategoryMove, e.DestPath)
				if err != nil {
					return err
				}
				if target == e.DestPath {
					entry.PendingCategoryMove = ""
				} else {
					fresh, index, moveErr := copyCategoryOutsideLock(list, i, target, notify)
					if fresh == nil {
						return moveErr
					}
					list, i = fresh, index
					if moveErr != nil {
						entry.CategoryMoveError = moveErr.Error()
					} else {
						entry.DestPath = target
						entry.PendingCategoryMove = ""
						entry.CategoryMoveError = ""
						list.Downloads[i] = entry
						return commitCategoryMoveLocked(list, e.DestPath, target, "moved file, but old copy remains")
					}
				}
			}
			list.Downloads[i] = entry
			found = true
			break
		}
	}
	if !found {
		list.Downloads = append(list.Downloads, entry)
	}
	return saveMasterListLocked(list)
}

// InsertToMasterList saves a new download and its optional HTTP metadata.
// readRate must only read the reservation's rate. Capture it under the same
// lock as default-rate writes so a reload can update the record after insertion.
func InsertToMasterList(ctx context.Context, entry types.DownloadRecord, readRate func() (int64, bool)) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	if entry.ID == "" {
		entry.ID = uuid.New().String()
	}
	if err := ValidateDownloadID(entry.ID); err != nil {
		return err
	}
	if entry.Mirrors == nil {
		entry.Mirrors = []string{}
	}

	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	for _, e := range list.Downloads {
		if e.ID == entry.ID {
			return types.ErrIDExists
		}
	}
	entry.RateLimit, entry.RateLimitSet = readRate()

	if baseDir == "" {
		return fmt.Errorf("state backend not configured")
	}
	detailPath, err := getDetailPath(baseDir, entry.ID)
	if err != nil {
		return err
	}
	if len(entry.Headers) > 0 || len(entry.Validators) > 0 {
		if err := ensureDirsLocked(); err != nil {
			return err
		}
		detail := toPersistedDetail(&entry)
		detail.CreatedAt = time.Now().Unix()
		detail.PausedAt = detail.CreatedAt
		if err := atomicWriteContext(ctx, detailPath, DetailState{Version: 2, State: detail}); err != nil {
			return fmt.Errorf("persist queued download metadata: %w", err)
		}
	} else if err := utils.RemoveFile(detailPath); err != nil {
		// A prior removal may have committed without deleting the old checkpoint.
		return fmt.Errorf("remove stale checkpoint before reusing download ID: %w", err)
	}

	list.Downloads = append(list.Downloads, entry)
	if err := saveMasterListContextLocked(ctx, list); err != nil {
		if len(entry.Headers) > 0 || len(entry.Validators) > 0 {
			if removeErr := os.Remove(detailPath); removeErr != nil {
				return errors.Join(err, fmt.Errorf("remove uncommitted download detail: %w", removeErr))
			}
		}
		return err
	}
	delete(clearedFailures, entry.ID)
	return nil
}

func loadMasterListUnlocked() (*types.MasterList, error) {
	list, _, err := readMasterListLocked(true)
	return list, err
}

func loadMasterListReadOnlyUnlocked() (*types.MasterList, error) {
	list, _, err := readMasterListLocked(false)
	return list, err
}

func readMasterListLocked(cleanupUnsupported bool) (*types.MasterList, bool, error) {
	if baseDir == "" {
		return &types.MasterList{Downloads: []types.DownloadRecord{}}, false, nil
	}
	var ms MasterState
	if err := loadGob(getMasterPath(), &ms); err != nil {
		if os.IsNotExist(err) {
			return &types.MasterList{Downloads: []types.DownloadRecord{}}, false, nil
		}
		return nil, false, err
	}
	if ms.Version != 2 {
		list := &types.MasterList{Downloads: []types.DownloadRecord{}}
		if cleanupUnsupported {
			utils.Debug("Master list has unsupported version %d (expected 2), deleting to start fresh", ms.Version)
			err := os.Remove(getMasterPath())
			// A migrating load falls back to replacing a file it could not remove.
			return list, err != nil && !os.IsNotExist(err), nil
		}
		utils.Debug("Master list has unsupported version %d (expected 2), leaving it untouched during read-only access", ms.Version)
		return list, false, nil
	}
	needsScrub := false
	for index := range ms.Downloads {
		needsScrub = sanitizeMasterDownload(&ms.Downloads[index]) || needsScrub
		if ms.Downloads[index].CategoryAssigned && ms.Downloads[index].CategoryOverride == nil {
			empty := ""
			ms.Downloads[index].CategoryOverride = &empty
		}
	}
	return &types.MasterList{Downloads: ms.Downloads}, needsScrub, nil
}

func GetDownload(id string) (*types.DownloadRecord, error) {
	masterMu.RLock()
	defer masterMu.RUnlock()

	list, err := loadMasterListReadOnlyUnlocked()
	if err != nil {
		return nil, err
	}
	for _, e := range list.Downloads {
		if e.ID == id {
			return &e, nil
		}
	}
	return nil, nil
}

func LoadPausedDownloads() ([]types.DownloadRecord, error) {
	list, err := LoadMasterList()
	if err != nil {
		return nil, err
	}
	var paused []types.DownloadRecord
	for _, e := range list.Downloads {
		if (e.Status == "paused" || e.Status == "queued") && ValidateDownloadID(e.ID) == nil {
			paused = append(paused, e)
		}
	}
	return paused, nil
}

func LoadCompletedDownloads() ([]types.DownloadRecord, error) {
	list, err := LoadMasterList()
	if err != nil {
		return nil, err
	}
	var completed []types.DownloadRecord
	for _, e := range list.Downloads {
		if e.Status == "completed" {
			completed = append(completed, e)
		}
	}
	return completed, nil
}

func CheckDownloadExists(url string) (bool, error) {
	url = ComparableURL(url)
	list, err := LoadMasterList()
	if err != nil {
		return false, err
	}
	for _, e := range list.Downloads {
		if ComparableURL(e.URL) == url {
			return true, nil
		}
	}
	return false, nil
}

// ComparableURL ignores trailing slashes and the case of the scheme. The rest
// of a URL can be case-sensitive.
func ComparableURL(url string) string {
	url = strings.TrimRight(url, "/")
	if scheme, rest, ok := strings.Cut(url, "://"); ok {
		return strings.ToLower(scheme) + "://" + rest
	}
	return url
}

func UpdateURL(id string, newURL string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}

	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	for i := range list.Downloads {
		entry := &list.Downloads[i]
		if entry.ID != id {
			continue
		}
		path, err := getDetailPath(baseDir, id)
		if err != nil {
			return err
		}
		detail, err := readDetail(path, id)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		previousHash := URLHash(entry.URL)
		entry.URL, entry.URLHash = newURL, URLHash(newURL)
		if detail == nil || detail.State == nil {
			return saveMasterListLocked(list)
		}

		updated, err := detail.withURL(newURL, previousHash)
		if err != nil {
			return err
		}
		if err := atomicWrite(path, updated); err != nil {
			return err
		}
		if err := saveMasterListLocked(list); err != nil {
			return errors.Join(err, atomicWrite(path, detail))
		}
		return nil
	}
	return fmt.Errorf("%w: %s", types.ErrNotFound, id)
}

func ListAllDownloads() ([]types.DownloadRecord, error) {
	masterMu.RLock()
	defer masterMu.RUnlock()

	list, err := loadMasterListReadOnlyUnlocked()
	if err != nil {
		return nil, err
	}
	return list.Downloads, nil
}

func RemoveCompletedDownloads() (int64, error) {
	return removeDownloadsByStatus("completed")
}

func RemoveFailedDownloads() (int64, error) {
	return removeDownloadsByStatus("error", "failed")
}

func removeDownloadsByStatus(statuses ...string) (int64, error) {
	masterMu.Lock()
	defer masterMu.Unlock()

	list, err := loadMasterListUnlocked()
	if err != nil {
		return 0, err
	}
	var removals []downloadRemoval
	out := []types.DownloadRecord{}
	for _, e := range list.Downloads {
		if slices.Contains(statuses, e.Status) && !movingDownloads[e.ID] {
			removals = append(removals, downloadRemoval{id: e.ID})
		} else {
			out = append(out, e)
		}
	}
	list.Downloads = out
	if err := saveMasterListLocked(list); err != nil {
		return 0, err
	}
	if slices.Contains(statuses, "error") {
		for _, removal := range removals {
			clearedFailures[removal.id] = true
		}
	}
	return int64(len(removals)), cleanupRemovedDownloads(removals)
}

func computeFileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("failed to hash file: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// UpdateRateLimit updates the rate limit of a download in the database
func UpdateRateLimit(id string, rate int64) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	found := false
	for i, e := range list.Downloads {
		if e.ID == id {
			list.Downloads[i].RateLimit = rate
			list.Downloads[i].RateLimitSet = true
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: %s", types.ErrNotFound, id)
	}
	return saveMasterListLocked(list)
}

// UpdateDefaultRateLimits persists inherited limits in one master-list write.
// Admission may still be in progress, and an override may have been set since
// the scheduler snapshot. Only update matching records that still inherit.
func UpdateDefaultRateLimits(ids map[string]struct{}, rate int64) error {
	if len(ids) == 0 {
		return nil
	}
	masterMu.Lock()
	defer masterMu.Unlock()

	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	changed := false
	for i := range list.Downloads {
		entry := &list.Downloads[i]
		if _, ok := ids[entry.ID]; !ok || entry.RateLimitSet || entry.RateLimit == rate {
			continue
		}
		if movingDownloads[entry.ID] {
			return fmt.Errorf("%w: %s", types.ErrMoving, entry.ID)
		}
		entry.RateLimit = rate
		changed = true
	}
	if !changed {
		return nil
	}
	return saveMasterListLocked(list)
}

// ClearRateLimit removes a download-specific rate limit override.
func ClearRateLimit(id string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if movingDownloads[id] {
		return types.ErrMoving
	}
	list, err := loadMasterListUnlocked()
	if err != nil {
		return err
	}
	found := false
	for i, e := range list.Downloads {
		if e.ID == id {
			list.Downloads[i].RateLimit = 0
			list.Downloads[i].RateLimitSet = false
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: %s", types.ErrNotFound, id)
	}
	return saveMasterListLocked(list)
}

// NormalizeStaleDownloads resets downloads that were interrupted (e.g., app crash)
// and appear as dead/frozen items in the TUI.
func NormalizeStaleDownloads() (int, error) {
	masterMu.Lock()
	defer masterMu.Unlock()
	list, err := loadMasterListUnlocked()
	if err != nil {
		return 0, err
	}
	count := 0
	for i := range list.Downloads {
		entry := &list.Downloads[i]
		active := entry.Status == "downloading" || entry.Status == "queued"
		if !active && entry.Status != "paused" && entry.Status != "error" {
			continue
		}
		saved, err := loadRecoveryDetail(entry)
		if !active {
			// Reconcile source changes without reclassifying paused or failed jobs.
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				utils.Debug("Recovery: cannot reconcile source for %s: %v", entry.ID, err)
			}
			continue
		}
		// The start event may still be in flight when a helper commits.
		if entry.Status == "queued" && !saved.IsRecoveryCheckpoint() && (err == nil || errors.Is(err, os.ErrNotExist)) {
			continue
		}
		entry.Status = "paused"
		entry.ErrorCode = types.Interrupted
		entry.Error = "Download interrupted. Resume manually."
		count++

		// A preallocated file can be full-sized before the first write.
		// Only the per-download detail identifies recoverable bytes.
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			entry.Status = "error"
			entry.Error = "Cannot read recovery data. Restart the download."
			continue
		}
		if recoverPublished(entry, saved) {
			continue
		}
		if err := ValidateRecovery(entry, saved); err != nil {
			entry.Status = "error"
			entry.Error = err.Error()
			continue
		}
		if saved == nil || (len(saved.Tasks) == 0 && saved.Status != "verifying") {
			entry.Downloaded = 0
			continue
		}
		// A crash before the first checkpoint can leave a pause snapshot.
		// Keep recovery active even if a failed probe replaces the history code.
		if !saved.IsRecoveryCheckpoint() {
			saved.Status = "downloading"
			if err := writeDetailLocked(DetailState{Version: 2, State: toPersistedDetail(saved)}); err != nil {
				entry.Status = "error"
				entry.Error = "Cannot save recovery data: " + err.Error()
				continue
			}
		}
		entry.Downloaded = saved.Downloaded
		entry.TotalSize = saved.TotalSize
		entry.TimeTaken = saved.Elapsed / int64(time.Millisecond)
	}
	if count > 0 {
		err = saveMasterListLocked(list)
	}
	return count, err
}

// ValidateIntegrity checks that paused .surge files still exist and haven't been tampered with.
// Removes orphaned or corrupted entries from the master list.
// Returns the number of entries removed.
func ValidateIntegrity() (int, error) {
	masterMu.Lock()
	defer masterMu.Unlock()
	list, err := loadMasterListUnlocked()
	if err != nil {
		return 0, err
	}
	finalPaths := make(map[string]struct{})
	for _, entry := range list.Downloads {
		if entry.DestPath != "" {
			finalPaths[filepath.Clean(entry.DestPath)] = struct{}{}
		}
	}
	var removals []downloadRemoval

	var out []types.DownloadRecord

	for _, e := range list.Downloads {
		if movingDownloads[e.ID] || e.DestPath == "" || (e.Status != "paused" && e.Status != "queued") {
			out = append(out, e)
			continue
		}
		detailPath, err := getDetailPath(baseDir, e.ID)
		if err != nil {
			utils.Debug("Integrity: skipping recovery for %v", err)
			out = append(out, e)
			continue
		}

		surgePath := e.DestPath + types.IncompleteSuffix

		// Preserve an interrupted entry so the user can see why recovery failed.
		if e.ErrorCode == types.Interrupted {
			out = append(out, e)
			continue
		}
		_, statErr := os.Stat(surgePath)
		if os.IsNotExist(statErr) {
			// File missing - remove orphaned DB entry
			utils.Debug("Integrity: .surge file missing for %s, removing entry %s", e.DestPath, e.ID)
			removals = append(removals, downloadRemoval{id: e.ID})
			continue
		}
		if statErr != nil {
			return 0, fmt.Errorf("failed to stat %s: %w", surgePath, statErr)
		}

		// If we have a stored hash, verify it
		var ds DetailState
		if err := loadGob(detailPath, &ds); err == nil && ds.State != nil && ds.State.FileHash != "" {
			matches, err := compareAgainstStoredFileHash(surgePath, ds.State.FileHash)
			if err != nil {
				return 0, fmt.Errorf("failed to verify hash for %s: %w", surgePath, err)
			}
			if !matches {
				// File has been tampered with - remove entry and corrupted file
				utils.Debug("Integrity: hash mismatch for %s (expected %s), removing", surgePath, ds.State.FileHash)
				removal := downloadRemoval{id: e.ID}
				if _, isFinalPath := finalPaths[filepath.Clean(surgePath)]; !isFinalPath {
					removal.partial = surgePath
				}
				removals = append(removals, removal)
				continue
			}
		}

		out = append(out, e)
	}

	if len(removals) == 0 {
		return 0, nil
	}
	list.Downloads = out
	if err := saveMasterListLocked(list); err != nil {
		return 0, err
	}
	return len(removals), cleanupRemovedDownloads(removals)
}

// HookState is transient so a stopped process never leaves a stale running status.
type HookState struct {
	Running   bool
	Processed bool
	Error     string
}

var (
	hookStates   = make(map[string]*HookState)
	runningHooks = make(map[*HookState]struct{})
)

// BeginHook registers work for the current completed record. The returned
// function only updates the record that owned the hook when it started.
func BeginHook(id, path string) (func(string) bool, error) {
	masterMu.Lock()
	defer masterMu.Unlock()
	list, err := loadMasterListReadOnlyUnlocked()
	if err != nil {
		return nil, err
	}
	for _, entry := range list.Downloads {
		if entry.ID != id || entry.Status != "completed" || entry.DestPath != path {
			continue
		}
		if active := hookStates[id]; active != nil && active.Running {
			return nil, nil
		}
		state := &HookState{Running: true}
		hookStates[id] = state
		runningHooks[state] = struct{}{}
		return func(message string) bool {
			masterMu.Lock()
			defer masterMu.Unlock()
			delete(runningHooks, state)
			if hookStates[id] != state || !state.Running {
				return false
			}
			*state = HookState{Processed: true, Error: message}
			return true
		}, nil
	}
	return nil, nil
}

func GetHookState(id string) HookState {
	masterMu.RLock()
	defer masterMu.RUnlock()
	if state := hookStates[id]; state != nil {
		return *state
	}
	return HookState{}
}

// HasPendingPostDownloadWork reports moves and hooks running in this process.
func HasPendingPostDownloadWork() bool {
	masterMu.RLock()
	defer masterMu.RUnlock()
	return len(movingDownloads) > 0 || len(runningHooks) > 0
}
