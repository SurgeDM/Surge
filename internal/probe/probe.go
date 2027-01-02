package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SurgeDM/Surge/internal/transport"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/utils"
)

type probeHostLock struct {
	slot chan struct{}
	refs int
}

var probeHostLocks = struct {
	sync.Mutex
	hosts map[string]*probeHostLock
}{hosts: make(map[string]*probeHostLock)}

// ErrProbeRequestCreation is returned when a probe request cannot be initialized.
var ErrProbeRequestCreation = errors.New("failed to create probe request")

// ProbeResult contains all metadata from server probe
type ProbeResult struct {
	Validator        types.HTTPValidator
	FileSize         int64
	SupportsRange    bool
	Filename         string
	DetectedFilename string
	ContentType      string
	Warning          string
}

// ProbeServer is the convenience entry point for callers that already hold a
// runtime config snapshot. For backwards compatibility, passing nil will use
// a zero-value RuntimeConfig.
func ProbeServer(ctx context.Context, rawurl string, filenameHint string, headers map[string]string) (*ProbeResult, error) {
	return ProbeServerWithProxy(ctx, rawurl, filenameHint, headers, nil)
}

// lockProbeHost sequentializes probes to one host without retaining a lock for every host ever seen.
func lockProbeHost(ctx context.Context, rawurl string) (func(), error) {
	parsed, err := neturl.Parse(rawurl)
	host := "unknown"
	if err == nil {
		host = parsed.Host
	}

	probeHostLocks.Lock()
	lock := probeHostLocks.hosts[host]
	if lock == nil {
		lock = &probeHostLock{slot: make(chan struct{}, 1)}
		probeHostLocks.hosts[host] = lock
	}
	lock.refs++
	probeHostLocks.Unlock()

	dropRef := func() {
		probeHostLocks.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(probeHostLocks.hosts, host)
		}
		probeHostLocks.Unlock()
	}

	select {
	case lock.slot <- struct{}{}:
	case <-ctx.Done():
		dropRef()
		return nil, ctx.Err()
	}
	release := func() {
		<-lock.slot
		dropRef()
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// ProbeServerWithProxy is the hot-path variant for callers that already know
// the effective proxy and want probe traffic to match the eventual download path
// without re-reading settings from disk.
func ProbeServerWithProxy(ctx context.Context, rawurl string, filenameHint string, headers map[string]string, runCfg *types.RuntimeConfig) (*ProbeResult, error) {
	return ProbeServerWithLimit(ctx, rawurl, filenameHint, headers, runCfg, nil)
}

// ProbeServerWithLimit uses a permit only while probing, after acquiring the host slot.
// A nil permits channel disables the global limit.
func ProbeServerWithLimit(ctx context.Context, rawurl string, filenameHint string, headers map[string]string, runCfg *types.RuntimeConfig, permits chan struct{}) (*ProbeResult, error) {
	return probeServer(ctx, rawurl, filenameHint, headers, runCfg, permits, "")
}

// ProbePinned reuses the existing recovery probe with a saved condition.
func ProbePinned(ctx context.Context, rawurl, filenameHint string, headers map[string]string, runCfg *types.RuntimeConfig, pin string) (*ProbeResult, error) {
	return probeServer(ctx, rawurl, filenameHint, headers, runCfg, nil, pin)
}

func probeServer(ctx context.Context, rawurl, filenameHint string, headers map[string]string, runCfg *types.RuntimeConfig, permits chan struct{}, pin string) (*ProbeResult, error) {
	utils.Debug("Probing server host: %s", utils.URLHostForLog(rawurl))

	// Sequentialize probes to the same host to prevent rate limiting (e.g., Google Drive).
	releaseHost, err := lockProbeHost(ctx, rawurl)
	if err != nil {
		return nil, fmt.Errorf("probe aborted while waiting for host: %w", err)
	}
	defer releaseHost()
	if permits != nil {
		select {
		case <-permits:
			defer func() { permits <- struct{}{} }()
		case <-ctx.Done():
			return nil, fmt.Errorf("probe aborted while waiting for a permit: %w", ctx.Err())
		}
	}

	var proxyURL, customDNS string
	if runCfg != nil {
		proxyURL = runCfg.ProxyURL
		customDNS = runCfg.CustomDNS
	}

	transport_ := transport.DefaultNetworkPool.AcquireTransport(proxyURL, customDNS, 0)
	defer transport.DefaultNetworkPool.ReleaseTransport(transport_)

	client := &http.Client{
		Transport: transport_,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if len(via) > 0 {
				utils.CopyRedirectHeaders(req, via[0])
			}
			return nil
		},
	}

	for attempt := range 3 {
		if ctx.Err() != nil {
			if err == nil {
				err = fmt.Errorf("probe request aborted: %w", ctx.Err())
			}
			break
		}

		if attempt > 0 {
			select {
			case <-ctx.Done():
				err = fmt.Errorf("probe request aborted during retry: %w", ctx.Err())
			case <-time.After(1 * time.Second):
			}
			if ctx.Err() != nil {
				break
			}
			utils.Debug("Retrying probe... attempt %d", attempt+1)
		}

		probeCtx, cancel := context.WithTimeout(ctx, types.ProbeTimeout)

		req, reqErr := newProbeRequest(probeCtx, rawurl, headers, runCfg, true)
		if reqErr != nil {
			cancel()
			err = fmt.Errorf("%w: %w", ErrProbeRequestCreation, reqErr)
			break
		}

		var resp *http.Response
		transport.SetIfRange(req, pin)
		resp, err = client.Do(req)

		// Some origins reject ranged probes outright; a second request without Range
		// lets us still discover filename and size for sequential downloads.
		if err == nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed) {
			utils.Debug("Probe got %d, retrying without Range header", resp.StatusCode)
			_ = resp.Body.Close() // Close previous response

			reqNoRange, reqNoRangeErr := newProbeRequest(probeCtx, rawurl, headers, runCfg, false)
			if reqNoRangeErr != nil {
				cancel()
				err = fmt.Errorf("%w without range: %w", ErrProbeRequestCreation, reqNoRangeErr)
				break
			}

			resp, err = client.Do(reqNoRange)
		}

		if err != nil {
			cancel()
			continue
		}

		defer cancel()
		if err := transport.CheckIfRange(resp, pin); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		result, err := readProbeResponse(resp, rawurl, filenameHint)
		if err != nil {
			return nil, err
		}
		// A body timeout can leave usable metadata. Honor caller cancellation even then.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("probe aborted while reading response: %w", err)
		}
		return result, nil
	}

	return nil, fmt.Errorf("probe request failed after retries: %w", err)
}

