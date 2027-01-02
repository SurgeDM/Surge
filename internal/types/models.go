package types

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Task represents a byte range to download.
type Task struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

func (t *Task) GobEncode() ([]byte, error) {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], uint64(t.Offset))
	binary.LittleEndian.PutUint64(b[8:16], uint64(t.Length))
	return b, nil
}

func (t *Task) GobDecode(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if len(data) < 16 {
		return fmt.Errorf("corrupt task data: expected 16 bytes, got %d", len(data))
	}
	t.Offset = int64(binary.LittleEndian.Uint64(data[0:8]))
	t.Length = int64(binary.LittleEndian.Uint64(data[8:16]))
	return nil
}

// Interrupted distinguishes crash recovery from a deliberate pause. Reusing
// partial bytes after a crash requires an explicit resume.
const Interrupted = "interrupted"

// HTTPValidator retains the original metadata and the selected strong
// validator, if any, for one source URL.
type HTTPValidator struct {
	ETag         string
	LastModified string
	IfRange      string
}

// SourceValidators is populated before dispatch and read-only for workers.
type SourceValidators map[string]HTTPValidator

// Pin preserves the first validator across retries and renewed probes.
func (v *SourceValidators) Pin(url string, validator HTTPValidator) {
	if validator == (HTTPValidator{}) {
		return
	}
	if *v == nil {
		*v = make(SourceValidators)
	}
	if _, exists := (*v)[url]; !exists {
		(*v)[url] = validator
	}
}

// DownloadRecord is the canonical representation of a download's static configuration,
// persistent state, and runtime options. It replaces DownloadState, DownloadEntry, and DownloadConfig.
type DownloadRecord struct {
	Artifact            ArtifactPolicy `json:"artifact,omitzero"`
	ErrorCode           string         `json:"error_code,omitempty"`
	CategoryMoveError   string         `json:"category_move_error,omitempty"`
	PendingCategoryMove string         `json:"pending_category_move,omitempty"`
	CategoryAssigned    bool           `json:"category_assigned,omitempty"`
	CategoryOverride    *string        `json:"category_override,omitempty"`
	// Identity & Core Info
	ID         string `json:"id"`
	URLHash    string `json:"url_hash"`
	URL        string `json:"url"`
	Filename   string `json:"filename"`
	OutputPath string `json:"output_path"`
	DestPath   string `json:"dest_path"`
	TotalSize  int64  `json:"total_size"`
	Downloaded int64  `json:"downloaded"`

	// Status
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`

	// Lifecycle Timestamps & Stats
	CreatedAt   int64   `json:"created_at"`
	PausedAt    int64   `json:"paused_at,omitempty"`
	CompletedAt int64   `json:"completed_at,omitempty"`
	TimeTaken   int64   `json:"time_taken,omitempty"`
	Elapsed     int64   `json:"elapsed,omitempty"`
	AvgSpeed    float64 `json:"avg_speed,omitempty"`

	// Resume State (Persistent)
	Tasks           []Task `json:"tasks,omitempty"`
	ChunkBitmap     []byte `json:"chunk_bitmap,omitempty"`
	ActualChunkSize int64  `json:"actual_chunk_size,omitempty"`
	FileHash        string `json:"file_hash,omitempty"`

	// Configuration Options (Persistent)
	Validators   SourceValidators `json:"-"`
	Mirrors      []string         `json:"mirrors,omitempty"`
	RateLimit    int64            `json:"rate_limit,omitempty"`
	RateLimitSet bool             `json:"rate_limit_set,omitempty"`
	Workers      int              `json:"workers,omitempty"`
	MinChunkSize int64            `json:"min_chunk_size,omitempty"`

	// Execution & Throttle State (Transient across retries)
	ThrottleEpisodeStart time.Time `json:"-"`

	// Runtime / Transient Configuration. The store controls persistence with
	// explicit projections because encoding/gob ignores struct tags. Headers are
	// retained only in per-download detail state for authenticated resumes.
	IsResume           bool                 `json:"-"`
	ProgressCh         chan<- DownloadEvent `json:"-"`
	ProgressState      interface{}          `json:"-"` // typically *progress.DownloadProgress
	Runtime            *RuntimeConfig       `json:"-"`
	Headers            map[string]string    `json:"-"`
	Limiter            ByteLimiter          `json:"-"`
	IsExplicitCategory bool                 `json:"-"`
	SupportsRange      bool                 `json:"-"`
}

// IsRecoveryCheckpoint identifies a live or fully synced crash snapshot.
// A later network error can replace the history entry's interruption code.
func (r *DownloadRecord) IsRecoveryCheckpoint() bool {
	return r != nil && (r.Status == "downloading" || r.Status == "verifying")
}

// MasterList holds all tracked downloads.
type MasterList struct {
	Downloads []DownloadRecord `json:"downloads"`
}

const (
	PhaseRemovalCleanup = "removal_cleanup"
	PhasePurgeCleanup   = "purge_cleanup"
)

// DownloadStatus is the transient view returned to the TUI and API clients.
type DownloadStatus struct {
	ReceivedBytes    bool           `json:"received_bytes,omitempty"`
	Phase            string         `json:"phase,omitempty"`
	MaxConnections   int            `json:"max_connections,omitempty"`
	Artifact         ArtifactPolicy `json:"artifact,omitzero"`
	ErrorCode        string         `json:"error_code,omitempty"`
	Processing       bool           `json:"processing,omitempty"`
	Processed        bool           `json:"processed,omitempty"`
	HookError        string         `json:"hook_error,omitempty"`
	Moving           bool           `json:"moving,omitempty"`
	FileMissing      bool           `json:"file_missing,omitempty"`
	CategoryOverride *string        `json:"category_override,omitempty"`
	ID               string         `json:"id"`
	URL              string         `json:"url"`
	Filename         string         `json:"filename"`
	DestPath         string         `json:"dest_path,omitempty"`
	TotalSize        int64          `json:"total_size"`
	Downloaded       int64          `json:"downloaded"`
	Progress         float64        `json:"progress"`
	Speed            float64        `json:"speed"`
	Status           string         `json:"status"`
	Error            string         `json:"error,omitempty"`
	ETA              int64          `json:"eta"`
	Connections      int            `json:"connections"`
	AddedAt          int64          `json:"added_at"`
	TimeTaken        int64          `json:"time_taken"`
	AvgSpeed         float64        `json:"avg_speed"`
	RateLimit        int64          `json:"rate_limit,omitempty"`
	RateLimitSet     bool           `json:"rate_limit_set,omitempty"`
}

// CancelResult carries enough metadata for callers to emit lifecycle events
// without creating an import cycle back to the worker pool.
type CancelResult struct {
	Found     bool
	Filename  string
	DestPath  string
	Completed bool
	WasQueued bool
}

type MirrorStatus struct {
	URL    string
	Active bool
	Error  bool
}

// ChunkStatus represents the status of a visualization chunk
type ChunkStatus int

const (
	ChunkPending     ChunkStatus = 0 // 00
	ChunkDownloading ChunkStatus = 1 // 01
	ChunkCompleted   ChunkStatus = 2 // 10 (Bit 2 set)
)
