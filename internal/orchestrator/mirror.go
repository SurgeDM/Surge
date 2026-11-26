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

// AddMirror attaches a range-capable source to a stopped download.
func (mgr *LifecycleManager) AddMirror(ctx context.Context, id, source string, headers map[string]string, merge bool) error {
	u, err := url.Parse(source)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("enter a valid HTTP or HTTPS mirror URL")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pr, err := probe.ProbeServerWithProxy(ctx, source, "", headers, mgr.GetSettings().ToRuntimeConfig())
	if err != nil {
		return errors.New("could not reach the mirror with the supplied link and headers")
	}
	if !pr.SupportsRange || pr.FileSize <= 0 {
		return errors.New("mirror must support byte ranges and report its size")
	}

	mgr.sourceMu.Lock()
	defer mgr.sourceMu.Unlock()
	if mgr.pool != nil {
		if st := mgr.pool.GetStatus(id); st != nil && st.Status != "paused" && st.Status != "error" {
			return fmt.Errorf("pause the download before adding a mirror")
		}
	}
	return store.AttachMirror(id, source, pr.FileSize, headers, merge)
}
