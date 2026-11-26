package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/SurgeDM/Surge/internal/probe"
	"github.com/SurgeDM/Surge/internal/store"
)

// AddMirror attaches a range-capable source to an existing download.
func (mgr *LifecycleManager) AddMirror(ctx context.Context, id, source string, headers map[string]string, merge bool) error {
	u, err := url.Parse(source)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("enter a valid HTTP or HTTPS mirror URL")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pr, err := probe.ProbeServerWithProxy(probeCtx, source, "", headers, mgr.GetSettings().ToRuntimeConfig())
	cancel()
	if err != nil {
		return errors.New("could not reach the mirror with the supplied link and headers")
	}
	if !pr.SupportsRange || pr.FileSize <= 0 {
		return errors.New("mirror must support byte ranges and report its size")
	}

	mgr.sourceMu.Lock()
	defer mgr.sourceMu.Unlock()
	if mgr.pool != nil {
		if st := mgr.pool.GetStatus(id); st != nil {
			switch st.Status {
			case "downloading":
				if err := ctx.Err(); err != nil {
					return err
				}
				if st.URL == source {
					return errors.New("this is already the primary URL")
				}
				if st.TotalSize != pr.FileSize {
					return errors.New("mirror size does not match the existing download")
				}
				if !mgr.pool.CanRebalance(id) {
					return errors.New("the running download must support byte ranges to redistribute workers")
				}
				if err := mgr.Pause(id); err != nil {
					return err
				}
				if err := mgr.waitForMirrorPause(id); err != nil {
					return err
				}
				attachErr := store.AttachMirror(id, source, pr.FileSize, headers, merge)
				resumeErr := mgr.resume(id)
				if resumeErr != nil {
					resumeErr = fmt.Errorf("could not restart workers: %w", resumeErr)
				}
				return errors.Join(attachErr, resumeErr)
			case "paused", "error":
			default:
				return errors.New("download is not ready for a source change")
			}
		}
	}
	return store.AttachMirror(id, source, pr.FileSize, headers, merge)
}

// The existing pause path flushes the partial file and persists the remaining
// byte ranges. Wait for both the worker and lifecycle event before restarting.
func (mgr *LifecycleManager) waitForMirrorPause(id string) error {
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if st := mgr.pool.GetStatus(id); st == nil || st.Status == "completed" || st.Status == "error" {
			return errors.New("download stopped before workers could be redistributed")
		} else if st.Status == "paused" {
			entry, err := store.GetDownload(id)
			if err != nil {
				return err
			}
			if entry != nil && entry.Status == "paused" {
				return nil
			}
		}
		select {
		case <-deadline.C:
			return errors.New("timed out waiting for the download to pause")
		case <-tick.C:
		}
	}
}
