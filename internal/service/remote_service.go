package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

// RemoteDownloadService implements DownloadService for a remote daemon.
type RemoteDownloadService struct {
	BaseURL   string
	Token     string
	Client    *http.Client
	SSEClient *http.Client
	ctx       context.Context
	cancel    context.CancelFunc
}

// apiError retains the response status so callers can classify failures.
type apiError struct {
	StatusCode int
	Body       string
}

func (e *apiError) Error() string { return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Body) }

// NewRemoteDownloadService creates a new remote service instance.
func NewRemoteDownloadService(baseURL string, token string, opts HTTPClientOptions) (*RemoteDownloadService, error) {
	ctx, cancel := context.WithCancel(context.Background())
	client, err := NewHTTPClient(opts)
	if err != nil {
		cancel()
		return nil, err
	}
	client.CheckRedirect = SameOriginRedirectPolicy
	sseClient, err := NewStreamingHTTPClient(opts)
	if err != nil {
		cancel()
		return nil, err
	}
	sseClient.CheckRedirect = SameOriginRedirectPolicy
	return &RemoteDownloadService{
		BaseURL:   baseURL,
		Token:     token,
		Client:    client,
		SSEClient: sseClient,
		ctx:       ctx,
		cancel:    cancel,
	}, nil
}

func (s *RemoteDownloadService) doRequest(method, path string, body interface{}) (*http.Response, error) {
	return s.doRequestWithContext(s.ctx, method, path, body)
}

func (s *RemoteDownloadService) doRequestWithContext(ctx context.Context, method, path string, body interface{}) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewBuffer(jsonBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, s.BaseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+s.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= 400 {
		defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
		// Limit error body read to 1KB to prevent DoS
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, utils.KiB))
		return nil, &apiError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
	}

	return resp, nil
}

// List returns the status of all active and completed downloads.
func (s *RemoteDownloadService) List() ([]types.DownloadStatus, error) {
	return s.ListContext(context.Background())
}

