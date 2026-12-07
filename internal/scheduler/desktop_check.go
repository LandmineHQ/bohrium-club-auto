package scheduler

import (
	"context"
	"log"
	"time"
)

// desktopCheckProbeTimeout bounds one background update probe. The probe is a
// read-only manifest fetch, so a short budget is enough and a hung upstream must
// not hold the goroutine.
const desktopCheckProbeTimeout = 20 * time.Second

// maybeCheckDesktopUpdate runs the read-only upstream desktop version probe at
// most once per desktopUpdateCheckInterval.
//
// It is called only from tick(), so constructing a Scheduler performs no network
// I/O. The first tick seeds the interval from the persisted status, which keeps a
// restart from probing immediately after a manual check.
func (s *Scheduler) maybeCheckDesktopUpdate(nowUTC time.Time) {
	if s == nil || s.mgr == nil {
		return
	}

	s.maintMu.Lock()
	if s.lastDesktopCheckAt.IsZero() {
		if cached := s.mgr.GetCachedDesktopUpdateStatus(); cached != nil && !cached.CheckedAt.IsZero() {
			s.lastDesktopCheckAt = cached.CheckedAt
		}
	}
	due := s.lastDesktopCheckAt.IsZero() || nowUTC.Sub(s.lastDesktopCheckAt) >= desktopUpdateCheckInterval
	if due {
		s.lastDesktopCheckAt = nowUTC
	}
	s.maintMu.Unlock()
	if !due {
		return
	}

	go func() {
		ctx, cancel := s.jobContext()
		defer cancel()
		ctx, cancelTimeout := context.WithTimeout(ctx, desktopCheckProbeTimeout)
		defer cancelTimeout()

		status, err := s.mgr.CheckDesktopUpdate(ctx)
		if err != nil {
			log.Printf("[scheduler] desktop update probe failed: %v", err)
			return
		}
		if status == nil {
			return
		}
		if status.ActiveDeprecated {
			log.Printf("[scheduler] active desktop profile %s is no longer supported upstream (minimum %s); verify and select a newer profile",
				status.ActiveVersion, status.MinimumSupportedVersion)
		}
		if status.UpdateAvailable {
			log.Printf("[scheduler] upstream desktop client %s is newer than the verified default %s; it stays unselectable until a local profile is verified",
				status.LatestVersion, status.DefaultVerifiedVersion)
		}
	}()
}
