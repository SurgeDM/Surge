package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	downloadservice "github.com/SurgeDM/Surge/internal/service"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

var (
	ErrServiceUnavailable = errors.New("service unavailable")
	ErrDownloadNotFound   = errors.New("download not found")
	ErrNoDestinationPath  = errors.New("download has no destination path")
)

type rateLimitSettingsService interface {
	SetGlobalRateLimit(rate int64) error
	SetDefaultRateLimit(rate int64) error
}

type ResumeBatchRequest struct {
	IDs []string `json:"ids"`
}

type downloadActionResult struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

func registerHTTPRoutes(mux *http.ServeMux, port int, defaultOutputDir string, service downloadservice.DownloadService) {
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"status": "ok",
			"port":   port,
			"mode":   activeServerMode,
		})
	})

	mux.HandleFunc("/events", eventsHandler(service))
	mux.HandleFunc("/capabilities", requireMethod(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		_, results := service.(downloadservice.ResultService)
		artifacts := false
		if owner, ok := service.(interface{ SupportsArtifactPolicies() bool }); ok {
			artifacts = owner.SupportsArtifactPolicies()
		}
		writeJSONResponse(w, http.StatusOK, serverCapabilities{SchemaVersion: 1, Features: map[string]bool{"finalized_results": results, "artifact_sha256": artifacts, "destination_policy": artifacts}})
	}))

	// Settings persistence and live application are serialized by the owner.
	mux.HandleFunc("/settings", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := service.(downloadservice.SettingsService)
		if !ok {
			http.Error(w, "Settings service unavailable", http.StatusNotImplemented)
			return
		}
		if r.Method == http.MethodGet {
			settings, err := owner.GetSettings()
			if err != nil {
				http.Error(w, "Failed to retrieve settings: "+err.Error(), http.StatusInternalServerError)
				return
			}
			settings.Extension.AuthToken.Value = ""
			writeJSONResponse(w, http.StatusOK, settings)
			return
		}
		if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		editor, ok := service.(downloadservice.SettingsEditor)
		if !ok {
			http.Error(w, "Settings editing unavailable", http.StatusNotImplemented)
			return
		}
		var patch config.SettingsPatch
		var restartRequired bool
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			current, err := owner.GetSettings()
			if err != nil {
				http.Error(w, "Failed to retrieve settings: "+err.Error(), http.StatusInternalServerError)
				return
			}
			updated := current.Clone()
			if r.Method == http.MethodPost {
				fields, err := decodeSettingsPatch(r)
				if err == nil {
					err = applySettingsPatch(updated, fields)
				}
				if err != nil {
					http.Error(w, "Invalid settings: "+err.Error(), jsonDecodeErrorStatus(err))
					return
				}
			} else if err := decodeJSONBody(r, updated); err != nil {
				http.Error(w, "Invalid settings: "+err.Error(), jsonDecodeErrorStatus(err))
				return
			}
			if err := updated.NormalizeValues(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			patch = config.DiffSettings(current, updated)
			restartRequired = updated.RequiresRestartComparedTo(current)
		} else if err := decodeJSONBody(r, &patch); err != nil {
			http.Error(w, "Invalid settings patch: "+err.Error(), jsonDecodeErrorStatus(err))
			return
		}
		if patch.Categories != nil && categoryCommandsChanged(patch.Categories.Before, patch.Categories.Value) && !isDirectLoopbackRequest(r) {
			http.Error(w, "post-download commands can only be changed from the local host", http.StatusForbidden)
			return
		}
		updated, err := editor.PatchSettings(patch)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, downloadservice.ErrInvalidSettings) {
				status = http.StatusBadRequest
			}
			if errors.Is(err, config.ErrSettingsConflict) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			writeJSONResponse(w, http.StatusOK, map[string]interface{}{"status": "updated", "restart_required": restartRequired})
			return
		}
		updated.Extension.AuthToken.Value = ""
		writeJSONResponse(w, http.StatusOK, updated)
	})

	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		handleDownload(w, r, defaultOutputDir, service)
	})
	mux.HandleFunc("/download/result", requireMethod(http.MethodGet, withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		owner, ok := service.(downloadservice.ResultService)
		if !ok {
			http.Error(w, "Finalized results are unavailable on this server", http.StatusNotImplemented)
			return
		}
		// Only this endpoint certifies the post-finalization status contract.
		w.Header().Set("X-Surge-Result-Version", "1")
		status, err := owner.GetResult(id)
		if err != nil {
			code := lifecycleErrorStatus(err)
			if errors.Is(err, downloadservice.ErrArtifactUnavailable) {
				code = http.StatusConflict
			}
			http.Error(w, "Unable to retrieve finalized download result", code)
			return
		}
		if status == nil {
			http.Error(w, "Result unavailable", http.StatusInternalServerError)
			return
		}
		result := *status
		result.URL, result.Error = "", "" // No source credentials or raw errors in result snapshots.
		writeJSONResponse(w, http.StatusOK, result)
	})))
	mux.HandleFunc("/download/duplicate", requireMethod(http.MethodPost, handleDuplicateCheck))

	mux.HandleFunc("/download/batch", func(w http.ResponseWriter, r *http.Request) {
		handleBatchDownload(w, r, defaultOutputDir, service)
	})

	mux.HandleFunc("/pause", requireMethod(http.MethodPost, withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		if err := service.Pause(id); err != nil {
			http.Error(w, err.Error(), lifecycleErrorStatus(err))
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "pause_requested", "id": id})
	})))

	// Cancellation retains the same resumable checkpoint and record as pause.
	// Keep the destructive Delete operation separate for existing API clients.
	mux.HandleFunc("/cancel", requireMethod(http.MethodPost, withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		if err := service.Pause(id); err != nil {
			http.Error(w, err.Error(), lifecycleErrorStatus(err))
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "cancel_requested", "id": id})
	})))

	mux.HandleFunc("/pause-all", requireMethod(http.MethodPost, handlePauseAll(service)))

	mux.HandleFunc("/resume", requireMethod(http.MethodPost, withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		if err := service.Resume(id); err != nil {
			http.Error(w, err.Error(), lifecycleErrorStatus(err))
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "resume_requested", "id": id})
	})))

	mux.HandleFunc("/resume/batch", requireMethod(http.MethodPost, handleBatchResume(service)))

	mux.HandleFunc("/resume-all", requireMethod(http.MethodPost, handleResumeAll(service)))

	mux.HandleFunc("/delete", requireMethods(withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		if err := service.Delete(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "deleted", "id": id})
	}), http.MethodDelete, http.MethodPost))

	mux.HandleFunc("/purge", requireMethods(withRequiredID(func(w http.ResponseWriter, _ *http.Request, id string) {
		if err := service.Purge(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "purged", "id": id})
	}), http.MethodDelete, http.MethodPost))

	mux.HandleFunc("/list", requireMethod(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		statuses, err := service.List()
		if err != nil {
			http.Error(w, "Failed to list downloads: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, statuses)
	}))

	mux.HandleFunc("/shutdown", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, http.StatusAccepted, map[string]interface{}{
			"status": "shutting_down",
		})
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		requestGlobalShutdown("API requested shutdown")
	}))

	mux.HandleFunc("/publish", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Message string `json:"message"`
		}
		if err := decodeJSONBody(r, &request); err != nil {
			http.Error(w, "Error Decoding body :"+err.Error(), jsonDecodeErrorStatus(err))
			return
		}
		if request.Message == "" {
			http.Error(w, "Empty message field", http.StatusBadRequest)
			return
		}

		event := types.DownloadEvent{
			Type:    types.EventSystem,
			Message: request.Message,
		}
		if err := service.Publish(event); err != nil {
			http.Error(w, "Error publishing to Event stream:"+err.Error(), http.StatusInternalServerError)
			return
		}

		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"status": "event_published",
		})
	}))

	mux.HandleFunc("/history", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			history, err := service.History()
			if err != nil {
				http.Error(w, "Failed to retrieve history: "+err.Error(), http.StatusInternalServerError)
				return
			}
			sort.Slice(history, func(left, right int) bool {
				if history[left].CompletedAt == history[right].CompletedAt {
					return history[left].ID > history[right].ID
				}
				return history[left].CompletedAt > history[right].CompletedAt
			})
			writeJSONResponse(w, http.StatusOK, history)
		case http.MethodDelete:
			clearCount, err := service.ClearCompleted()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSONResponse(w, http.StatusOK, map[string]interface{}{
				"cleared": clearCount,
				"status":  "done",
			})
		default:
			http.Error(w, "Method not allowed!", http.StatusBadRequest)
		}
	})

	mux.HandleFunc("/settings/reload", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		reloader, ok := service.(interface{ ReloadSettingsFromDisk() error })
		if !ok {
			http.Error(w, "Settings service unavailable", http.StatusServiceUnavailable)
			return
		}
		err := reloader.ReloadSettingsFromDisk()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"status": "reloaded",
		})
	}))

	mux.HandleFunc("/open-file", requireMethod(http.MethodPost, withRequiredID(func(w http.ResponseWriter, r *http.Request, id string) {
		if err := ensureOpenActionRequestAllowed(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}

		destPath, err := resolveDownloadDestPath(service, id)
		if err != nil {
			http.Error(w, err.Error(), statusCodeForResolveDownloadError(err))
			return
		}

		if err := utils.OpenFile(destPath); err != nil {
			http.Error(w, "Failed to open file: "+err.Error(), http.StatusInternalServerError)
			return
		}

		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "ok", "id": id})
	})))

	mux.HandleFunc("/open-folder", requireMethod(http.MethodPost, withRequiredID(func(w http.ResponseWriter, r *http.Request, id string) {
		if err := ensureOpenActionRequestAllowed(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}

		destPath, err := resolveDownloadDestPath(service, id)
		if err != nil {
			http.Error(w, err.Error(), statusCodeForResolveDownloadError(err))
			return
		}

		if err := utils.OpenContainingFolder(destPath); err != nil {
			http.Error(w, "Failed to open folder: "+err.Error(), http.StatusInternalServerError)
			return
		}

		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "ok", "id": id})
	})))

	mux.HandleFunc("/category", requireMethod(http.MethodPut, withRequiredID(func(w http.ResponseWriter, r *http.Request, id string) {
		backend, ok := service.(downloadCategoryService)
		if !ok {
			http.Error(w, "Category assignment unsupported", http.StatusNotImplemented)
			return
		}
		var req struct {
			Category string `json:"category"`
			Move     bool   `json:"move"`
		}
		if err := decodeJSONBody(r, &req); err != nil {
			http.Error(w, "Invalid request body", jsonDecodeErrorStatus(err))
			return
		}
		if err := backend.AssignCategory(id, req.Category, req.Move); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "updated"})
	})))

	mux.HandleFunc("/mirror", requireMethod(http.MethodPut, withRequiredID(func(w http.ResponseWriter, r *http.Request, id string) {
		backend, ok := service.(downloadservice.MirrorService)
		if !ok {
			http.Error(w, "Adding mirrors is unsupported", http.StatusNotImplemented)
			return
		}
		var req struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
			Merge   bool              `json:"merge"`
		}
		if err := decodeJSONBody(r, &req); err != nil {
			http.Error(w, "Invalid request body", jsonDecodeErrorStatus(err))
			return
		}
		if err := backend.AddMirror(r.Context(), id, strings.TrimSpace(req.URL), req.Headers, req.Merge); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "updated"})
	})))

	mux.HandleFunc("/update-url", requireMethod(http.MethodPut, withRequiredID(func(w http.ResponseWriter, r *http.Request, id string) {
		var req map[string]string
		if err := decodeJSONBody(r, &req); err != nil {
			http.Error(w, "Invalid request body", jsonDecodeErrorStatus(err))
			return
		}

		newURL := req["url"]
		if newURL == "" {
			http.Error(w, "Missing url parameter in body", http.StatusBadRequest)
			return
		}

		if err := service.UpdateURL(id, newURL); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		writeJSONResponse(w, http.StatusOK, map[string]string{"status": "updated", "id": id, "url": newURL})
	})))

	mux.HandleFunc("/clear-completed", requireMethod(http.MethodPost, func(w http.ResponseWriter, _ *http.Request) {
		count, err := service.ClearCompleted()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]int64{"deleted": count})
	}))

	mux.HandleFunc("/clear-failed", requireMethod(http.MethodPost, func(w http.ResponseWriter, _ *http.Request) {
		count, err := service.ClearFailed()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]int64{"deleted": count})
	}))
	mux.HandleFunc("/rate-limit", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "" {
			http.Error(w, "Missing id parameter", http.StatusBadRequest)
			return
		}
		if isRateLimitInheritRequest(r) {
			if err := service.ClearRateLimit(id); err != nil {
				http.Error(w, err.Error(), statusCodeForRateLimitError(err))
				return
			}
			writeJSONResponse(w, http.StatusOK, map[string]string{"status": "rate_limit_inherited", "id": id})
			return
		}
		rate, rateStr, ok := parseRateLimitQuery(w, r)
		if !ok {
			return
		}

		if err := service.SetRateLimit(id, rate); err != nil {
			http.Error(w, err.Error(), statusCodeForRateLimitError(err))
			return
		}
		status := "rate_limited"
		if rate == 0 {
			status = "rate_unlimited"
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": status, "id": id, "rate": rateStr})
	}))

	mux.HandleFunc("/rate-limit/global", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		limiter, ok := service.(rateLimitSettingsService)
		if !ok {
			http.Error(w, "Service does not support global rate limits", http.StatusNotImplemented)
			return
		}
		rate, rateStr, ok := parseRateLimitQuery(w, r)
		if !ok {
			return
		}
		if err := limiter.SetGlobalRateLimit(rate); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		status := "global_rate_limited"
		if rate == 0 {
			status = "global_rate_unlimited"
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": status, "rate": rateStr})
	}))

	mux.HandleFunc("/rate-limit/default", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		limiter, ok := service.(rateLimitSettingsService)
		if !ok {
			http.Error(w, "Service does not support default rate limits", http.StatusNotImplemented)
			return
		}
		rate, rateStr, ok := parseRateLimitQuery(w, r)
		if !ok {
			return
		}
		if err := limiter.SetDefaultRateLimit(rate); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		status := "default_rate_limited"
		if rate == 0 {
			status = "default_rate_unlimited"
		}
		writeJSONResponse(w, http.StatusOK, map[string]string{"status": status, "rate": rateStr})
	}))
}