// ListContext returns download statuses while honoring the caller's deadline.
func (s *RemoteDownloadService) ListContext(ctx context.Context) ([]types.DownloadStatus, error) {
	requestCtx, cancel := mergeContexts(s.ctx, ctx)
	defer cancel()

	resp, err := s.doRequestWithContext(requestCtx, "GET", "/list", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	var statuses []types.DownloadStatus
	if err := json.NewDecoder(resp.Body).Decode(&statuses); err != nil {
		return nil, err
	}
	return statuses, nil
}

// History returns completed downloads
func (s *RemoteDownloadService) History() ([]types.DownloadRecord, error) {
	resp, err := s.doRequest("GET", "/history", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	var history []types.DownloadRecord
	if err := json.NewDecoder(resp.Body).Decode(&history); err != nil {
		return nil, err
	}
	return history, nil
}

func (s *RemoteDownloadService) GetSettings() (*config.Settings, error) {
	resp, err := s.doRequest("GET", "/settings", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	return decodeRemoteSettings(resp.Body)
}

func decodeRemoteSettings(body io.Reader) (*config.Settings, error) {
	settings := config.DefaultSettings()
	if err := json.NewDecoder(body).Decode(settings); err != nil {
		return nil, err
	}
	if err := settings.NormalizeValues(); err != nil {
		return nil, fmt.Errorf("server returned invalid settings: %w", err)
	}
	if err := settings.ValidateStrict(false); err != nil {
		return nil, fmt.Errorf("server returned invalid settings: %w", err)
	}
	return settings, nil
}

func (s *RemoteDownloadService) UpdateSettings(settings *config.Settings) error {
	resp, err := s.doRequest("PUT", "/settings", settings)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

func (s *RemoteDownloadService) PatchSettings(patch config.SettingsPatch) (*config.Settings, error) {
	resp, err := s.doRequest(http.MethodPatch, "/settings", patch)
	if err != nil {
		var responseErr *apiError
		if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusConflict {
			return nil, fmt.Errorf("%w: %w", config.ErrSettingsConflict, err)
		}
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return decodeRemoteSettings(resp.Body)
}

// GetStatus returns a status for a single download by id.
func (s *RemoteDownloadService) GetStatus(id string) (*types.DownloadStatus, error) {
	resp, err := s.doRequest("GET", "/download?id="+url.QueryEscape(id), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	var status types.DownloadStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, err
	}
	return &status, nil
}

// Add queues a new download.
func (s *RemoteDownloadService) Add(url string, path string, filename string, mirrors []string, headers map[string]string, isExplicitCategory bool, workers int, minChunkSize int64) (string, error) {
	return s.AddWithID(url, path, filename, mirrors, headers, "", isExplicitCategory, workers, minChunkSize)
}

// AddWithID queues a new download with a caller-provided id.
func (s *RemoteDownloadService) AddWithID(downloadURL string, path string, filename string, mirrors []string, headers map[string]string, id string, isExplicitCategory bool, workers int, minChunkSize int64) (string, error) {
	req := map[string]interface{}{
		"url":                  downloadURL,
		"path":                 path,
		"filename":             filename,
		"mirrors":              mirrors,
		"headers":              headers,
		"skip_approval":        true,
		"is_explicit_category": isExplicitCategory,
	}
	if workers > 0 {
		req["workers"] = workers
	}
	if minChunkSize > 0 {
		req["min_chunk_size"] = minChunkSize
	}

	endpoint := "/download"
	if id != "" {
		endpoint += "?id=" + url.QueryEscape(id)
	}
	resp, err := s.doRequest("POST", endpoint, req)
	if err != nil {
		return "", err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result["id"], nil
}

// Pause pauses an active download.
func (s *RemoteDownloadService) Pause(id string) error {
	resp, err := s.doRequest("POST", "/pause?id="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// Resume resumes a paused download.
func (s *RemoteDownloadService) Resume(id string) error {
	resp, err := s.doRequest("POST", "/resume?id="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// ResumeBatch resumes multiple paused downloads efficiently.
func (s *RemoteDownloadService) ResumeBatch(ids []string) []error {
	errs := make([]error, len(ids))
	if len(ids) == 0 {
		return errs
	}

	resp, err := s.doRequest(http.MethodPost, "/resume/batch", map[string][]string{"ids": ids})
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		// Older daemons lack this route. Never replay an ambiguous batch failure.
		switch apiErr.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			for i, id := range ids {
				errs[i] = s.Resume(id)
			}
			return errs
		}
	}
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		err = decodeResumeResults(resp.Body, ids, errs)
	}
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
	}
	return errs
}

func decodeResumeResults(body io.Reader, ids []string, errs []error) error {
	var reply struct {
		Results []struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		} `json:"results"`
	}
	if err := json.NewDecoder(body).Decode(&reply); err != nil {
		return err
	}
	if len(reply.Results) != len(ids) {
		return fmt.Errorf("resume batch: received %d results for %d downloads", len(reply.Results), len(ids))
	}
	for i, result := range reply.Results {
		if result.ID != ids[i] {
			return fmt.Errorf("resume batch: expected ID %q at position %d, got %q", ids[i], i, result.ID)
		}
		if result.Error != "" {
			errs[i] = errors.New(result.Error)
		}
	}
	return nil
}

// UpdateURL updates the URL of a paused or errored download via the remote API.
func (s *RemoteDownloadService) UpdateURL(id string, newURL string) error {
	req := map[string]string{
		"url": newURL,
	}
	resp, err := s.doRequest("PUT", "/update-url?id="+url.QueryEscape(id), req)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// Delete cancels and removes a download.
func (s *RemoteDownloadService) Delete(id string) error {
	resp, err := s.doRequest("POST", "/delete?id="+url.QueryEscape(id), nil)
	// Some APIs use DELETE method, checking previous implementation in server it supports both POST and DELETE
	// but mostly POST for actions. Let's stick to POST as per server implementation.
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// Purge cancels and removes a download, and deletes its files from disk.
func (s *RemoteDownloadService) Purge(id string) error {
	resp, err := s.doRequest("POST", "/purge?id="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// Shutdown stops the service.
func (s *RemoteDownloadService) Shutdown() error {
	s.cancel()
	return nil
}

// SetRateLimit sets the speed limit for a specific download on the remote daemon
func (s *RemoteDownloadService) SetRateLimit(id string, rate int64) error {
	if rate < 0 {
		return fmt.Errorf("rate limit must be non-negative")
	}
	resp, err := s.doRequest("POST", fmt.Sprintf("/rate-limit?id=%s&rate=%d", url.QueryEscape(id), rate), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// ClearRateLimit clears a specific download's speed limit override on the remote daemon.
func (s *RemoteDownloadService) ClearRateLimit(id string) error {
	resp, err := s.doRequest("POST", fmt.Sprintf("/rate-limit?id=%s&inherit=true", url.QueryEscape(id)), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// SetGlobalRateLimit sets the remote daemon's global speed limit.
func (s *RemoteDownloadService) SetGlobalRateLimit(rate int64) error {
	if rate < 0 {
		return fmt.Errorf("rate limit must be non-negative")
	}
	resp, err := s.doRequest("POST", fmt.Sprintf("/rate-limit/global?rate=%d", rate), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// SetDefaultRateLimit sets the remote daemon's inherited per-download speed limit.
func (s *RemoteDownloadService) SetDefaultRateLimit(rate int64) error {
	if rate < 0 {
		return fmt.Errorf("rate limit must be non-negative")
	}
	resp, err := s.doRequest("POST", fmt.Sprintf("/rate-limit/default?rate=%d", rate), nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return nil
}

// StreamEvents returns a channel that receives real-time download events via SSE.
func (s *RemoteDownloadService) StreamEvents(ctx context.Context) (<-chan types.DownloadEvent, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	streamCtx, cancel := mergeContexts(s.ctx, ctx)
	resp, err := s.openSSE(streamCtx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	ch := make(chan types.DownloadEvent, 100)
	go func() {
		defer cancel()
		s.streamWithReconnect(streamCtx, ch, resp)
	}()
	return ch, cancel, nil
}

// Publish emits an event into the service's event stream.
// Remote services do not accept client-side event injection.
func (s *RemoteDownloadService) Publish(msg types.DownloadEvent) error {
	return fmt.Errorf("publish not supported for remote service")
}

func (s *RemoteDownloadService) streamWithReconnect(ctx context.Context, ch chan types.DownloadEvent, resp *http.Response) {
	defer close(ch)
	for {
		err := s.consumeSSE(ctx, ch, resp)
		if ctx.Err() != nil {
			return
		}

		sendStreamStatus(ctx, ch, fmt.Sprintf("Remote event stream disconnected: %v; reconnecting", err), false)
		backoff := time.Second
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			resp, err = s.openSSE(ctx)
			if err == nil {
				sendStreamStatus(ctx, ch, "Remote event stream reconnected", true)
				break
			}
			sendStreamStatus(ctx, ch, fmt.Sprintf("Remote event stream reconnect failed: %v; retrying in %s", err, backoff), false)
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}

func mergeContexts(contexts ...context.Context) (context.Context, context.CancelFunc) {
	merged, cancel := context.WithCancel(context.Background())
	stops := make([]func() bool, 0, len(contexts))
	for _, ctx := range contexts {
		if ctx == nil {
			continue
		}
		stops = append(stops, context.AfterFunc(ctx, cancel))
	}
	return merged, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

func (s *RemoteDownloadService) openSSE(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.BaseURL+"/events", nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")

	resp, err := s.SSEClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		// Error responses can stall mid-message. Bound diagnostics without
		// imposing a lifetime on a successfully established event stream.
		timer := time.AfterFunc(time.Second, func() { _ = resp.Body.Close() })
		body, _ := io.ReadAll(io.LimitReader(resp.Body, utils.KiB))
		if timer.Stop() {
			_ = resp.Body.Close()
		}
		message := strings.TrimSpace(string(body))
		detail := resp.Status
		if message != "" {
			detail += ": " + message
		}
		return nil, fmt.Errorf("failed to connect to event stream: %s", detail)
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "text/event-stream" {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("failed to connect to event stream: unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	return resp, nil
}

func (s *RemoteDownloadService) consumeSSE(ctx context.Context, ch chan types.DownloadEvent, resp *http.Response) error {
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	for {
		eventType := ""
		var dataLines []string

		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			line = strings.TrimRight(line, "\r\n")

			// Blank line dispatches event
			if line == "" {
				break
			}
			// Comment/heartbeat
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
				continue
			}
		}

		if eventType == "" || len(dataLines) == 0 {
			continue
		}
		jsonData := strings.Join(dataLines, "\n")

		msg, err := types.DecodeSSEMessage([]byte(jsonData))
		if err != nil {
			utils.Debug("SSE decode error for event=%s payload_bytes=%d: %v", eventType, len(jsonData), err)
			continue
		}

		select {
		case ch <- msg:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func sendStreamStatus(ctx context.Context, ch chan types.DownloadEvent, message string, resync bool) {
	select {
	case ch <- types.DownloadEvent{Type: types.EventSystem, Message: message, ResyncRequired: resync}:
	case <-ctx.Done():
	}
}

func (s *RemoteDownloadService) ClearCompleted() (int64, error) {
	return s.doClearDownloads("/clear-completed")
}

func (s *RemoteDownloadService) ClearFailed() (int64, error) {
	return s.doClearDownloads("/clear-failed")
}

func (s *RemoteDownloadService) doClearDownloads(endpoint string) (int64, error) {
	resp, err := s.doRequest("POST", endpoint, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	var result struct {
		Deleted int64 `json:"deleted"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}

	return result.Deleted, nil
}

func (s *RemoteDownloadService) AssignCategory(id, category string, move bool) error {
	resp, err := s.doRequest("PUT", "/category?id="+url.QueryEscape(id), map[string]any{"category": category, "move": move})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("category update failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
