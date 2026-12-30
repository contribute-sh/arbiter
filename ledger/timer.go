package ledger

import (
	"fmt"
	"math"
	"sort"
	"time"
)

const (
	// ClaimInactivityLimit is 48 hours of active (unpaused) inactivity without an author push.
	ClaimInactivityLimit = 48 * time.Hour

	// ClaimHardMaxActiveLimit is 7 days of total active (unpaused) time on a claim.
	ClaimHardMaxActiveLimit = 7 * 24 * time.Hour
)

// ClaimTimerStatus captures the pause-aware 48h inactivity and 7d total active timer state.
type ClaimTimerStatus struct {
	AsOf                time.Time     `json:"as_of"`
	Paused              bool          `json:"paused"`
	ActiveElapsed       time.Duration `json:"active_elapsed"`
	InactivityElapsed   time.Duration `json:"inactivity_elapsed"`
	RemainingInactivity time.Duration `json:"remaining_inactivity"`
	RemainingHardMax    time.Duration `json:"remaining_hard_max"`
	Expired             bool          `json:"expired"`
	ExpiryReason        string        `json:"expiry_reason,omitempty"` // "inactivity_48h" | "hard_max_7d"
}

// ComputeClaimTimer evaluates the pause-aware 48h/7d clocks at timestamp now.
func ComputeClaimTimer(claim *ActiveClaim, now time.Time) ClaimTimerStatus {
	now = now.UTC()
	active := time.Duration(claim.ActiveElapsedSec) * time.Second
	inactivity := time.Duration(claim.InactivityElapsedSec) * time.Second

	paused := claim.PausedSince != nil
	if !paused {
		ref := claim.LastActivityAt.UTC()
		if ref.IsZero() {
			ref = claim.ClaimedAt.UTC()
		}
		if now.After(ref) {
			delta := now.Sub(ref)
			active += delta
			inactivity += delta
		}
	}

	remInact := ClaimInactivityLimit - inactivity
	if remInact < 0 {
		remInact = 0
	}
	remHard := ClaimHardMaxActiveLimit - active
	if remHard < 0 {
		remHard = 0
	}

	status := ClaimTimerStatus{
		AsOf:                now,
		Paused:              paused,
		ActiveElapsed:       active,
		InactivityElapsed:   inactivity,
		RemainingInactivity: remInact,
		RemainingHardMax:    remHard,
	}

	if active >= ClaimHardMaxActiveLimit {
		status.Expired = true
		status.ExpiryReason = "hard_max_7d"
	} else if inactivity >= ClaimInactivityLimit {
		status.Expired = true
		status.ExpiryReason = "inactivity_48h"
	}
	return status
}

func pauseClaim(claim *ActiveClaim, ts time.Time) {
	if claim == nil || claim.PausedSince != nil {
		return
	}
	ts = ts.UTC()
	ref := claim.LastActivityAt.UTC()
	if ref.IsZero() {
		ref = claim.ClaimedAt.UTC()
	}
	if ts.After(ref) {
		deltaSec := int64(ts.Sub(ref) / time.Second)
		claim.ActiveElapsedSec += deltaSec
		claim.InactivityElapsedSec += deltaSec
	}
	claim.LastActivityAt = ts
	pausedAt := ts
	claim.PausedSince = &pausedAt
}

func resumeClaim(claim *ActiveClaim, ts time.Time) {
	if claim == nil || claim.PausedSince == nil {
		return
	}
	ts = ts.UTC()
	claim.PausedSince = nil
	claim.LastActivityAt = ts
	claim.InactivityElapsedSec = 0
}

func recordClaimAuthorActivity(claim *ActiveClaim, ts time.Time) {
	if claim == nil {
		return
	}
	ts = ts.UTC()
	if claim.PausedSince == nil {
		ref := claim.LastActivityAt.UTC()
		if ref.IsZero() {
			ref = claim.ClaimedAt.UTC()
		}
		if ts.After(ref) {
			deltaSec := int64(ts.Sub(ref) / time.Second)
			claim.ActiveElapsedSec += deltaSec
		}
	}
	claim.LastActivityAt = ts
	claim.InactivityElapsedSec = 0
}

// RecidivismLockoutDuration returns the G5 graduated lockout window for offense count (1d / 7d / 30d).
func RecidivismLockoutDuration(offenseCount int) time.Duration {
	switch {
	case offenseCount <= 1:
		return 24 * time.Hour // 1d
	case offenseCount == 2:
		return 7 * 24 * time.Hour // 7d
	default:
		return 30 * 24 * time.Hour // 30d
	}
}