func handleBatchResume(service downloadservice.DownloadService) http.HandlerFunc {

	return func(w http.ResponseWriter, r *http.Request) {
		var req ResumeBatchRequest
		if err := decodeJSONBody(r, &req); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON body :%v", err), jsonDecodeErrorStatus(err))
			return
		}

		if len(req.IDs) == 0 {
			http.Error(w, "Download IDs are required.", http.StatusBadRequest)
			return
		}

		errs := service.ResumeBatch(req.IDs)
		res := make([]downloadActionResult, len(req.IDs))

		if len(errs) < len(req.IDs) {
			var serviceError error
			if len(errs) > 0 {
				serviceError = errs[0]
			}
			for i, id := range req.IDs {
				res[i].ID = id
				if serviceError != nil {
					res[i].Error = serviceError.Error()
				}
			}

			if serviceError != nil {
				writeJSONResponse(w, http.StatusServiceUnavailable, map[string]interface{}{
					"status":  "error",
					"error":   serviceError.Error(),
					"results": res,
				})
				return
			}
		} else {
			for i, id := range req.IDs {
				res[i].ID = id
				if errs[i] != nil {
					res[i].Error = errs[i].Error()
				}

			}
		}
		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"status":  "done",
			"results": res,
		})
	}
}

func handlePauseAll(service downloadservice.DownloadService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		downloadList, err := service.List()
		if err != nil {
			http.Error(w, fmt.Sprintf("Error getting downloads :%v", err), http.StatusInternalServerError)
			return
		}

		results := make([]downloadActionResult, 0)
		pauseCount := 0

		for _, download := range downloadList {
			if download.Status != "completed" && download.Status != "paused" && download.Status != "error" {
				result := downloadActionResult{
					ID: download.ID,
				}
				if err := service.Pause(download.ID); err != nil {
					result.Error = err.Error()
				} else {
					pauseCount++
				}
				results = append(results, result)
			}
		}
		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"results": results,
			"status":  "done",
			"paused":  pauseCount,
		})
	}
}

