package tui

import "time"

// detailsPaneRenderKey holds everything renderFocusedDetails draws. Add a field
// here when the details pane starts showing new download state.
type detailsPaneRenderKey struct {
	width                                                int
	id, url, filename, destination                       string
	total, downloaded, rateLimit                         int64
	speed                                                float64
	connections                                          int
	elapsed, lastETA                                     time.Duration
	phase, hookError, errText                            string
	rateLimitSet, done, paused, pausing                  bool
	resuming, rateLimited, processing, processed, failed bool
	mirrors, activeMirrors, failedMirrors                int
}

func (m *RootModel) renderDetailsContentCached(d *DownloadModel, width int) string {
	if m.detailsPaneCache == nil {
		m.detailsPaneCache = &renderCache[detailsPaneRenderKey]{}
	}
	key := newDetailsPaneRenderKey(d, width)
	if render, ok := m.detailsPaneCache.Get(key); ok {
		return render
	}
	return m.detailsPaneCache.Set(key, renderFocusedDetails(d, width, m.spinner.View()))
}

func newDetailsPaneRenderKey(d *DownloadModel, width int) detailsPaneRenderKey {
	key := detailsPaneRenderKey{
		width: width, id: d.ID, url: d.URL, filename: d.Filename, destination: d.Destination,
		total: d.Total, downloaded: d.Downloaded, rateLimit: d.RateLimit, speed: d.Speed,
		connections: d.Connections, elapsed: d.Elapsed, lastETA: d.lastETA,
		phase: d.phase, hookError: d.hookError,
		rateLimitSet: d.RateLimitSet, done: d.done, paused: d.paused, pausing: d.pausing,
		resuming: d.resuming, rateLimited: d.rateLimited,
		processing: d.processing, processed: d.processed, failed: d.err != nil,
	}
	// Before the engine reports elapsed time the pane counts up from StartTime.
	if !d.done && d.Elapsed <= 0 && !d.StartTime.IsZero() {
		key.elapsed = time.Since(d.StartTime).Truncate(time.Second)
	}
	if d.err != nil {
		key.errText = d.err.Error()
	}
	if d.state != nil {
		for _, mirror := range d.state.GetMirrors() {
			key.mirrors++
			if mirror.Active {
				key.activeMirrors++
			}
			if mirror.Error {
				key.failedMirrors++
			}
		}
	}
	return key
}