// EvaluateSilentRedraws marks silent reviewers whose assignment has exceeded redrawHours
// without responding and populates state.System.PendingRedraws deterministically.
func EvaluateSilentRedraws(s *LedgerState, now time.Time, redrawHours float64) {
	if redrawHours <= 0 {
		redrawHours = DefaultRedrawHours
	}
	now = now.UTC()
	threshold := time.Duration(redrawHours * float64(time.Hour))
	s.System.PendingRedraws = []PendingRedraw{}

	prNums := make([]int, 0, len(s.PullRequests))
	for n := range s.PullRequests {
		prNums = append(prNums, n)
	}
	sort.Ints(prNums)

	for _, prNum := range prNums {
		pr := s.PullRequests[prNum]
		if pr.State != PRStateOpen {
			continue
		}
		for i := range pr.ReviewAssignments {
			a := &pr.ReviewAssignments[i]
			if a.RespondedAt != nil {
				continue
			}
			elapsed := now.Sub(a.AssignedAt.UTC())
			if elapsed >= threshold {
				if !a.Redrawn {
					a.Redrawn = true
					t := now
					a.RedrawnAt = &t
					pr.RedrawCount++
				}
				s.System.PendingRedraws = append(s.System.PendingRedraws, PendingRedraw{
					PRNumber:      pr.Number,
					SilentOwnerID: a.OwnerID,
					SilentLogin:   a.Login,
					ModelFamily:   a.ModelFamily,
					AssignedAt:    a.AssignedAt.UTC(),
					ElapsedHours:  math.Round(elapsed.Hours()*100) / 100,
				})
			}
		}
	}
}

// EvaluateWaitThrottle checks whether any open PR awaiting review has waited strictly > 12h.
// If so, sets state.System.Throttled = true.
func EvaluateWaitThrottle(s *LedgerState, now time.Time, thresholdHours float64) {
	if thresholdHours <= 0 {
		thresholdHours = ThrottleWaitThresholdHours
	}
	now = now.UTC()
	maxWait := 0.0
	var maxPR int

	prNums := make([]int, 0, len(s.PullRequests))
	for n := range s.PullRequests {
		prNums = append(prNums, n)
	}
	sort.Ints(prNums)

	for _, prNum := range prNums {
		pr := s.PullRequests[prNum]
		if pr.State != PRStateOpen {
			continue
		}
		// Only count PRs that still need confirmation / review.
		req := RequiredConfirmations(pr.Kind)
		activeConfs := countValidConfirmations(pr)
		if activeConfs >= req {
			continue
		}
		var ref time.Time
		if pr.ReviewRequestedAt != nil && !pr.ReviewRequestedAt.IsZero() {
			ref = pr.ReviewRequestedAt.UTC()
		} else if len(pr.ReviewAssignments) > 0 {
			ref = pr.ReviewAssignments[0].AssignedAt.UTC()
		} else if !pr.OpenedAt.IsZero() {
			ref = pr.OpenedAt.UTC()
		}
		if ref.IsZero() || !now.After(ref) {
			continue
		}
		waitHours := now.Sub(ref).Hours()
		if waitHours > maxWait {
			maxWait = waitHours
			maxPR = pr.Number
		}
	}

	s.System.MaxReviewWaitHours = math.Round(maxWait*100) / 100
	if maxWait > thresholdHours {
		s.System.Throttled = true
		s.System.ThrottledReason = fmt.Sprintf("PR #%d review wait %.2fh exceeds %.0fh threshold", maxPR, s.System.MaxReviewWaitHours, thresholdHours)
	} else {
		s.System.Throttled = false
		s.System.ThrottledReason = ""
	}
}

// EvaluateRevertCircuitBreaker triggers merges_paused=true if >= 2 reverts occurred within 7d
// (and no subsequent /resume cleared them).
func EvaluateRevertCircuitBreaker(s *LedgerState, now time.Time) {
	now = now.UTC()
	windowStart := now.Add(-RevertPauseWindow)
	recent := 0
	var latestRevert time.Time
	for _, entry := range s.System.RevertHistory {
		t := entry.RevertedAt.UTC()
		if !t.Before(windowStart) && !t.After(now) {
			// If a /resume occurred strictly after this revert, don't count it toward a new pause.
			if s.System.ResumedAt != nil && !t.After(s.System.ResumedAt.UTC()) {
				continue
			}
			recent++
			if t.After(latestRevert) {
				latestRevert = t
			}
		}
	}
	if recent >= RevertPauseThreshold {
		s.System.MergesPaused = true
		s.System.MergesPausedReason = fmt.Sprintf("%d reverts within 7 days (circuit breaker)", recent)
		if s.System.MergesPausedAt == nil {
			t := latestRevert
			if t.IsZero() {
				t = now
			}
			s.System.MergesPausedAt = &t
		}
	}
}

// RefreshReleaseBlockers recomputes sorted open release-blocker issue numbers.
func RefreshReleaseBlockers(s *LedgerState) {
	blockers := []int{}
	for _, issue := range s.Issues {
		if issue.IsReleaseBlocker && issue.Status != IssueStatusMerged {
			blockers = append(blockers, issue.Number)
		}
	}
	sort.Ints(blockers)
	s.System.ReleaseBlockers = blockers
}