func handleResumeAll(service downloadservice.DownloadService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		downloadList, err := service.List()
		if err != nil {
			http.Error(w, fmt.Sprintf("Error getting downloads :%v", err), http.StatusInternalServerError)
			return
		}
		results := make([]downloadActionResult, 0)
		resumeCount := 0

		for _, download := range downloadList {
			if download.Status == "paused" {
				result := downloadActionResult{
					ID: download.ID,
				}
				if err := service.Resume(download.ID); err != nil {
					result.Error = err.Error()
				} else {
					resumeCount++
				}
				results = append(results, result)
			}
		}

		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"results": results,
			"status":  "done",
			"resumed": resumeCount,
		})
	}
}

func statusCodeForRateLimitError(err error) int {
	if errors.Is(err, types.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func isRateLimitInheritRequest(r *http.Request) bool {
	query := r.URL.Query()
	for _, inherit := range query["inherit"] {
		normalized := strings.ToLower(strings.TrimSpace(inherit))
		if normalized == "true" || normalized == "1" || normalized == "yes" || utils.IsRateLimitInherit(inherit) {
			return true
		}
	}

	return utils.IsRateLimitInherit(query.Get("rate"))
}

func parseRateLimitQuery(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	rateStr := r.URL.Query().Get("rate")
	if rateStr == "" {
		http.Error(w, "Missing rate parameter", http.StatusBadRequest)
		return 0, "", false
	}
	rate, err := strconv.ParseInt(rateStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid rate parameter (expected: integer bytes/sec, e.g. 10485760 for 10 MB/s)", http.StatusBadRequest)
		return 0, "", false
	}
	if rate < 0 {
		http.Error(w, "Rate parameter must be non-negative", http.StatusBadRequest)
		return 0, "", false
	}
	return rate, rateStr, true
}

func eventsHandler(service downloadservice.DownloadService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		stream, cleanup, err := service.StreamEvents(r.Context())
		if err != nil {
			http.Error(w, "Failed to subscribe to events", http.StatusInternalServerError)
			return
		}
		defer cleanup()

		_, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		controller := http.NewResponseController(w)
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
		if err := prepareSSEWrite(controller); err != nil {
			return
		}
		if err := flushSSEWrite(controller); err != nil {
			return
		}

		done := r.Context().Done()
		for {
			select {
			case <-done:
				return
			case msg, ok := <-stream:
				if !ok {
					return
				}

				frames, err := types.EncodeSSEMessages(msg)
				if err != nil {
					utils.Debug("Error encoding SSE event: %v", err)
					continue
				}
				if len(frames) == 0 {
					continue
				}

				if err := prepareSSEWrite(controller); err != nil {
					return
				}
				for _, frame := range frames {
					if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", frame.Event, frame.Data); err != nil {
						return
					}
				}
				if err := flushSSEWrite(controller); err != nil {
					return
				}
			}
		}
	}
}

