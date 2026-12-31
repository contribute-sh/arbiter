package jury

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

const (
	MinCriterionMedian        = 2.0
	MinOverallAverage         = 2.5
	MinTestsAnchorDiffCovPct  = 90.0
	MaxTestsAnchorCritMutants = 0
	DefaultMinBallots         = 3
	DefaultMinFamilies        = 2
)

// Ballot is a single reviewer's structured evaluation ballot for Median-of-3 jury scoring.
type Ballot struct {
	ReviewerID               int64              `json:"reviewer_id,omitempty"`
	OwnerID                  int64              `json:"owner_id,omitempty"`
	Login                    string             `json:"login,omitempty"`
	ModelFamily              string             `json:"model_family"`
	HeadSHA                  string             `json:"head_sha,omitempty"`
	Rationale                string             `json:"rationale"`
	Scores                   map[string]float64 `json:"scores"`
	DiffCoveragePct          *float64           `json:"diff_coverage_pct,omitempty"`
	CriticalSurvivingMutants *int               `json:"critical_surviving_mutants,omitempty"`
	FreshCaseID              string             `json:"fresh_case_id,omitempty"`
	FreshCasePath            string             `json:"fresh_case_path,omitempty"`
	FreshCasePassed          *bool              `json:"fresh_case_passed,omitempty"`
	FreshCaseStatus          string             `json:"fresh_case_status,omitempty"`
	Vote                     string             `json:"vote,omitempty"` // "confirm" | "object"
}

// EffectiveReviewerID returns ReviewerID or legacy OwnerID fallback.
func (b Ballot) EffectiveReviewerID() int64 {
	if b.ReviewerID > 0 {
		return b.ReviewerID
	}
	return b.OwnerID
}

// EvalOptions controls Median-of-3 jury evaluation constraints.
type EvalOptions struct {
	MinBallots        int  // Default 3
	MinFamilies       int  // Default 2
	RequireFreshCases bool // Default true
}

// Verdict is the deterministic JSON output of `arbiter evaluate-jury`.
type Verdict struct {
	Passed              bool               `json:"passed"`
	BallotCount         int                `json:"ballot_count"`
	MinBallots          int                `json:"min_ballots"`
	DistinctFamilies    []string           `json:"distinct_families"`
	DistinctFamilyCount int                `json:"distinct_family_count"`
	MultiFamilyPassed   bool               `json:"multi_family_passed"`
	FreshCasesPassed    bool               `json:"fresh_cases_passed"`
	TestsAnchorPassed   bool               `json:"tests_anchor_passed"`
	CriterionMedians    map[string]float64 `json:"criterion_medians"`
	OverallAverage      float64            `json:"overall_average"`
	FailingCriteria     []string           `json:"failing_criteria"`
	Reasons             []string           `json:"reasons"`
}

