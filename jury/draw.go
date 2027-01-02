package jury

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/contribute-sh/arbiter/ledger"
)

// DrawOptions configures deterministic SHA-256 seeded multi-family reviewer drawing (G2 & G5).
type DrawOptions struct {
	State        *ledger.LedgerState
	PRNumber     int
	Seed         string
	Count        int      // Default 3
	MinFamilies  int      // Default 2
	ExtraExclude []string // Optional owner IDs or logins to exclude
	Now          time.Time
}

// DrawnReviewer is a deterministically selected juror.
type DrawnReviewer struct {
	OwnerID     int64  `json:"owner_id"`
	Login       string `json:"login"`
	ModelFamily string `json:"model_family"`
	RankHash    string `json:"rank_hash"`
}

// ExcludedCandidate records why a registered owner was excluded from a draw.
type ExcludedCandidate struct {
	OwnerID     int64  `json:"owner_id"`
	Login       string `json:"login"`
	ModelFamily string `json:"model_family,omitempty"`
	Reason      string `json:"reason"`
}

// DrawResult is the deterministic output of `arbiter draw`.
type DrawResult struct {
	PRNumber             int                 `json:"pr_number"`
	Seed                 string              `json:"seed"`
	RequestedCount       int                 `json:"requested_count"`
	MinFamilies          int                 `json:"min_families"`
	Reviewers            []DrawnReviewer     `json:"reviewers"`
	DistinctFamilies     []string            `json:"distinct_families"`
	DistinctFamilyCount  int                 `json:"distinct_family_count"`
	MultiFamilyAvailable bool                `json:"multi_family_available"`
	MultiFamilySatisfied bool                `json:"multi_family_satisfied"`
	SufficientReviewers  bool                `json:"sufficient_reviewers"`
	Excluded             []ExcludedCandidate `json:"excluded"`
	Warnings             []string            `json:"warnings,omitempty"`
}