// Bound writes per SSE batch so a stalled socket cannot retain a subscriber
// indefinitely. Test/middleware writers may not expose deadline support.
func prepareSSEWrite(controller *http.ResponseController) error {
	err := controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// Flush under the current deadline, then leave idle streams without a deadline.
// An expired write deadline cannot reliably be renewed after an idle interval.
func flushSSEWrite(controller *http.ResponseController) error {
	if err := controller.Flush(); err != nil {
		return err
	}
	err := controller.SetWriteDeadline(time.Time{})
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func requireMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return requireMethods(next, method)
}

func requireMethods(next http.HandlerFunc, methods ...string) http.HandlerFunc {
	allowed := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		allowed[method] = struct{}{}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := allowed[r.Method]; !ok {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func withRequiredID(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "" {
			http.Error(w, "Missing id parameter", http.StatusBadRequest)
			return
		}
		next(w, r, id)
	}
}

func writeJSONResponse(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		utils.Debug("Failed to encode response: %v", err)
	}
}

func resolveDownloadDestPath(service downloadservice.DownloadService, id string) (string, error) {
	if service == nil {
		return "", ErrServiceUnavailable
	}

	status, err := service.GetStatus(id)
	if err == nil && status != nil {
		if destPath := filepath.Clean(status.DestPath); destPath != "" && destPath != "." {
			return destPath, nil
		}
	}

	history, err := service.History()
	if err != nil {
		return "", fmt.Errorf("failed to read history: %w", err)
	}

	for _, entry := range history {
		if entry.ID != id {
			continue
		}
		destPath := filepath.Clean(entry.DestPath)
		if destPath == "" || destPath == "." {
			return "", fmt.Errorf("%w: %s", ErrNoDestinationPath, id)
		}
		return destPath, nil
	}

	return "", fmt.Errorf("%w: %s", ErrDownloadNotFound, id)
}

func statusCodeForResolveDownloadError(err error) int {
	switch {
	case errors.Is(err, ErrDownloadNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrServiceUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// isDirectLoopbackRequest rejects forwarded requests even when the proxy is local.
func isDirectLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() ||
		strings.TrimSpace(r.Header.Get("X-Forwarded-For")) != "" ||
		strings.TrimSpace(r.Header.Get("X-Real-IP")) != "" {
		return false
	}
	for _, value := range r.Header.Values("Forwarded") {
		if strings.TrimSpace(value) != "" {
			return false
		}
	}
	return true
}

func categoryCommandsChanged(before, after []config.Category) bool {
	commands := make(map[string]string)
	for _, c := range before {
		if c.PostDownloadCommand != "" {
			commands[c.Name] = c.PostDownloadCommand
		}
	}
	for _, c := range after {
		if c.PostDownloadCommand != commands[c.Name] {
			return true
		}
		delete(commands, c.Name)
	}
	return len(commands) != 0
}

func ensureOpenActionRequestAllowed(r *http.Request) error {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}

	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
		xri := strings.TrimSpace(r.Header.Get("X-Real-IP"))
		if xff == "" && xri == "" {
			return nil
		}
	}

	settings := getSettings()
	if settings != nil && config.Resolve[bool](settings.General.AllowRemoteOpenActions) {
		return nil
	}

	return fmt.Errorf("open actions are only allowed from local host")
}

func decodeJSONBody(r *http.Request, dst interface{}) error {
	defer func() {
		_ = r.Body.Close()
	}()
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("multiple JSON values in request body")
	}
	return nil
}

func jsonDecodeErrorStatus(err error) int {
	var limitErr *http.MaxBytesError
	if errors.As(err, &limitErr) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

type downloadCategoryService interface {
	AssignCategory(string, string, bool) error
}

// lifecycleErrorStatus gives clients a stable distinction between missing jobs,
// transition conflicts, and an unavailable engine without parsing diagnostics.
func lifecycleErrorStatus(err error) int {
	switch {
	case errors.Is(err, types.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, types.ErrCompleted), errors.Is(err, types.ErrPausing), errors.Is(err, types.ErrAlreadyActive):
		return http.StatusConflict
	case errors.Is(err, types.ErrServiceUnavailable), errors.Is(err, types.ErrEngineNotInit), errors.Is(err, types.ErrPoolNotInit):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}
