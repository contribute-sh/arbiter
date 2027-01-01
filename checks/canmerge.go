package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/contribute-sh/arbiter/gitproof"
	"github.com/contribute-sh/arbiter/ledger"
)

const StatusContextArbiterReady = "arbiter/ready"

// GitHubCheckRun represents one entry in a GitHub REST `/commits/{sha}/check-runs` payload.
type GitHubCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadSHA    string `json:"head_sha,omitempty"`
}

// ChecksPayload is the flexible input accepted by `arbiter can-merge --checks <checks.json>`.
// Supports:
//   - GitHub check-runs (`head_sha`, `check_runs`, optional `required_checks`)
//   - EvaluationReport (`all_passed`, `skipped_count`, `checks`)
//   - Sealed runner output (`passed`, `summary`, `cases`)
//   - Revert delta baseline inputs (`main_manifest`, `current_main_baseline`,
//     `target_merge_baseline`, `target_pre_merge_baseline`, `pr_test_runs` or `cases`)
type ChecksPayload struct {
	HeadSHA        string           `json:"head_sha,omitempty"`
	CheckRuns      []GitHubCheckRun `json:"check_runs,omitempty"`
	RequiredChecks []string         `json:"required_checks,omitempty"`

	AllPassed    *bool         `json:"all_passed,omitempty"`
	Passed       *bool         `json:"passed,omitempty"`
	SkippedCount int           `json:"skipped_count,omitempty"`
	Checks       []CheckResult `json:"checks,omitempty"`

	Summary *struct {
		Total          int `json:"total"`
		Passed         int `json:"passed"`
		Failed         int `json:"failed"`
		Errors         int `json:"errors"`
		Skipped        int `json:"skipped"`
		StandardTotal  int `json:"standard_total"`
		StandardPassed int `json:"standard_passed"`
		FreshTotal     int `json:"fresh_total"`
		FreshPassed    int `json:"fresh_passed"`
	} `json:"summary,omitempty"`

	Cases                  map[string]string     `json:"cases,omitempty"`
	PRTestRuns             []TestExecutionRecord `json:"pr_test_runs,omitempty"`
	MainManifest           *Manifest             `json:"main_manifest,omitempty"`
	CurrentMainBaseline    *Baseline             `json:"current_main_baseline,omitempty"`
	TargetMergeBaseline    *Baseline             `json:"target_merge_baseline,omitempty"`
	TargetPreMergeBaseline *Baseline             `json:"target_pre_merge_baseline,omitempty"`
	TargetPRWasShape       bool                  `json:"target_pr_was_shape,omitempty"`
	TargetPRAddedCases     []string              `json:"target_pr_added_cases,omitempty"`
}

// FreshResultsPayload is the flexible input accepted by `arbiter can-merge --fresh-results <fresh.json>`.
type FreshResultsPayload struct {
	Passed  *bool             `json:"passed,omitempty"`
	Cases   map[string]string `json:"cases,omitempty"`
	Summary *struct {
		Total       int `json:"total"`
		Passed      int `json:"passed"`
		Failed      int `json:"failed"`
		Errors      int `json:"errors"`
		Skipped     int `json:"skipped"`
		FreshTotal  int `json:"fresh_total"`
		FreshPassed int `json:"fresh_passed"`
	} `json:"summary,omitempty"`
}

// CanMergeOptions bundles all trusted inputs for `arbiter can-merge`.
type CanMergeOptions struct {
	State           *ledger.LedgerState
	RepoDir         string
	PRNumber        int
	HeadSHA         string
	BaseSHA         string
	MainRef         string
	ChecksData      []byte
	FreshData       []byte
	AllowAutoRevert bool
}