func readProbeResponse(resp *http.Response, rawurl, filenameHint string) (*ProbeResult, error) {
	defer func() {
		// Only drain a small amount of data (32KB) to allow connection reuse for small responses (e.g., 206 Partial Content).
		// For large responses (e.g., 200 OK), reading the whole file into discard takes too long.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32*utils.KiB))
		_ = resp.Body.Close()
	}()

	utils.Debug("Probe response status: %d", resp.StatusCode)
	result := &ProbeResult{}

	// Only a 206 response proves resume-safe range support; a 200 means the
	// downloader must fall back to a single sequential stream.
	switch resp.StatusCode {
	case http.StatusPartialContent: // 206
		size, _, err := transport.ValidateContentRange(resp, 0, 0, 0)
		if err != nil {
			return nil, err
		}
		result.Validator = transport.HTTPValidator(resp.Header)
		result.SupportsRange = true
		result.FileSize = size
		utils.Debug("Range supported, file size: %d", result.FileSize)

	case http.StatusOK: // 200 - server ignores Range header
		result.SupportsRange = false
		contentLength := resp.Header.Get("Content-Length")
		if contentLength != "" {
			result.FileSize, _ = strconv.ParseInt(contentLength, 10, 64)
		}
		utils.Debug("Range NOT supported (got 200), file size: %d", result.FileSize)

	default:
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	name, _, err := utils.DetermineFilename(rawurl, resp)
	if err != nil {
		utils.Debug("Error determining filename: %v", err)
		name = "download.bin"
	}

	result.DetectedFilename = name

	if filenameHint != "" {
		result.Filename = filenameHint
	} else {
		result.Filename = name
	}

	result.ContentType = resp.Header.Get("Content-Type")
	result.Warning = suspiciousResponseWarning(result.Filename, result.ContentType, result.FileSize)
	if result.Warning != "" {
		utils.Debug("Probe warning: %s", result.Warning)
	}

	utils.Debug("Probe complete - filename: %s, size: %d, range: %v",
		result.Filename, result.FileSize, result.SupportsRange)

	return result, nil
}

// LooksLikeWebpage reports whether probe metadata indicates an HTML document
// rather than a typical file download.
func LooksLikeWebpage(filename, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml+xml") {
		return true
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".html", ".htm", ".xhtml":
		return true
	default:
		return false
	}
}

