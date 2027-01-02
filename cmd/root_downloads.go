package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/orchestrator"
	"github.com/SurgeDM/Surge/internal/service"
	"github.com/SurgeDM/Surge/internal/store"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
	"github.com/google/uuid"
)

// Leave time to return a definitive failure before the extension's 25-second deadline.
const browserHandoffTimeout = 20 * time.Second

// DownloadRequest represents a download request from the browser extension
type DownloadRequest struct {
	ID                   string               `json:"id,omitempty"`
	Artifact             types.ArtifactPolicy `json:"artifact,omitzero"`
	URL                  string               `json:"url"`
	Filename             string               `json:"filename,omitempty"`
	Path                 string               `json:"path,omitempty"`
	RelativeToDefaultDir bool                 `json:"relative_to_default_dir,omitempty"`
	Mirrors              []string             `json:"mirrors,omitempty"`
	SkipApproval         bool                 `json:"skip_approval,omitempty"`          // Extension validated request, skip TUI prompt
	SkipDuplicateWarning bool                 `json:"skip_duplicate_warning,omitempty"` // Client opted out of duplicate warnings
	Headers              map[string]string    `json:"headers,omitempty"`                // Custom HTTP headers from browser (cookies, auth, etc.)
	IsExplicitCategory   bool                 `json:"is_explicit_category,omitempty"`
	Workers              int                  `json:"workers,omitempty"`        // Per-task worker count override (bypasses √size heuristic when >0)
	MinChunkSize         int64                `json:"min_chunk_size,omitempty"` // Per-task minimum chunk size override
}

type BatchDownloadRequest struct {
	Downloads    boundedDownloads `json:"downloads"`
	Path         string           `json:"path,omitempty"`
	SkipApproval bool             `json:"skip_approval,omitempty"`
}

const maxBatchDownloads = 1000

var errBatchTooLarge = errors.New("batch exceeds download limit")

type boundedDownloads []DownloadRequest

func (downloads *boundedDownloads) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*downloads = nil
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('[') {
		return fmt.Errorf("downloads must be an array")
	}
	*downloads = nil
	for decoder.More() {
		if len(*downloads) >= maxBatchDownloads {
			return errBatchTooLarge
		}
		var item DownloadRequest
		if err := decoder.Decode(&item); err != nil {
			return err
		}
		*downloads = append(*downloads, item)
	}
	_, err = decoder.Token()
	return err
}

type resolvedDownloadRequest struct {
	request       DownloadRequest
	settings      *config.Settings
	outPath       string
	urlForAdd     string
	mirrorsForAdd []string
	isDuplicate   bool
	isActive      bool
}

func handleDownload(w http.ResponseWriter, r *http.Request, defaultOutputDir string, service service.DownloadService) {
	if handleDownloadStatusRequest(w, r, service) {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if service == nil {
		http.Error(w, "Service unavailable", http.StatusInternalServerError)
		return
	}
	atomic.AddInt32(&pendingEnqueue, 1)
	defer atomic.AddInt32(&pendingEnqueue, -1)

	resolved, err := resolveDownloadRequest(r, defaultOutputDir)
	if err != nil {
		http.Error(w, err.Error(), jsonDecodeErrorStatus(err))
		return
	}

	if maybeRequireDownloadApproval(r.Context(), w, service, resolved) {
		return
	}

	newID, filename, err := enqueueDownloadRequest(r, service, resolved)
	if err != nil {
		if errors.Is(err, types.ErrIDExists) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		recordPreflightDownloadError(resolved.urlForAdd, resolved.outPath, err)
		publishSystemLog(fmt.Sprintf("Error adding download from %s: %v", utils.URLHostForLog(resolved.urlForAdd), err))
		status := http.StatusInternalServerError
		var networkErr net.Error
		switch {
		case errors.As(err, &networkErr) && networkErr.Timeout():
			status = http.StatusGatewayTimeout
		case errors.Is(err, types.ErrDestinationExists):
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}

	writeJSONResponse(w, http.StatusOK, map[string]interface{}{
		"status":   "queued",
		"message":  "Download queued successfully",
		"id":       newID,
		"filename": filename,
	})
}

func handleDownloadStatusRequest(w http.ResponseWriter, r *http.Request, service service.DownloadService) bool {
	if r.Method != http.MethodGet {
		return false
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "Missing id parameter", http.StatusBadRequest)
		return true
	}

	if service == nil {
		http.Error(w, "Service unavailable", http.StatusInternalServerError)
		return true
	}

	status, err := service.GetStatus(id)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else {
			http.Error(w, "Failed to read download status", http.StatusInternalServerError)
		}
		return true
	}

	writeJSONResponse(w, http.StatusOK, status)
	return true
}