// CanMergeReport is the deterministic output of `arbiter can-merge`.
type CanMergeReport struct {
	Ready                 bool                  `json:"ready"`
	StatusContext         string                `json:"status_context"`
	PRNumber              int                   `json:"pr_number"`
	PRKind                string                `json:"pr_kind,omitempty"`
	HeadSHA               string                `json:"head_sha"`
	BaseSHA               string                `json:"base_sha"`
	ValidConfirmations    int                   `json:"valid_confirmations"`
	RequiredConfirmations int                   `json:"required_confirmations"`
	CleanUpdateProof      *gitproof.ProofResult `json:"clean_update_proof,omitempty"`
	AllowedRevertFailures []string              `json:"allowed_revert_failures,omitempty"`
	AllowedRemovedCases   []string              `json:"allowed_removed_cases,omitempty"`
	FreshCasesVerified    bool                  `json:"fresh_cases_verified"`
	Codes                 []string              `json:"codes"`
	Reasons               []string              `json:"reasons"`
}

// EvaluateCanMerge evaluates ALL merge preconditions for `arbiter/ready`:
//   - System not stopped, and merges not paused (except revert PRs)
//   - PR exists and is open; issue body hash intact
//   - Zero open, disputed, or unfixed upheld objections
//   - 0-skip checks pass (with exact `(baselines[M] \ baselines[M^1]) ∩ current_main` revert delta for revert PRs)
//   - `git merge-tree --write-tree` verifies clean merge or linear rebase for confirmed SHAs (rejecting sneaky edits & conflicts)
//   - Confirmations quorum satisfied + fresh cases verified passing
func EvaluateCanMerge(ctx context.Context, opts CanMergeOptions) CanMergeReport {
	rep := CanMergeReport{
		Ready:         true,
		StatusContext: StatusContextArbiterReady,
		PRNumber:      opts.PRNumber,
		HeadSHA:       opts.HeadSHA,
		BaseSHA:       opts.BaseSHA,
		Codes:         []string{},
		Reasons:       []string{},
	}

	fail := func(code, msg string) {
		rep.Ready = false
		rep.Codes = append(rep.Codes, code)
		rep.Reasons = append(rep.Reasons, msg)
	}

	if opts.State == nil {
		fail("MISSING_STATE", "ledger state is required")
		return rep
	}

	// 1. System Stop Holder halt.
	if opts.State.System.Stopped {
		fail(ledger.RefusalSystemStopped, fmt.Sprintf("system halted by Stop Holder: %s", opts.State.System.StoppedReason))
	}

	// 2. PR existence & state.
	pr, ok := opts.State.PullRequests[opts.PRNumber]
	if !ok {
		fail(ledger.RefusalUnknownPR, fmt.Sprintf("PR #%d not found in ledger state", opts.PRNumber))
		return rep
	}
	rep.PRKind = ledger.NormalizePRKind(pr.Kind)
	if pr.State != ledger.PRStateOpen {
		fail(ledger.RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q (expected open)", pr.Number, pr.State))
	}

	// 3. 2-reverts-within-7d merge pause (allows revert PRs to heal red main).
	if opts.State.System.MergesPaused && !ledger.IsRevertKind(pr.Kind) {
		fail(ledger.RefusalMergesPaused, fmt.Sprintf("merges paused: %s", opts.State.System.MergesPausedReason))
	}

	headSHA := strings.TrimSpace(opts.HeadSHA)
	if headSHA == "" {
		headSHA = pr.HeadSHA
		rep.HeadSHA = headSHA
	}
	baseSHA := strings.TrimSpace(opts.BaseSHA)
	if baseSHA == "" {
		baseSHA = pr.BaseSHA
		rep.BaseSHA = baseSHA
	}
	if headSHA == "" {
		fail("MISSING_HEAD_SHA", "head commit SHA is required")
	}

	// 4. Issue body hash integrity if linked to an issue.
	if pr.IssueNumber != nil {
		issue, exists := opts.State.Issues[*pr.IssueNumber]
		if !exists {
			fail(ledger.RefusalUnknownIssue, fmt.Sprintf("linked issue #%d not found", *pr.IssueNumber))
		} else if issue.ReadyMark == nil || issue.ReadyMark.Revoked ||
			issue.LiveIssueBodyHash != issue.ReadyMark.IssueBodyHash ||
			(pr.IssueBodyHash != "" && pr.IssueBodyHash != issue.LiveIssueBodyHash) {
			fail(ledger.RefusalIssueBodyMutated, fmt.Sprintf("issue #%d body hash mutated post-/ready", issue.Number))
		}
	}

	// 5. Objections check: open, disputed, or unfixed upheld objections block merge.
	// Note: `resolved_by_builder` (#9) and `dismissed` do NOT block merge!
	for _, obj := range pr.Objections {
		switch obj.Status {
		case ledger.ObjectionStatusOpen:
			fail(ledger.RefusalOpenObjectionBlocksMerge, fmt.Sprintf("open objection #%d blocks merge: %s", obj.CommentID, obj.Reason))
		case ledger.ObjectionStatusDisputed:
			fail(ledger.RefusalOpenObjectionBlocksMerge, fmt.Sprintf("disputed objection #%d awaiting 3-agent jury ruling", obj.CommentID))
		case ledger.ObjectionStatusUpheld:
			if obj.HeadSHA == headSHA {
				fail(ledger.RefusalOpenObjectionBlocksMerge, fmt.Sprintf("upheld objection #%d at %s has not been fixed", obj.CommentID, headSHA))
			}
		}
	}

	// 6. Confirmations & git merge-tree clean-update proof (rejecting sneaky edits and conflicts).
	reqConfs := ledger.RequiredConfirmations(pr.Kind)
	if ledger.IsRevertKind(pr.Kind) && (opts.AllowAutoRevert || pr.AuthorOwnerID == 0) {
		reqConfs = 0
	}
	rep.RequiredConfirmations = reqConfs

	validConfOwners := make(map[int64]bool)
	validConfFamilies := make(map[string]bool)
	allConfsHaveFamily := true
	unassignedSkipped := 0
	hasFreshInConfirmations := false
	var lastProof *gitproof.ProofResult
	var sneakyProof *gitproof.ProofResult

	for _, c := range pr.Confirmations {
		if c.VoidedReason != "" {
			continue
		}
		if !pr.IsAssignedReviewer(c.OwnerID) {
			unassignedSkipped++
			continue
		}
		if opts.RepoDir != "" && headSHA != "" && baseSHA != "" {
			proof, err := gitproof.VerifyCleanUpdate(ctx, gitproof.VerifyOptions{
				RepoDir:             opts.RepoDir,
				ConfirmedHeadSHA:    c.ConfirmedHeadSHA,
				CleanUpdateHeadSHAs: c.CleanUpdateHeadSHAs,
				NewHeadSHA:          headSHA,
				NewBaseSHA:          baseSHA,
				MainRef:             opts.MainRef,
			})
			if err != nil {
				fail("GIT_PROOF_ERROR", fmt.Sprintf("git merge-tree proof failed for confirmation #%d: %v", c.CommentID, err))
				continue
			}
			lastProof = proof
			if !proof.Preserved {
				sneakyProof = proof
				continue
			}
		} else {
			if !c.MatchesHead(headSHA) {
				continue
			}
		}

		// Defense-in-depth: build/shape confirmations must have rationale + fresh case.
		if pr.Kind == ledger.PRKindBuild || pr.Kind == ledger.PRKindShape || pr.Kind == ledger.PRKindBugFix || pr.Kind == ledger.PRKindAmendment {
			if strings.TrimSpace(c.Rationale) == "" {
				fail(ledger.RefusalMissingRationale, fmt.Sprintf("confirmation #%d missing rationale", c.CommentID))
				continue
			}
			if !c.HasFreshCase() {
				fail(ledger.RefusalMissingFreshCase, fmt.Sprintf("confirmation #%d missing fresh case", c.CommentID))
				continue
			}
			hasFreshInConfirmations = true
		}
		validConfOwners[c.OwnerID] = true
		fam := strings.ToLower(strings.TrimSpace(c.ModelFamily))
		if fam == "" {
			if o, exists := opts.State.Owners[c.OwnerID]; exists {
				fam = strings.ToLower(strings.TrimSpace(o.ModelFamily))
			}
		}
		if fam != "" {
			validConfFamilies[fam] = true
		} else {
			allConfsHaveFamily = false
		}
	}

	if lastProof != nil {
		rep.CleanUpdateProof = lastProof
	}
	rep.ValidConfirmations = len(validConfOwners)
	if rep.ValidConfirmations < reqConfs {
		if sneakyProof != nil && !sneakyProof.Preserved {
			rep.CleanUpdateProof = sneakyProof
			fail("CLEAN_UPDATE_REJECTED", fmt.Sprintf("confirmation does not cover head %s (%s: %s)", headSHA, sneakyProof.Reason, sneakyProof.Detail))
		} else if unassignedSkipped > 0 {
			fail(ledger.RefusalReviewerNotAssigned, fmt.Sprintf("PR #%d (%s) requires %d drawn reviewer confirmation(s), got %d (%d unassigned confirmation(s) ignored)", pr.Number, pr.Kind, reqConfs, rep.ValidConfirmations, unassignedSkipped))
		} else {
			fail(ledger.RefusalInsufficientConfirmations, fmt.Sprintf("PR #%d (%s) requires %d valid confirmation(s) covering %s, got %d", pr.Number, pr.Kind, reqConfs, headSHA, rep.ValidConfirmations))
		}
	} else if reqConfs >= 2 && allConfsHaveFamily && len(validConfFamilies) < 2 {
		// Enforce G2 multi-family diversity when >=2 distinct families exist in the eligible owner pool,
		// matching jury.DrawReviewers exclusions (barred, uncalibrated, builder, issue author, locked-out, redrawn-silent).
		availFams := make(map[string]bool)
		var issueAuthorID int64
		if pr.IssueNumber != nil {
			if iss, exists := opts.State.Issues[*pr.IssueNumber]; exists {
				issueAuthorID = iss.AuthorOwnerID
			}
		}
		evalNow := opts.State.Meta.LastReconciledAt.UTC()
		redrawnSilent := make(map[int64]bool)
		for _, a := range pr.ReviewAssignments {
			if a.Redrawn {
				redrawnSilent[a.OwnerID] = true
			}
		}
		for _, o := range opts.State.Owners {
			if o == nil || o.Barred || !o.Calibrated || o.OwnerID == pr.AuthorOwnerID || (issueAuthorID > 0 && o.OwnerID == issueAuthorID) {
				continue
			}
			if (!evalNow.IsZero() && o.IsLockedOutAt(evalNow)) || redrawnSilent[o.OwnerID] {
				continue
			}
			if f := strings.ToLower(strings.TrimSpace(o.ModelFamily)); f != "" {
				availFams[f] = true
			}
		}
		if len(availFams) >= 2 {
			fail(ledger.RefusalInsufficientJuryFamilies, fmt.Sprintf("PR #%d (%s) requires confirmations from >= 2 distinct model families, got %d", pr.Number, pr.Kind, len(validConfFamilies)))
		}
	}

	// If RepoDir is supplied and no confirmation already ran merge-tree (e.g. Arbiter auto-revert with reqConfs=0),
	// still verify base & head merge cleanly via `git merge-tree --write-tree`.
	if opts.RepoDir != "" && headSHA != "" && baseSHA != "" && rep.CleanUpdateProof == nil {
		treeOID, rejectReason, detail, err := gitproof.VerifyCleanMergeable(ctx, opts.RepoDir, baseSHA, headSHA)
		if err != nil {
			fail("GIT_MERGE_TREE_ERROR", fmt.Sprintf("git merge-tree check failed: %v", err))
		} else if rejectReason != "" {
			fail("MERGE_CONFLICT", fmt.Sprintf("git merge-tree rejected %s into %s (%s: %s)", headSHA, baseSHA, rejectReason, detail))
		} else {
			rep.CleanUpdateProof = &gitproof.ProofResult{
				Preserved:       true,
				UpdateKind:      "merge_tree_clean",
				Reason:          "clean_mergeable",
				NewHeadSHA:      headSHA,
				NewBaseSHA:      baseSHA,
				ExpectedTreeOID: treeOID,
			}
		}
	}

	// 7. 0-skip checks + exact revert delta evaluation (`--checks`), strictly fail-closed.
	checksHasPassingFresh := false
	if len(opts.ChecksData) == 0 {
		fail("MISSING_CHECKS", "--checks JSON is required")
	} else {
		var cp ChecksPayload
		if err := json.Unmarshal(opts.ChecksData, &cp); err != nil {
			fail("INVALID_CHECKS_JSON", fmt.Sprintf("failed to parse --checks JSON: %v", err))
		} else {
			recognized := cp.AllPassed != nil ||
				cp.Passed != nil ||
				len(cp.Checks) > 0 ||
				cp.Summary != nil ||
				len(cp.Cases) > 0 ||
				len(cp.PRTestRuns) > 0 ||
				cp.CheckRuns != nil

			if !recognized {
				fail("UNRECOGNIZED_CHECKS_PAYLOAD", "checks JSON contains no recognized check results (check_runs, checks, summary, cases, pr_test_runs, or passed/all_passed)")
			}

			if cp.SkippedCount > 0 {
				fail("SKIPPED_CHECK_FORBIDDEN", fmt.Sprintf("checks reported %d skipped check(s) (0-skip invariant)", cp.SkippedCount))
			}

			// Validate GitHub check-runs payload natively if present.
			if cp.CheckRuns != nil {
				if strings.TrimSpace(cp.HeadSHA) != "" && headSHA != "" && !strings.EqualFold(strings.TrimSpace(cp.HeadSHA), headSHA) {
					fail("CHECKS_HEAD_SHA_MISMATCH", fmt.Sprintf("checks head_sha %s != PR head %s", cp.HeadSHA, headSHA))
				}
				if len(cp.CheckRuns) == 0 {
					fail("EMPTY_CHECK_RUNS", "GitHub check_runs list is empty")
				} else {
					passedNames := make(map[string]bool, len(cp.CheckRuns))
					for _, cr := range cp.CheckRuns {
						if strings.TrimSpace(cr.HeadSHA) != "" && headSHA != "" && !strings.EqualFold(strings.TrimSpace(cr.HeadSHA), headSHA) {
							fail("CHECKS_HEAD_SHA_MISMATCH", fmt.Sprintf("check run %q head_sha %s != PR head %s", cr.Name, cr.HeadSHA, headSHA))
							continue
						}
						st := strings.ToLower(strings.TrimSpace(cr.Status))
						concl := strings.ToLower(strings.TrimSpace(cr.Conclusion))
						if st != "completed" {
							fail("CHECK_RUN_INCOMPLETE", fmt.Sprintf("check run %q status=%q (expected completed)", cr.Name, cr.Status))
							continue
						}
						if concl == "skipped" {
							fail("SKIPPED_CHECK_FORBIDDEN", fmt.Sprintf("check run %q was skipped (0-skip invariant)", cr.Name))
							continue
						}
						if concl != "success" {
							fail("CHECK_RUN_FAILED", fmt.Sprintf("check run %q conclusion=%q (expected success)", cr.Name, cr.Conclusion))
							continue
						}
						passedNames[strings.ToLower(strings.TrimSpace(cr.Name))] = true
					}
					for _, reqName := range cp.RequiredChecks {
						norm := strings.ToLower(strings.TrimSpace(reqName))
						if norm != "" && !passedNames[norm] {
							fail("MISSING_REQUIRED_CHECK", fmt.Sprintf("required check %q missing or not successful in check_runs", reqName))
						}
					}
				}
			}

			if cp.Summary != nil {
				if cp.Summary.Skipped > 0 {
					fail("SKIPPED_TEST_FORBIDDEN", fmt.Sprintf("check summary reported %d skipped test(s) (0-skip invariant)", cp.Summary.Skipped))
				}
				if cp.Summary.FreshTotal > 0 && cp.Summary.FreshPassed == cp.Summary.FreshTotal && cp.Summary.Failed == 0 && cp.Summary.Errors == 0 && cp.Summary.Skipped == 0 && len(cp.Cases) > 0 {
					checksHasPassingFresh = true
				}
			}

			// Evaluate individual CheckResult entries if present (EvaluationReport format).
			for _, chk := range cp.Checks {
				if strings.EqualFold(chk.Status, "skip") || strings.EqualFold(chk.Status, "skipped") {
					fail("SKIPPED_CHECK_FORBIDDEN", fmt.Sprintf("check %q was skipped", chk.Name))
				} else if chk.Status != StatusPass {
					fail("CHECK_FAILED", fmt.Sprintf("check %q failed (%s): %s", chk.Name, chk.Code, strings.Join(chk.Reasons, "; ")))
				}
			}

			// Convert cases map into PRTestRuns if PRTestRuns not explicitly provided.
			runs := cp.PRTestRuns
			if len(runs) == 0 && len(cp.Cases) > 0 {
				caseIDs := make([]string, 0, len(cp.Cases))
				for id := range cp.Cases {
					caseIDs = append(caseIDs, id)
				}
				sort.Strings(caseIDs)
				for _, id := range caseIDs {
					runs = append(runs, TestExecutionRecord{ID: id, Status: cp.Cases[id]})
				}
			}

			// For revert PRs with baselines[M], baselines[M^1], current_main: enforce exact delta!
			if ledger.IsRevertKind(pr.Kind) && cp.CurrentMainBaseline != nil {
				if cp.TargetMergeBaseline == nil || cp.TargetPreMergeBaseline == nil {
					fail("MISSING_REVERT_BASELINES", "revert PR requires target_merge_baseline (M) and target_pre_merge_baseline (M^1)")
				} else {
					allowedFail, allowedRem := ComputeAllowedRevertFailures(
						*cp.TargetMergeBaseline,
						*cp.TargetPreMergeBaseline,
						*cp.CurrentMainBaseline,
						cp.TargetPRWasShape,
						cp.TargetPRAddedCases,
					)
					rep.AllowedRevertFailures = allowedFail
					rep.AllowedRemovedCases = allowedRem

					manifest := Manifest{}
					if cp.MainManifest != nil {
						manifest = *cp.MainManifest
					}
					noReg := evalNoRegressions(CheckInput{
						PRKind:                 ledger.PRKindRevert,
						MainManifest:           manifest,
						CurrentMainBaseline:    *cp.CurrentMainBaseline,
						TargetMergeBaseline:    cp.TargetMergeBaseline,
						TargetPreMergeBaseline: cp.TargetPreMergeBaseline,
						TargetPRWasShape:       cp.TargetPRWasShape,
						TargetPRAddedCases:     cp.TargetPRAddedCases,
						PRTestRuns:             runs,
					})
					if noReg.Status != StatusPass {
						fail(noReg.Code, fmt.Sprintf("revert no-regressions failed: %s", strings.Join(noReg.Reasons, "; ")))
					}
				}
			} else {
				// Standard PR checks: verify top-level pass flags & zero failures/skips.
				if cp.AllPassed != nil && !*cp.AllPassed {
					fail("CHECKS_FAILED", "checks JSON reported all_passed=false")
				}
				if cp.Passed != nil && !*cp.Passed {
					fail("CHECKS_FAILED", "checks JSON reported passed=false")
				}
				if cp.Summary != nil && (cp.Summary.Failed > 0 || cp.Summary.Errors > 0) {
					fail("CHECKS_FAILED", fmt.Sprintf("checks summary reported failed=%d errors=%d", cp.Summary.Failed, cp.Summary.Errors))
				}
				if cp.CurrentMainBaseline != nil && len(runs) > 0 {
					manifest := Manifest{}
					if cp.MainManifest != nil {
						manifest = *cp.MainManifest
					}
					noReg := evalNoRegressions(CheckInput{
						PRKind:              pr.Kind,
						MainManifest:        manifest,
						CurrentMainBaseline: *cp.CurrentMainBaseline,
						PRTestRuns:          runs,
					})
					if noReg.Status != StatusPass {
						fail(noReg.Code, fmt.Sprintf("no-regressions failed: %s", strings.Join(noReg.Reasons, "; ")))
					}
				}
				for _, r := range runs {
					if r.Status == "skip" || r.Status == "skipped" {
						fail("SKIPPED_TEST_FORBIDDEN", fmt.Sprintf("test %q was skipped", r.ID))
					} else if cp.AllPassed == nil && cp.Passed == nil && cp.CurrentMainBaseline == nil && pr.Kind != ledger.PRKindShape && r.Status != StatusPass {
						fail("CHECKS_FAILED", fmt.Sprintf("test %q status=%q (expected pass)", r.ID, r.Status))
					}
				}
			}
		}
	}

	// 8. Fresh-case execution results (`--fresh-results`), strictly fail-closed.
	if len(opts.FreshData) > 0 {
		var fr FreshResultsPayload
		if err := json.Unmarshal(opts.FreshData, &fr); err != nil {
			fail("INVALID_FRESH_JSON", fmt.Sprintf("failed to parse --fresh-results JSON: %v", err))
		} else {
			freshOK := true
			if fr.Passed == nil || !*fr.Passed {
				freshOK = false
				fail("FRESH_CASES_FAILED", "fresh-results must explicitly report passed=true")
			}
			if fr.Summary != nil {
				if fr.Summary.Skipped > 0 {
					freshOK = false
					fail("SKIPPED_FRESH_CASE_FORBIDDEN", fmt.Sprintf("fresh-results reported %d skipped case(s)", fr.Summary.Skipped))
				}
				if fr.Summary.Failed > 0 || fr.Summary.Errors > 0 {
					freshOK = false
					fail("FRESH_CASES_FAILED", fmt.Sprintf("fresh-results reported failed=%d errors=%d", fr.Summary.Failed, fr.Summary.Errors))
				}
				if fr.Summary.Total == 0 && fr.Summary.FreshTotal == 0 {
					freshOK = false
					fail("EMPTY_FRESH_RESULTS", "fresh-results summary reports 0 executed cases")
				}
				if hasFreshInConfirmations {
					if fr.Summary.FreshTotal <= 0 {
						freshOK = false
						fail("EMPTY_FRESH_RESULTS", "fresh-results summary reports 0 executed fresh cases despite confirmation fresh-case requirement")
					} else if fr.Summary.FreshPassed < fr.Summary.FreshTotal {
						freshOK = false
						fail("FRESH_CASES_FAILED", fmt.Sprintf("fresh-results passed only %d/%d fresh cases", fr.Summary.FreshPassed, fr.Summary.FreshTotal))
					} else if rep.ValidConfirmations > 0 && fr.Summary.FreshTotal < rep.ValidConfirmations {
						freshOK = false
						fail("INSUFFICIENT_FRESH_CASES", fmt.Sprintf("fresh-results executed %d fresh case(s), fewer than %d valid confirmation(s)", fr.Summary.FreshTotal, rep.ValidConfirmations))
					}
				}
			}
			if len(fr.Cases) == 0 {
				freshOK = false
				fail("EMPTY_FRESH_RESULTS", "fresh-results contains 0 executed cases (cases map is empty)")
			} else {
				var bad []string
				for id, st := range fr.Cases {
					if st != StatusPass {
						bad = append(bad, fmt.Sprintf("%s=%s", id, st))
					}
				}
				sort.Strings(bad)
				if len(bad) > 0 {
					freshOK = false
					fail("FRESH_CASES_FAILED", fmt.Sprintf("fresh cases did not pass: %s", strings.Join(bad, ", ")))
				}
			}
			rep.FreshCasesVerified = freshOK
		}
	} else if checksHasPassingFresh {
		rep.FreshCasesVerified = true
	} else if hasFreshInConfirmations && (pr.Kind == ledger.PRKindBuild || pr.Kind == ledger.PRKindShape) {
		fail("FRESH_CASES_NOT_VERIFIED", "build/shape PR confirmations include fresh cases but --fresh-results was not provided")
	} else {
		rep.FreshCasesVerified = !hasFreshInConfirmations
	}

	return rep
}