func suspiciousResponseWarning(filename, contentType string, size int64) string {
	if size <= 0 || size > 512 {
		return ""
	}
	ct := strings.ToLower(contentType)
	if !strings.Contains(ct, "text/plain") && !strings.Contains(ct, "text/html") {
		return ""
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".7z", ".zip", ".rar", ".gz", ".xz", ".exe", ".pdf", ".png", ".jpg":
		return fmt.Sprintf("%s: server returned only %d bytes of text; this may be an error message instead of the requested file", filename, size)
	}
	return ""
}

func newProbeRequest(ctx context.Context, rawurl string, headers map[string]string, runCfg *types.RuntimeConfig, includeRange bool) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}

	for key, val := range headers {
		if strings.EqualFold(key, "If-Range") || strings.EqualFold(key, "Range") || strings.EqualFold(key, "Accept-Encoding") {
			continue
		}
		req.Header.Set(key, val)
	}

	if includeRange {
		req.Header.Set("Range", "bytes=0-0")
	}
	// Without Accept-Encoding a server may compress the response, and its size
	// would then describe gzip bytes. Downloads fetch identity bytes, so probe them.
	req.Header.Set("Accept-Encoding", "identity")
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", runCfg.GetUserAgent())
	}
	return req, nil
}

// ProbeMirrors is the convenience wrapper for callers that need mirror probing
// with an explicit runtime config snapshot.
func ProbeMirrors(ctx context.Context, mirrors []string) (valid []string, errs map[string]error) {
	return ProbeMirrorsWithProxy(ctx, mirrors, nil)
}

// ProbeMirrorsWithProxy preserves caller order so mirror priority remains stable.
func ProbeMirrorsWithProxy(ctx context.Context, mirrors []string, runCfg *types.RuntimeConfig) (valid []string, errs map[string]error) {
	valid, _, errs = ProbeMirrorSources(ctx, mirrors, runCfg, nil)
	return valid, errs
}

// ProbeMirrorSources returns each source's own validator in addition to its availability.
func ProbeMirrorSources(ctx context.Context, mirrors []string, runCfg *types.RuntimeConfig, pins types.SourceValidators) (valid []string, validators types.SourceValidators, errs map[string]error) {
	candidates := orderedUniqueMirrors(mirrors)
	utils.Debug("Probing %d mirrors...", len(candidates))

	valid = make([]string, 0, len(candidates))
	errs = make(map[string]error)

	type mirrorProbeResult struct {
		valid     bool
		validator types.HTTPValidator
		err       error
	}

	results := make([]mirrorProbeResult, len(candidates))
	var wg sync.WaitGroup

	for i, url := range candidates {
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()

			// Mirror checks stay short so a dead backup does not delay the primary
			// download from starting with the best candidates we can confirm quickly.
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			result, err := ProbePinned(probeCtx, target, "", nil, runCfg, pins[target].IfRange)

			outcome := mirrorProbeResult{}
			if err != nil {
				outcome.err = err
			} else {
				outcome.validator = result.Validator
				outcome.valid = result.SupportsRange
				if !result.SupportsRange {
					outcome.err = fmt.Errorf("does not support ranges")
				}
			}
			results[idx] = outcome
		}(i, url)
	}

	wg.Wait()

	for i, target := range candidates {
		if results[i].valid {
			validators.Pin(target, results[i].validator)
			valid = append(valid, target)
			continue
		}
		if results[i].err != nil {
			errs[target] = results[i].err
		}
	}

	utils.Debug("Mirror probing complete: %d valid, %d failed", len(valid), len(errs))
	return valid, validators, errs
}

func orderedUniqueMirrors(mirrors []string) []string {
	seen := make(map[string]struct{}, len(mirrors))
	ordered := make([]string, 0, len(mirrors))
	for _, mirror := range mirrors {
		if _, ok := seen[mirror]; ok {
			continue
		}
		seen[mirror] = struct{}{}
		ordered = append(ordered, mirror)
	}
	return ordered
}