func handleDuplicateCheck(w http.ResponseWriter, r *http.Request) {
	var request struct {
		URL string `json:"url"`
	}
	if err := decodeJSONBody(r, &request); err != nil {
		http.Error(w, "invalid json: "+err.Error(), jsonDecodeErrorStatus(err))
		return
	}
	url := strings.TrimSpace(request.URL)
	if url == "" {
		http.Error(w, "url is required", http.StatusBadRequest)
		return
	}
	primaryURL, _ := normalizeDownloadTargets(url, nil)
	exists, _ := resolveDuplicateState(primaryURL)
	writeJSONResponse(w, http.StatusOK, map[string]bool{"exists": exists})
}

func decodeAndValidateDownloadRequest(r *http.Request) (DownloadRequest, error) {
	var req DownloadRequest
	if err := decodeJSONBody(r, &req); err != nil {
		return DownloadRequest{}, fmt.Errorf("invalid json: %w", err)
	}
	return validateDownloadRequest(req)
}

func validateDownloadRequest(req DownloadRequest) (DownloadRequest, error) {
	req.ID = strings.TrimSpace(req.ID)
	if req.ID != "" {
		if err := store.ValidateDownloadID(req.ID); err != nil {
			return DownloadRequest{}, err
		}
	}
	if err := req.Artifact.Validate(); err != nil {
		return DownloadRequest{}, err
	}
	req.Artifact = req.Artifact.Normalized()
	if req.URL == "" {
		return DownloadRequest{}, fmt.Errorf("url is required")
	}
	filename := req.Filename
	if strings.Contains(filename, "..") {
		return DownloadRequest{}, fmt.Errorf("invalid filename")
	}
	if filename != "" && (!filepath.IsLocal(filename) || strings.ContainsAny(filename, "/\\:\x00") || filename == ".") {
		return DownloadRequest{}, fmt.Errorf("invalid filename")
	}
	requestPath := req.Path
	if strings.Contains(requestPath, "..") || strings.ContainsRune(requestPath, '\x00') {
		return DownloadRequest{}, fmt.Errorf("invalid path")
	}
	if req.RelativeToDefaultDir && requestPath != "" {
		// Linux filepath.IsAbs does not recognize Windows drive paths, so those
		// are normalized later against the daemon's default download directory.
		if filepath.IsAbs(requestPath) && !utils.IsWindowsAbsPath(requestPath) {
			return DownloadRequest{}, fmt.Errorf("invalid path")
		}
		cleanPath := filepath.Clean(requestPath)
		if cleanPath == ".." || strings.HasPrefix(cleanPath, ".."+string(filepath.Separator)) {
			return DownloadRequest{}, fmt.Errorf("invalid path")
		}
		requestPath = cleanPath
	}
	return DownloadRequest{
		ID:                   req.ID,
		Artifact:             req.Artifact,
		URL:                  req.URL,
		Filename:             filename,
		Path:                 requestPath,
		RelativeToDefaultDir: req.RelativeToDefaultDir,
		Mirrors:              req.Mirrors,
		SkipApproval:         req.SkipApproval,
		SkipDuplicateWarning: req.SkipDuplicateWarning,
		Headers:              req.Headers,
		IsExplicitCategory:   req.IsExplicitCategory,
		Workers:              req.Workers,
		MinChunkSize:         req.MinChunkSize,
	}, nil
}

