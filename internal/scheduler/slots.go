package scheduler

import (
	"time"

	"github.com/SurgeDM/Surge/internal/progress"
)

const transferSampleInterval = 3 * time.Second

// SetSlowDownloadExemption configures the speed in decimal kilobits per second
// and the final percentage of a known-size transfer eligible to free its slot.
func (p *Scheduler) SetSlowDownloadExemption(kbps, finalPercent int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slowDownloadKbps = kbps
	p.slowDownloadPercent = finalPercent
}

func (p *Scheduler) setTransferSlotLocked(ad *activeDownload, counted bool) {
	if ad.countsTowardLimit == counted {
		return
	}
	ad.countsTowardLimit = counted
	if counted {
		p.occupiedSlots++
	} else {
		p.occupiedSlots--
		p.taskCond.Signal()
	}
}

func (p *Scheduler) armTransferSampleLocked() {
	if p.transferSampleTimer != nil || p.isShuttingDown {
		return
	}
	p.transferSampleTimer = time.AfterFunc(time.Second, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.transferSampleTimer = nil
		if !p.isShuttingDown && p.updateTransferSlotsLocked(time.Now()) {
			p.armTransferSampleLocked()
		}
	})
}

func (p *Scheduler) updateTransferSlotsLocked(now time.Time) (hasTransfers bool) {
	for _, ad := range p.downloads {
		state := progress.CfgProgress(&ad.config)
		if ad.transferFinished || !ad.running.Load() || state == nil || state.IsPausing() || state.IsPaused() {
			continue
		}
		hasTransfers = true
		total := state.Bytes.TotalSize.Load()
		verified := state.Bytes.VerifiedProgress.Load()
		if state.Verifying.Load() || (total > 0 && verified >= total) {
			p.setTransferSlotLocked(ad, false)
			continue
		}

		inFinalPercent := p.slowDownloadKbps > 0 && p.slowDownloadPercent > 0 && total > 0 &&
			float64(total-verified)*100 <= float64(total)*float64(p.slowDownloadPercent)
		if !inFinalPercent {
			p.setTransferSlotLocked(ad, true)
		}
		elapsed := now.Sub(ad.sampledAt)
		if elapsed < transferSampleInterval {
			continue
		}
		downloaded := state.Bytes.Downloaded.Load()
		delta := downloaded - ad.sampledBytes
		ad.sampledAt, ad.sampledBytes = now, downloaded
		if inFinalPercent {
			// A restart can reset the byte counter. Give it a fresh sample.
			speedKbps := float64(delta) * 8 / 1000 / elapsed.Seconds()
			p.setTransferSlotLocked(ad, delta < 0 || speedKbps >= float64(p.slowDownloadKbps))
		}
	}
	return hasTransfers
}