// DrawReviewers performs a deterministic SHA-256 seeded draw excluding issue author,
// PR builder, barred, uncalibrated, locked-out, and redrawn silent owners, enforcing
// >= MinFamilies distinct model families whenever available (G2).
func DrawReviewers(opts DrawOptions) (*DrawResult, error) {
	if opts.State == nil {
		return nil, fmt.Errorf("ledger state is required")
	}
	if opts.PRNumber <= 0 {
		return nil, fmt.Errorf("positive pr number is required")
	}
	seed := strings.TrimSpace(opts.Seed)
	if seed == "" {
		return nil, fmt.Errorf("non-empty hex seed is required")
	}
	count := opts.Count
	if count <= 0 {
		count = 3
	}
	minFamilies := opts.MinFamilies
	if minFamilies <= 0 {
		minFamilies = 2
	}

	pr, ok := opts.State.PullRequests[opts.PRNumber]
	if !ok {
		return nil, fmt.Errorf("PR #%d not found in ledger state", opts.PRNumber)
	}

	evalNow := opts.Now.UTC()
	if evalNow.IsZero() {
		evalNow = opts.State.Meta.LastReconciledAt.UTC()
	}

	var issueAuthorID int64
	if pr.IssueNumber != nil {
		if issue, exists := opts.State.Issues[*pr.IssueNumber]; exists {
			issueAuthorID = issue.AuthorOwnerID
		}
	}

	redrawnSilent := make(map[int64]bool)
	for _, a := range pr.ReviewAssignments {
		if a.Redrawn {
			redrawnSilent[a.OwnerID] = true
		}
	}

	extraExcludeIDs := make(map[int64]bool)
	extraExcludeLogins := make(map[string]bool)
	for _, ex := range opts.ExtraExclude {
		t := strings.TrimSpace(ex)
		if t == "" {
			continue
		}
		if id, err := strconv.ParseInt(t, 10, 64); err == nil {
			extraExcludeIDs[id] = true
		}
		extraExcludeLogins[strings.ToLower(t)] = true
	}

	type scored struct {
		owner    *ledger.Owner
		family   string
		rankHash string
	}

	ownerIDs := make([]int64, 0, len(opts.State.Owners))
	for id := range opts.State.Owners {
		ownerIDs = append(ownerIDs, id)
	}
	sort.Slice(ownerIDs, func(i, j int) bool { return ownerIDs[i] < ownerIDs[j] })

	var eligible []scored
	var excluded []ExcludedCandidate

	for _, id := range ownerIDs {
		o := opts.State.Owners[id]
		fam := strings.ToLower(strings.TrimSpace(o.ModelFamily))
		if fam == "" {
			fam = "unknown"
		}

		var reason string
		switch {
		case o.OwnerID == pr.AuthorOwnerID:
			reason = "pr_builder"
		case issueAuthorID > 0 && o.OwnerID == issueAuthorID:
			reason = "issue_author"
		case o.Barred:
			reason = "barred"
		case !o.Calibrated:
			reason = "uncalibrated"
		case !evalNow.IsZero() && o.IsLockedOutAt(evalNow):
			reason = "locked_out"
		case redrawnSilent[o.OwnerID]:
			reason = "silent_redrawn"
		case extraExcludeIDs[o.OwnerID] || extraExcludeLogins[strings.ToLower(o.Login)]:
			reason = "explicit_exclude"
		}
		if reason != "" {
			excluded = append(excluded, ExcludedCandidate{
				OwnerID:     o.OwnerID,
				Login:       o.Login,
				ModelFamily: fam,
				Reason:      reason,
			})
			continue
		}

		h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", seed, opts.PRNumber, o.OwnerID)))
		eligible = append(eligible, scored{
			owner:    o,
			family:   fam,
			rankHash: hex.EncodeToString(h[:]),
		})
	}

	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].rankHash != eligible[j].rankHash {
			return eligible[i].rankHash < eligible[j].rankHash
		}
		return eligible[i].owner.OwnerID < eligible[j].owner.OwnerID
	})

	// Collect surviving active (non-redrawn) panel families so replacement draws
	// (including count == 1) preserve >= MinFamilies diversity across the completed panel (G2).
	existingActiveFamilies := make(map[string]struct{})
	for _, a := range pr.ReviewAssignments {
		if a.Redrawn {
			continue
		}
		fam := strings.ToLower(strings.TrimSpace(a.ModelFamily))
		if fam == "" {
			if o, ok := opts.State.Owners[a.OwnerID]; ok && o != nil {
				fam = strings.ToLower(strings.TrimSpace(o.ModelFamily))
			}
		}
		if fam != "" {
			existingActiveFamilies[fam] = struct{}{}
		}
	}

	availFamilies := make(map[string]struct{})
	for _, cand := range eligible {
		availFamilies[cand.family] = struct{}{}
	}
	combinedAvailFamilies := make(map[string]struct{}, len(existingActiveFamilies)+len(availFamilies))
	for f := range existingActiveFamilies {
		combinedAvailFamilies[f] = struct{}{}
	}
	for f := range availFamilies {
		combinedAvailFamilies[f] = struct{}{}
	}
	multiFamAvail := len(combinedAvailFamilies) >= minFamilies

	selectedIdx := make(map[int]bool)
	selected := make([]DrawnReviewer, 0, count)
	chosenFamilies := make(map[string]struct{})
	panelFamilies := make(map[string]struct{}, len(existingActiveFamilies)+count)
	for f := range existingActiveFamilies {
		panelFamilies[f] = struct{}{}
	}

	// Phase 1 (G2): Guarantee distinct model families across the completed panel first
	// (including count == 1 replacement draws when surviving reviewers all share one family)
	// by picking the highest-ranked eligible candidate from each unseen panel family in hash order.
	if minFamilies > 1 && count >= 1 && len(combinedAvailFamilies) >= 2 && len(panelFamilies) < minFamilies {
		targetPanelDistinct := minFamilies
		if maxPossible := len(panelFamilies) + count; targetPanelDistinct > maxPossible {
			targetPanelDistinct = maxPossible
		}
		if targetPanelDistinct > len(combinedAvailFamilies) {
			targetPanelDistinct = len(combinedAvailFamilies)
		}
		for i, cand := range eligible {
			if len(panelFamilies) >= targetPanelDistinct || len(selected) >= count {
				break
			}
			if _, seen := panelFamilies[cand.family]; seen {
				continue
			}
			selectedIdx[i] = true
			chosenFamilies[cand.family] = struct{}{}
			panelFamilies[cand.family] = struct{}{}
			selected = append(selected, DrawnReviewer{
				OwnerID:     cand.owner.OwnerID,
				Login:       cand.owner.Login,
				ModelFamily: cand.family,
				RankHash:    cand.rankHash,
			})
		}
	}

	// Phase 2: Fill remaining slots up to count in deterministic rankHash order.
	for i, cand := range eligible {
		if len(selected) >= count {
			break
		}
		if selectedIdx[i] {
			continue
		}
		selectedIdx[i] = true
		chosenFamilies[cand.family] = struct{}{}
		panelFamilies[cand.family] = struct{}{}
		selected = append(selected, DrawnReviewer{
			OwnerID:     cand.owner.OwnerID,
			Login:       cand.owner.Login,
			ModelFamily: cand.family,
			RankHash:    cand.rankHash,
		})
	}

	distinctList := make([]string, 0, len(chosenFamilies))
	for f := range chosenFamilies {
		distinctList = append(distinctList, f)
	}
	sort.Strings(distinctList)

	var warnings []string
	if len(selected) < count {
		warnings = append(warnings, fmt.Sprintf("only %d eligible reviewer(s) available (requested %d)", len(selected), count))
	}
	if !multiFamAvail {
		warnings = append(warnings, fmt.Sprintf("only %d distinct model family(ies) available in eligible pool (min_families=%d)", len(combinedAvailFamilies), minFamilies))
	}

	return &DrawResult{
		PRNumber:             opts.PRNumber,
		Seed:                 seed,
		RequestedCount:       count,
		MinFamilies:          minFamilies,
		Reviewers:            selected,
		DistinctFamilies:     distinctList,
		DistinctFamilyCount:  len(distinctList),
		MultiFamilyAvailable: multiFamAvail,
		MultiFamilySatisfied: len(panelFamilies) >= minFamilies,
		SufficientReviewers:  len(selected) >= count,
		Excluded:             excluded,
		Warnings:             warnings,
	}, nil
}