func handleBatchDownload(w http.ResponseWriter, r *http.Request, defaultOutputDir string, service service.DownloadService) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if service == nil {
		http.Error(w, "Service unavailable", http.StatusInternalServerError)
		return
	}
	atomic.AddInt32(&pendingEnqueue, 1)
	defer atomic.AddInt32(&pendingEnqueue, -1)

	var req BatchDownloadRequest
	if err := decodeJSONBody(r, &req); err != nil {
		if errors.Is(err, errBatchTooLarge) {
			http.Error(w, fmt.Sprintf("batch exceeds %d downloads", maxBatchDownloads), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid json: "+err.Error(), jsonDecodeErrorStatus(err))
		return
	}
	if len(req.Downloads) == 0 {
		http.Error(w, "downloads are required", http.StatusBadRequest)
		return
	}
	if len(req.Downloads) > maxBatchDownloads {
		http.Error(w, fmt.Sprintf("batch exceeds %d downloads", maxBatchDownloads), http.StatusRequestEntityTooLarge)
		return
	}

	settings := getSettings()
	sharedPath := utils.EnsureAbsPath(resolveOutputDir(req.Path, false, defaultOutputDir, settings))
	requests := make([]types.DownloadEvent, 0, len(req.Downloads))

	for _, item := range req.Downloads {
		if item.Path == "" {
			item.Path = sharedPath
		}
		item.SkipApproval = req.SkipApproval
		validated, err := validateDownloadRequest(item)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !req.SkipApproval && validated.Artifact != (types.ArtifactPolicy{}) {
			http.Error(w, "Interactive approval does not support artifact policies", http.StatusConflict)
			return
		}
		urlForAdd, mirrorsForAdd := normalizeDownloadTargets(validated.URL, validated.Mirrors)
		itemPath := utils.EnsureAbsPath(resolveOutputDir(validated.Path, validated.RelativeToDefaultDir, defaultOutputDir, settings))
		requests = append(requests, types.DownloadEvent{
			Artifact:           validated.Artifact,
			Type:               types.EventRequest,
			DownloadID:         uuid.New().String(),
			URL:                urlForAdd,
			Filename:           validated.Filename,
			Path:               itemPath,
			Mirrors:            mirrorsForAdd,
			Headers:            validated.Headers,
			IsExplicitCategory: validated.IsExplicitCategory,
			Workers:            validated.Workers,
			MinChunkSize:       validated.MinChunkSize,
		})
	}

	if !req.SkipApproval {
		if serverProgram == nil {
			writeJSONResponse(w, http.StatusConflict, map[string]string{
				"status":  "error",
				"message": "Batch confirmation requires the TUI",
			})
			return
		}
		batchID := uuid.New().String()
		if err := service.Publish(types.DownloadEvent{
			Type:        types.EventBatchRequest,
			DownloadID:  batchID,
			Path:        sharedPath,
			BatchEvents: requests,
		}); err != nil {
			http.Error(w, "Failed to notify TUI: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusAccepted, map[string]string{
			"status":  "pending_approval",
			"message": "Batch download request sent to TUI for confirmation",
			"id":      batchID,
		})
		return
	}

	queued := 0
	var failures []map[string]string
	for _, item := range requests {
		resolved := &resolvedDownloadRequest{
			request: DownloadRequest{
				Artifact:           item.Artifact,
				URL:                item.URL,
				Filename:           item.Filename,
				Path:               item.Path,
				Mirrors:            item.Mirrors,
				SkipApproval:       true,
				Headers:            item.Headers,
				IsExplicitCategory: item.IsExplicitCategory,
				Workers:            item.Workers,
				MinChunkSize:       item.MinChunkSize,
			},
			settings:      settings,
			outPath:       item.Path,
			urlForAdd:     item.URL,
			mirrorsForAdd: item.Mirrors,
		}
		if _, _, err := enqueueDownloadRequest(r, service, resolved); err != nil {
			recordPreflightDownloadError(item.URL, item.Path, err)
			publishSystemLog(fmt.Sprintf("Error adding download from %s: %v", utils.URLHostForLog(item.URL), err))
			failures = append(failures, map[string]string{
				"url":   item.URL,
				"error": err.Error(),
			})
			continue
		}
		queued++
	}

	if len(failures) > 0 {
		statusCode := http.StatusMultiStatus
		status := "partial"
		message := "Batch downloads partially queued"
		if queued == 0 {
			statusCode = http.StatusInternalServerError
			status = "error"
			message = "Batch downloads failed"
		}
		writeJSONResponse(w, statusCode, map[string]interface{}{
			"status":   status,
			"message":  message,
			"count":    queued,
			"failures": failures,
		})
		return
	}

	writeJSONResponse(w, http.StatusOK, map[string]interface{}{
		"status":  "queued",
		"message": "Batch downloads queued successfully",
		"count":   queued,
	})
}

func resolveDownloadRequest(r *http.Request, defaultOutputDir string) (*resolvedDownloadRequest, error) {
	settings := getSettings()
	req, err := decodeAndValidateDownloadRequest(r)
	if err != nil {
		return nil, err
	}

	if req.ID == "" && r != nil && r.URL != nil {
		req.ID = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	if req.ID != "" {
		if err := store.ValidateDownloadID(req.ID); err != nil {
			return nil, err
		}
	}

	utils.Debug("Received download request: host=%s, Filename=%s, Path=%s, HeaderCount=%d", utils.URLHostForLog(req.URL), req.Filename, req.Path, len(req.Headers))

	outPath := utils.EnsureAbsPath(resolveOutputDir(req.Path, req.RelativeToDefaultDir, defaultOutputDir, settings))
	urlForAdd, mirrorsForAdd := normalizeDownloadTargets(req.URL, req.Mirrors)
	isDuplicate, isActive := resolveDuplicateState(urlForAdd)

	utils.Debug("Download request: host=%s, Filename=%s, SkipApproval=%v, isDuplicate=%v, isActive=%v", utils.URLHostForLog(urlForAdd), req.Filename, req.SkipApproval, isDuplicate, isActive)

	return &resolvedDownloadRequest{
		request:       req,
		settings:      settings,
		outPath:       outPath,
		urlForAdd:     urlForAdd,
		mirrorsForAdd: mirrorsForAdd,
		isDuplicate:   isDuplicate,
		isActive:      isActive,
	}, nil
}

func normalizeDownloadTargets(url string, mirrors []string) (string, []string) {
	if len(mirrors) == 0 && strings.Contains(url, ",") {
		return ParseURLArg(url)
	}
	return url, mirrors
}

func resolveDuplicateState(urlForAdd string) (bool, bool) {
	activeDownloadsFunc := func() map[string]*types.DownloadRecord {
		active := make(map[string]*types.DownloadRecord)
		if GlobalPool != nil {
			for _, cfg := range GlobalPool.GetAll() {
				c := cfg
				active[c.ID] = &c
			}
		}
		return active
	}

	dupResult := orchestrator.CheckForDuplicate(urlForAdd, activeDownloadsFunc)
	if dupResult == nil {
		return false, false
	}
	return dupResult.Exists, dupResult.IsActive
}

func maybeRequireDownloadApproval(ctx context.Context, w http.ResponseWriter, service service.DownloadService, resolved *resolvedDownloadRequest) bool {
	req := resolved.request

	// EXTENSION VETTING SHORTCUT:
	// If SkipApproval is true, we trust the extension completely.
	// The backend will auto-rename duplicate files, so no need to reject.
	if req.SkipApproval {
		utils.Debug("Extension request: skipping all prompts, proceeding with download")
		return false
	}

	shouldPrompt := shouldRequireDownloadApproval(resolved)
	if !shouldPrompt {
		return false
	}

	if serverProgram != nil {
		if req.Artifact != (types.ArtifactPolicy{}) {
			http.Error(w, "Interactive approval does not support artifact policies", http.StatusConflict)
			return true
		}
		utils.Debug("Requesting TUI confirmation for host %s (Duplicate: %v)", utils.URLHostForLog(req.URL), resolved.isDuplicate)

		downloadID := req.ID
		if downloadID == "" {
			downloadID = uuid.New().String()
		}
		var approvalResult chan error
		var approvalContext context.Context
		if req.ID != "" {
			approvalResult = make(chan error)
			var cancel context.CancelFunc
			approvalContext, cancel = context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
		}
		event := types.DownloadEvent{
			Type:                 types.EventRequest,
			DownloadID:           downloadID,
			URL:                  resolved.urlForAdd,
			Filename:             req.Filename,
			Path:                 resolved.outPath,
			Mirrors:              resolved.mirrorsForAdd,
			Headers:              req.Headers,
			IsExplicitCategory:   req.IsExplicitCategory,
			SkipDuplicateWarning: req.SkipDuplicateWarning,
			Workers:              req.Workers,
			MinChunkSize:         req.MinChunkSize,
			ApprovalResult:       approvalResult,
			ApprovalContext:      approvalContext,
		}
		if approvalResult != nil {
			go serverProgram.Send(event)
			select {
			case err := <-approvalResult:
				if err != nil {
					http.Error(w, err.Error(), http.StatusConflict)
					return true
				}
			case <-approvalContext.Done():
				http.Error(w, "TUI did not respond to download request", http.StatusServiceUnavailable)
				return true
			}
			notification := types.DownloadEvent{
				Type:       types.EventSystem,
				DownloadID: downloadID,
				Message:    "Download request sent to TUI for confirmation",
			}
			// The TUI has already accepted the request; a failed system
			// notification must not tell the client to retry.
			if err := service.Publish(notification); err != nil {
				utils.Debug("Failed to publish confirmation notification for %s: %v", downloadID, err)
			}
		} else if err := service.Publish(event); err != nil {
			recordPreflightDownloadError(resolved.urlForAdd, resolved.outPath, err)
			publishSystemLog(fmt.Sprintf("Error adding download from %s: %v", utils.URLHostForLog(resolved.urlForAdd), err))
			http.Error(w, "Failed to notify TUI: "+err.Error(), http.StatusInternalServerError)
			return true
		}

		writeJSONResponse(w, http.StatusAccepted, map[string]string{
			"status":  "pending_approval",
			"message": "Download request sent to TUI for confirmation",
			"id":      downloadID,
		})
		return true
	}

	// HEADLESS/SERVER MODE:
	// If we're here, shouldPrompt must be true but we have no TUI.
	// We auto-approve non-duplicates and requests that opted out of duplicate
	// warnings, as there is no confirmation prompt in headless mode.
	if !resolved.isDuplicate || req.SkipDuplicateWarning {
		utils.Debug("Headless mode: auto-approving extension request (bypass ExtensionPrompt)")
		return false
	}

	writeJSONResponse(w, http.StatusConflict, map[string]string{
		"status":  "error",
		"message": "Download rejected: Duplicate download detected (Headless mode)",
	})
	return true
}

func shouldRequireDownloadApproval(resolved *resolvedDownloadRequest) bool {
	return config.Resolve[bool](resolved.settings.Extension.ExtensionPrompt) ||
		(config.Resolve[bool](resolved.settings.General.WarnOnDuplicate) && resolved.isDuplicate && !resolved.request.SkipDuplicateWarning)
}

func enqueueDownloadRequest(r *http.Request, service service.DownloadService, resolved *resolvedDownloadRequest) (string, string, error) {
	lifecycle, err := lifecycleForLocalService(service)
	if err != nil {
		return "", "", fmt.Errorf("failed to initialize lifecycle manager: %w", err)
	}

	req := resolved.request
	reqID := req.ID
	if reqID == "" && r != nil && r.URL != nil {
		reqID = strings.TrimSpace(r.URL.Query().Get("id"))
	}

	if lifecycle != nil {
		dlReq := &orchestrator.DownloadRequest{Artifact: req.Artifact,
			URL:                resolved.urlForAdd,
			Filename:           req.Filename,
			Path:               resolved.outPath,
			Mirrors:            resolved.mirrorsForAdd,
			Headers:            req.Headers,
			IsExplicitCategory: req.IsExplicitCategory,
			Workers:            req.Workers,
			MinChunkSize:       req.MinChunkSize,
		}
		if r.Header.Get("X-Requested-With") == "SurgeExtension" {
			dlReq.EnqueueTimeout = browserHandoffTimeout
		}
		// Use the application-level enqueue context instead of r.Context().
		// The HTTP request context is cancelled when the handler returns or
		// the client disconnects, which races against the server probe that
		// can take several seconds — causing sporadic "context cancelled"
		// failures on otherwise valid downloads.
		ctx := currentEnqueueContext()
		if reqID != "" {
			return lifecycle.EnqueueWithID(ctx, dlReq, reqID)
		}
		return lifecycle.Enqueue(ctx, dlReq)
	}

	if req.Artifact != (types.ArtifactPolicy{}) {
		return "", "", fmt.Errorf("server service does not support artifact policies")
	}
	if reqID != "" {
		id, err := service.AddWithID(resolved.urlForAdd, resolved.outPath, req.Filename, resolved.mirrorsForAdd, req.Headers, reqID, req.IsExplicitCategory, req.Workers, req.MinChunkSize)
		return id, req.Filename, err
	}
	id, err := service.Add(resolved.urlForAdd, resolved.outPath, req.Filename, resolved.mirrorsForAdd, req.Headers, req.IsExplicitCategory, req.Workers, req.MinChunkSize)
	return id, req.Filename, err
}

// processDownloads handles the logic of adding downloads either to local pool or remote server
// Returns the number of successfully added downloads
func processDownloads(urls []string, outputDir string, port int) int {
	successCount := 0

	// If port > 0, we are sending to a remote server
	if port > 0 {
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		token := resolveLocalToken()
		for _, arg := range urls {
			url, mirrors, err := parseAndNormalizeURLArg(arg)
			if err != nil {
				fmt.Printf("Error adding %s: %v\n", arg, err)
				continue
			}
			if url == "" {
				continue
			}
			err = sendToServer(url, mirrors, outputDir, baseURL, token)
			if err != nil {
				fmt.Printf("Error adding %s: %v\n", url, err)
			} else {
				successCount++
			}
		}
		return successCount
	}

	// Internal add (TUI or Headless mode)
	if GlobalService == nil {
		fmt.Fprintln(os.Stderr, "Error: GlobalService not initialized")
		return 0
	}

	settings := getSettings()

	lifecycle, err := lifecycleForLocalService(GlobalService)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: unable to initialize lifecycle manager:", err)
		return 0
	}

	for _, arg := range urls {
		// Validation
		if arg == "" {
			continue
		}

		url, mirrors, err := parseAndNormalizeURLArg(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error adding %s: %v\n", arg, err)
			continue
		}
		if url == "" {
			continue
		}

		// Prepare output path
		outPath := resolveOutputDir(outputDir, false, "", settings)
		outPath = utils.EnsureAbsPath(outPath)

		// CLI explicit arg means we do not auto-route when user provided an explicit output path.
		isExplicit := isExplicitOutputPath(outPath, config.Resolve[string](settings.General.DefaultDownloadDir))
		if lifecycle == nil {
			err = fmt.Errorf("lifecycle manager unavailable")
			recordPreflightDownloadError(url, outPath, err)
			publishSystemLog(fmt.Sprintf("Error adding download from %s: %v", utils.URLHostForLog(url), err))
			continue
		}

		_, _, err = lifecycle.Enqueue(currentEnqueueContext(), &orchestrator.DownloadRequest{
			URL:                url,
			Path:               outPath,
			Mirrors:            mirrors,
			IsExplicitCategory: isExplicit,
		})
		if err != nil {
			recordPreflightDownloadError(url, outPath, err)
			publishSystemLog(fmt.Sprintf("Error adding download from %s: %v", utils.URLHostForLog(url), err))
			continue
		}
		successCount++
	}
	return successCount
}

func resolveOutputDir(reqPath string, relativeToDefaultDir bool, defaultOutputDir string, settings *config.Settings) string {
	outPath := reqPath

	if mapped := mapClientWindowsPath(reqPath, relativeToDefaultDir, defaultOutputDir, settings); mapped != "" {
		return mapped
	}

	if relativeToDefaultDir && reqPath != "" {
		baseDir := config.Resolve[string](settings.General.DefaultDownloadDir)
		if baseDir == "" {
			baseDir = defaultOutputDir
		}
		if baseDir == "" {
			baseDir = "."
		}
		outPath = filepath.Join(baseDir, reqPath)
	} else if outPath == "" {
		if defaultOutputDir != "" {
			outPath = defaultOutputDir
		} else if config.Resolve[string](settings.General.DefaultDownloadDir) != "" {
			outPath = config.Resolve[string](settings.General.DefaultDownloadDir)
		} else {
			outPath = "."
		}
	}

	return outPath
}

func mapClientWindowsPath(reqPath string, relativeToDefaultDir bool, defaultOutputDir string, settings *config.Settings) string {
	reqPath = strings.TrimSpace(reqPath)
	if reqPath == "" || !utils.IsWindowsAbsPath(reqPath) {
		return ""
	}

	// On a Windows host, a Windows-absolute path is a real local path.
	// filepath.IsAbs returns true for it, so the normal code path handles it
	// correctly. Only remap when the daemon is running on a non-Windows OS
	// (i.e. the path is from a Windows browser extension talking to a Linux/macOS daemon).
	if runtime.GOOS == "windows" && filepath.IsAbs(reqPath) {
		return ""
	}

	baseDir := "."
	if relativeToDefaultDir {
		if settings != nil && strings.TrimSpace(config.Resolve[string](settings.General.DefaultDownloadDir)) != "" {
			baseDir = config.Resolve[string](settings.General.DefaultDownloadDir)
		} else if strings.TrimSpace(defaultOutputDir) != "" {
			baseDir = defaultOutputDir
		}
	} else {
		if strings.TrimSpace(defaultOutputDir) != "" {
			baseDir = defaultOutputDir
		} else if settings != nil && strings.TrimSpace(config.Resolve[string](settings.General.DefaultDownloadDir)) != "" {
			baseDir = config.Resolve[string](settings.General.DefaultDownloadDir)
		}
	}

	if mapped, ok := utils.MapWindowsPathToDefaultDir(reqPath, baseDir); ok {
		return mapped
	}

	if !shouldFallbackUnmappedWindowsPath(relativeToDefaultDir, runtime.GOOS) {
		return ""
	}

	// If we positively identified a Windows absolute path but could not
	// project it onto the server-side default directory, keep the download
	// rooted at baseDir instead of letting a bogus "E:/..." path turn into
	// a Linux-relative path via EnsureAbsPath.
	return filepath.Clean(baseDir)
}

func shouldFallbackUnmappedWindowsPath(relativeToDefaultDir bool, hostOS string) bool {
	return relativeToDefaultDir || hostOS != "windows"
}