// ParseBallotsFile accepts either a JSON array `[Ballot,...]` or a wrapper object
// `{"ballots": [...], "min_families": 2, "min_ballots": 3}`.
func ParseBallotsJSON(raw []byte) ([]Ballot, int, int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, 0, 0, fmt.Errorf("empty ballots JSON")
	}
	if strings.HasPrefix(trimmed, "[") {
		var ballots []Ballot
		if err := json.Unmarshal([]byte(trimmed), &ballots); err != nil {
			return nil, 0, 0, fmt.Errorf("parse ballots array: %w", err)
		}
		return ballots, 0, 0, nil
	}
	var wrapper struct {
		Ballots     []Ballot `json:"ballots"`
		MinBallots  int      `json:"min_ballots,omitempty"`
		MinFamilies int      `json:"min_families,omitempty"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapper); err != nil {
		return nil, 0, 0, fmt.Errorf("parse ballots object: %w", err)
	}
	return wrapper.Ballots, wrapper.MinBallots, wrapper.MinFamilies, nil
}

func computeMedian(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

// EvaluateBallots evaluates a jury panel using Median-of-3 scoring:
// - >= MinBallots unique jurors (default 3)
// - >= MinFamilies distinct model families (default 2, G2)
// - Non-empty rationale on every ballot
// - Fresh cases pass on every ballot (when RequireFreshCases is true)
// - Tests=2 coverage rubric anchor enforced when coverage/mutant metrics are provided
// - Every criterion's median >= 2.0 AND overall average of criterion medians >= 2.5
func EvaluateBallots(ballots []Ballot, opts EvalOptions) Verdict {
	minBallots := opts.MinBallots
	if minBallots <= 0 {
		minBallots = DefaultMinBallots
	}
	minFamilies := opts.MinFamilies
	if minFamilies <= 0 {
		minFamilies = DefaultMinFamilies
	}

	v := Verdict{
		Passed:            true,
		BallotCount:       len(ballots),
		MinBallots:        minBallots,
		DistinctFamilies:  []string{},
		MultiFamilyPassed: true,
		FreshCasesPassed:  true,
		TestsAnchorPassed: true,
		CriterionMedians:  map[string]float64{},
		FailingCriteria:   []string{},
		Reasons:           []string{},
	}

	fail := func(reason string) {
		v.Passed = false
		v.Reasons = append(v.Reasons, reason)
	}

	if len(ballots) < minBallots {
		fail(fmt.Sprintf("insufficient ballots: got %d, require >= %d", len(ballots), minBallots))
	}

	seenReviewers := make(map[int64]bool)
	seenLogins := make(map[string]bool)
	families := make(map[string]struct{})
	criteriaSet := make(map[string]struct{})
	effectiveScores := make([]map[string]float64, len(ballots))

	for i, b := range ballots {
		rid := b.EffectiveReviewerID()
		if rid > 0 {
			if seenReviewers[rid] {
				fail(fmt.Sprintf("duplicate ballot from reviewer_id %d", rid))
			}
			seenReviewers[rid] = true
		} else if b.Login != "" {
			lowLogin := strings.ToLower(strings.TrimSpace(b.Login))
			if seenLogins[lowLogin] {
				fail(fmt.Sprintf("duplicate ballot from login %q", b.Login))
			}
			seenLogins[lowLogin] = true
		}

		fam := strings.ToLower(strings.TrimSpace(b.ModelFamily))
		if fam == "" {
			fail(fmt.Sprintf("ballot[%d] missing model_family", i))
		} else {
			families[fam] = struct{}{}
		}

		if strings.TrimSpace(b.Rationale) == "" {
			fail(fmt.Sprintf("ballot[%d] missing non-empty rationale", i))
		}

		// Fresh case verification: if any fresh case fails (or is missing when required), verdict fails.
		if b.FreshCasePassed != nil {
			if !*b.FreshCasePassed {
				v.FreshCasesPassed = false
				fail(fmt.Sprintf("ballot[%d] fresh case %q failed", i, b.FreshCaseID))
			}
		} else if b.FreshCaseStatus != "" {
			if strings.ToLower(strings.TrimSpace(b.FreshCaseStatus)) != "pass" {
				v.FreshCasesPassed = false
				fail(fmt.Sprintf("ballot[%d] fresh case %q status=%q (expected pass)", i, b.FreshCaseID, b.FreshCaseStatus))
			}
		} else if opts.RequireFreshCases {
			v.FreshCasesPassed = false
			fail(fmt.Sprintf("ballot[%d] missing fresh_case_passed verification", i))
		}

		if len(b.Scores) == 0 {
			fail(fmt.Sprintf("ballot[%d] missing criterion scores", i))
			continue
		}

		normScores := make(map[string]float64, len(b.Scores))
		for rawK, val := range b.Scores {
			k := strings.ToLower(strings.TrimSpace(rawK))
			if val < 0 || val > 4 {
				fail(fmt.Sprintf("ballot[%d] criterion %q score %.2f outside valid [0, 4] range", i, k, val))
			}
			normScores[k] = val
			criteriaSet[k] = struct{}{}
		}

		// Enforce Tests=2 coverage & mutation rubric anchor when metrics are supplied.
		anchorViolated := false
		if b.DiffCoveragePct != nil && *b.DiffCoveragePct < MinTestsAnchorDiffCovPct {
			anchorViolated = true
			v.TestsAnchorPassed = false
			fail(fmt.Sprintf("ballot[%d] diff_coverage_pct %.1f%% < 90%% Tests=2 anchor", i, *b.DiffCoveragePct))
		}
		if b.CriticalSurvivingMutants != nil && *b.CriticalSurvivingMutants > MaxTestsAnchorCritMutants {
			anchorViolated = true
			v.TestsAnchorPassed = false
			fail(fmt.Sprintf("ballot[%d] critical_surviving_mutants=%d > 0 Tests=2 anchor", i, *b.CriticalSurvivingMutants))
		}
		if anchorViolated {
			if ts, hasTests := normScores["tests"]; hasTests && ts >= 2.0 {
				normScores["tests"] = 1.0
			}
		}

		effectiveScores[i] = normScores
	}

	famList := make([]string, 0, len(families))
	for f := range families {
		famList = append(famList, f)
	}
	sort.Strings(famList)
	v.DistinctFamilies = famList
	v.DistinctFamilyCount = len(famList)
	if len(famList) < minFamilies {
		v.MultiFamilyPassed = false
		fail(fmt.Sprintf("multi-family check failed: got %d distinct family(ies) %v, require >= %d", len(famList), famList, minFamilies))
	}

	criteria := make([]string, 0, len(criteriaSet))
	for c := range criteriaSet {
		criteria = append(criteria, c)
	}
	sort.Strings(criteria)

	if len(criteria) == 0 {
		fail("no rubric criteria scored across ballots")
		return v
	}

	sumMedians := 0.0
	for _, crit := range criteria {
		vals := make([]float64, 0, len(ballots))
		for _, sc := range effectiveScores {
			if val, ok := sc[crit]; ok {
				vals = append(vals, val)
			}
		}
		if len(vals) < len(ballots) {
			fail(fmt.Sprintf("criterion %q missing from one or more ballots (%d/%d)", crit, len(vals), len(ballots)))
		}
		med := math.Round(computeMedian(vals)*10000) / 10000
		v.CriterionMedians[crit] = med
		sumMedians += med
		if med < MinCriterionMedian {
			v.FailingCriteria = append(v.FailingCriteria, crit)
			fail(fmt.Sprintf("criterion %q median %.2f < %.1f", crit, med, MinCriterionMedian))
		}
	}

	avg := sumMedians / float64(len(criteria))
	v.OverallAverage = math.Round(avg*10000) / 10000
	if avg < MinOverallAverage-1e-9 {
		fail(fmt.Sprintf("overall median average %.4f < %.1f", v.OverallAverage, MinOverallAverage))
	}

	return v
}
