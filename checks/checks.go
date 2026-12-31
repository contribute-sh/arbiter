package checks

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/contribute-sh/arbiter/gitproof"
	"github.com/contribute-sh/arbiter/ledger"
)

// Required check names (ALL 5 execute on EVERY PR kind; 0 skipped checks).
const (
	CheckScope         = "scope"
	CheckBuild         = "build"
	CheckIssueTests    = "issue-tests"
	CheckNoRegressions = "no-regressions"
	CheckSizeAndFormat = "size-and-format"

	MaxProdLOC   = 400
	MaxTotalLOC  = 1000
	MaxShapeLOC  = 400
	MaxUpkeepLOC = 400

	StatusPass = "pass"
	StatusFail = "fail"
)

// ShardedClauseManifest represents one sharded file under `tests/manifest.d/<CLAUSE>.json`.
type ShardedClauseManifest struct {
	Clause   string   `json:"clause"`
	Required bool     `json:"required"`
	Cases    []string `json:"cases"`
	File     string   `json:"file,omitempty"`
}

// LoadShardedManifests reads all `*.json` files under `<repoDir>/tests/manifest.d/`.
func LoadShardedManifests(repoDir string) ([]ShardedClauseManifest, error) {
	dir := filepath.Join(repoDir, "tests", "manifest.d")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read tests/manifest.d: %w", err)
	}
	var out []ShardedClauseManifest
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}
		var m ShardedClauseManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("parse %s: %w", entry.Name(), err)
		}
		m.File = filepath.ToSlash(filepath.Join("tests", "manifest.d", entry.Name()))
		if strings.TrimSpace(m.Clause) == "" {
			m.Clause = strings.TrimSuffix(entry.Name(), ".json")
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Clause != out[j].Clause {
			return out[i].Clause < out[j].Clause
		}
		return out[i].File < out[j].File
	})
	return out, nil
}

// ManifestCase is a reviewed test case entry in tests/manifest.json or sharded manifest.d.
type ManifestCase struct {
	ID     string `json:"id"`
	Clause string `json:"clause"`
	Test   string `json:"test,omitempty"`
	Pkg    string `json:"pkg,omitempty"`
	Status string `json:"status,omitempty"`
}

// ManifestExclusion documents an excluded case from a pinned suite with mandatory reason.
type ManifestExclusion struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// Manifest represents main's trusted test manifest (unified from manifest.d/*.json or manifest.json).
type Manifest struct {
	Version    int                 `json:"version,omitempty"`
	SuiteRef   string              `json:"suite_ref,omitempty"`
	SuiteRev   string              `json:"suite_rev"`
	SmokeTest  string              `json:"smoke_test,omitempty"`
	Cases      []ManifestCase      `json:"cases"`
	Exclusions []ManifestExclusion `json:"exclusions,omitempty"`
}

// Baseline represents baselines/<main_sha>.json stored on the orphan ledger branch.
type Baseline struct {
	CommitSHA   string            `json:"commit_sha"`
	ManifestSHA string            `json:"manifest_sha,omitempty"`
	Results     map[string]string `json:"results"` // case_id -> "pass" | "fail"
}

// TestExecutionRecord captures one observed test execution event from the PR runner.
type TestExecutionRecord struct {
	Package string `json:"package,omitempty"`
	ID      string `json:"id"`
	Status  string `json:"status"` // "pass" | "fail" | "skip"
}

// CheckResult is the deterministic output of one of the 5 required checks.
// Status is strictly "pass" or "fail" — NEVER "skipped".
type CheckResult struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"` // "pass" | "fail"
	Code    string         `json:"code,omitempty"`
	Reasons []string       `json:"reasons,omitempty"`
	Details map[string]any `json:"details,omitempty"`
}

// EvaluationReport holds required check outcomes for a PR.
type EvaluationReport struct {
	PRNumber     int           `json:"pr_number"`
	PRKind       string        `json:"pr_kind"`
	Stage        string        `json:"stage,omitempty"`
	AllPassed    bool          `json:"all_passed"`
	SkippedCount int           `json:"skipped_count"` // Always 0 by invariant
	Checks       []CheckResult `json:"checks"`
}

// CheckInput bundles all trusted inputs needed to run the 5-Check evaluator.
type CheckInput struct {
	State *ledger.LedgerState `json:"state"`

	PRNumber       int                   `json:"pr_number"`
	PRKind         string                `json:"pr_kind"` // "build" | "bug_fix" | "shape" | "upkeep" | "revert" | "amendment"
	ActorAccountID int64                 `json:"actor_account_id"`
	IssueNumber    int                   `json:"issue_number,omitempty"`
	RevertsPR      int                   `json:"reverts_pr,omitempty"`
	PRTitle        string                `json:"pr_title"`
	PRBody         string                `json:"pr_body"`
	CommitMessages []string              `json:"commit_messages,omitempty"`
	DiffText       string                `json:"diff_text,omitempty"`
	DeclaredAgent  string                `json:"declared_agent,omitempty"`
	DeclaredModel  string                `json:"declared_model,omitempty"`
	Reason         string                `json:"reason,omitempty"`
	LiveIssueBody  string                `json:"live_issue_body,omitempty"`
	LiveIssueHash  string                `json:"live_issue_hash,omitempty"`
	ChangedFiles   []gitproof.FileChange `json:"changed_files"`

	RepoDir string `json:"repo_dir,omitempty"`
	BaseSHA string `json:"base_sha,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`

	StubTestSources     map[string]string `json:"stub_test_sources,omitempty"`
	AllowErrDefPackages []string          `json:"allow_err_def_packages,omitempty"`

	BuildPassed bool   `json:"build_passed"`
	BuildLog    string `json:"build_log,omitempty"`
	FormatClean bool   `json:"format_clean"`
	LintClean   bool   `json:"lint_clean"`
	LintDetails string `json:"lint_details,omitempty"`

	MainManifest        Manifest `json:"main_manifest"`
	CurrentMainBaseline Baseline `json:"current_main_baseline"`

	ProposedManifest *Manifest `json:"proposed_manifest,omitempty"`
	NewClauses       []string  `json:"new_clauses,omitempty"`

	TargetMergeBaseline    *Baseline `json:"target_merge_baseline,omitempty"`
	TargetPreMergeBaseline *Baseline `json:"target_pre_merge_baseline,omitempty"`
	TargetPRChangedFiles   []string  `json:"target_pr_changed_files,omitempty"`
	TargetPRWasShape       bool      `json:"target_pr_was_shape,omitempty"`
	TargetPRAddedCases     []string  `json:"target_pr_added_cases,omitempty"`
	StrictReverseViolated  bool      `json:"strict_reverse_violated,omitempty"`

	NegativeSkipSelfTestPassed *bool `json:"negative_skip_self_test_passed,omitempty"`

	PRTestRuns []TestExecutionRecord `json:"pr_test_runs"`
}

// ComputeAllowedRevertFailures computes the exact revert baseline delta:
//
//	allowed_revert_failures = (passing(baselines[M]) \ passing(baselines[M^1])) ∩ passing(current_main)
//
// plus cases added by #target_pr if #target_pr was a Shape PR (returned separately as allowedRemoved).
// This explicitly protects tests turned green by any LATER PR #B merged after #target_pr.
func ComputeAllowedRevertFailures(
	targetMerge Baseline,
	targetPreMerge Baseline,
	currentMain Baseline,
	targetWasShape bool,
	targetAddedCases []string,
) (allowedFailures []string, allowedRemoved []string) {
	allowedSet := make(map[string]struct{})
	for caseID, status := range targetMerge.Results {
		if status != StatusPass {
			continue
		}
		if targetPreMerge.Results[caseID] == StatusPass {
			continue
		}
		if currentMain.Results[caseID] == StatusPass {
			allowedSet[caseID] = struct{}{}
		}
	}
	allowedFailures = make([]string, 0, len(allowedSet))
	for id := range allowedSet {
		allowedFailures = append(allowedFailures, id)
	}
	sort.Strings(allowedFailures)

	if targetWasShape && len(targetAddedCases) > 0 {
		seen := make(map[string]struct{}, len(targetAddedCases))
		for _, id := range targetAddedCases {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				allowedRemoved = append(allowedRemoved, id)
			}
		}
		sort.Strings(allowedRemoved)
	}
	return allowedFailures, allowedRemoved
}

// EvaluateAll executes ALL 5 required checks for the PR's kind. Zero checks are ever skipped.
func EvaluateAll(in CheckInput) EvaluationReport {
	return EvaluateStage(in, "all")
}

// EvaluateStage executes all 5 required checks ("all" or "") or a single explicit stage.
func EvaluateStage(in CheckInput, stage string) EvaluationReport {
	in.PRKind = ledger.NormalizePRKind(in.PRKind)
	stage = strings.TrimSpace(strings.ToLower(stage))
	if stage == "" {
		stage = "all"
	}

	var results []CheckResult
	switch stage {
	case "all":
		results = []CheckResult{
			evalScope(in),
			evalBuild(in),
			evalIssueTests(in),
			evalNoRegressions(in),
			evalSizeAndFormat(in),
		}
	case CheckScope:
		results = []CheckResult{evalScope(in)}
	case CheckBuild:
		results = []CheckResult{evalBuild(in)}
	case CheckIssueTests:
		results = []CheckResult{evalIssueTests(in)}
	case CheckNoRegressions:
		results = []CheckResult{evalNoRegressions(in)}
	case CheckSizeAndFormat:
		results = []CheckResult{evalSizeAndFormat(in)}
	default:
		results = []CheckResult{{
			Name:    stage,
			Status:  StatusFail,
			Code:    "UNKNOWN_STAGE",
			Reasons: []string{fmt.Sprintf("unsupported check stage %q", stage)},
		}}
	}

	allPass := len(results) > 0
	for _, r := range results {
		if r.Status != StatusPass {
			allPass = false
		}
	}

	return EvaluationReport{
		PRNumber:     in.PRNumber,
		PRKind:       in.PRKind,
		Stage:        stage,
		AllPassed:    allPass,
		SkippedCount: 0,
		Checks:       results,
	}
}

func evalScope(in CheckInput) CheckResult {
	res := CheckResult{Name: CheckScope, Status: StatusPass}
	fail := func(code, msg string) {
		res.Status = StatusFail
		if res.Code == "" {
			res.Code = code
		}
		res.Reasons = append(res.Reasons, msg)
	}

	var findings []SanitizerFinding
	findings = append(findings, ScanTextForThreats("pr_title", in.PRTitle)...)
	findings = append(findings, ScanTextForThreats("pr_body", in.PRBody)...)
	for i, msg := range in.CommitMessages {
		findings = append(findings, ScanTextForThreats(fmt.Sprintf("commit_message[%d]", i), msg)...)
	}
	findings = append(findings, ScanTextForThreats("diff", in.DiffText)...)
	if len(findings) > 0 {
		for _, f := range findings {
			fail("SANITIZER_REJECTED", fmt.Sprintf("[%s/%s] %s", f.Surface, f.Category, f.Detail))
		}
		res.Details = map[string]any{"sanitizer_findings": findings}
	}

	if in.State == nil {
		fail("MISSING_LEDGER_STATE", "ledger state is required for scope check")
		return res
	}

	owner, ok := in.State.ResolveOwner(in.ActorAccountID)
	if !ok && !(in.PRKind == ledger.PRKindRevert && in.ActorAccountID == 0) {
		fail(ledger.RefusalUnknownOwner, fmt.Sprintf("actor %d is not a registered owner", in.ActorAccountID))
		return res
	}
	if owner != nil && owner.Barred {
		fail(ledger.RefusalOwnerBarred, "barred owner cannot pass scope check")
		return res
	}

	switch in.PRKind {
	case ledger.PRKindBuild, ledger.PRKindBugFix:
		evalScopeBuild(in, owner, fail)
	case ledger.PRKindShape:
		evalScopeShape(in, owner, fail)
	case ledger.PRKindUpkeep:
		evalScopeUpkeep(in, owner, fail)
	case ledger.PRKindRevert:
		evalScopeReverts(in, owner, fail)
	case ledger.PRKindAmendment:
		evalScopeAmendment(in, fail)
	default:
		fail("INVALID_PR_KIND", fmt.Sprintf("unsupported PR kind %q", in.PRKind))
	}

	return res
}

func resolveLiveIssueHash(in CheckInput, issue *ledger.Issue) string {
	if in.LiveIssueBody != "" {
		return ledger.HashIssueBody(in.LiveIssueBody)
	}
	if in.LiveIssueHash != "" {
		return in.LiveIssueHash
	}
	if issue != nil {
		return issue.LiveIssueBodyHash
	}
	return ""
}

func evalScopeBuild(in CheckInput, owner *ledger.Owner, fail func(code, msg string)) {
	if in.IssueNumber <= 0 {
		fail("MISSING_ISSUE_HEADER", "Build PR must reference Issue: #<N>")
		return
	}
	if strings.TrimSpace(in.DeclaredAgent) == "" || strings.TrimSpace(in.DeclaredModel) == "" {
		fail("MISSING_PR_HEADERS", "Build PR must declare non-empty Agent and Model headers")
	}

	issue, ok := in.State.Issues[in.IssueNumber]
	if !ok {
		fail(ledger.RefusalUnknownIssue, fmt.Sprintf("issue #%d not found in ledger", in.IssueNumber))
		return
	}
	if in.PRKind != issue.Kind {
		fail("WRONG_ISSUE_KIND", fmt.Sprintf("PR kind %q does not match issue #%d kind %q", in.PRKind, issue.Number, issue.Kind))
	}

	liveHash := resolveLiveIssueHash(in, issue)
	if issue.ReadyMark == nil || issue.ReadyMark.Revoked || liveHash != issue.ReadyMark.IssueBodyHash {
		pinned := ""
		if issue.ReadyMark != nil {
			pinned = issue.ReadyMark.IssueBodyHash
		}
		fail(ledger.RefusalIssueBodyMutated, fmt.Sprintf("live issue_body_hash %q != pinned /ready hash %q", liveHash, pinned))
	}
	if issue.ActiveClaim == nil || issue.ActiveClaim.OwnerID != owner.OwnerID {
		fail(ledger.RefusalNotClaimant, fmt.Sprintf("owner %d does not hold active claim on issue #%d", owner.OwnerID, issue.Number))
	} else if liveHash != issue.ActiveClaim.ClaimedIssueBodyHash {
		fail(ledger.RefusalIssueBodyMutated, fmt.Sprintf("live issue_body_hash %q != claimed hash %q", liveHash, issue.ActiveClaim.ClaimedIssueBodyHash))
	}

	if owner.OwnerID == issue.AuthorOwnerID {
		fail(ledger.RefusalIssueAuthorCannotBuild, "issue author cannot submit a build PR for their own issue")
	}
	if slices.Contains(in.State.EffectiveTestAuthors(issue), owner.OwnerID) {
		fail(ledger.RefusalTestAuthorCannotBuild, "shape/test author for this clause cannot submit a build PR")
	}

	if len(in.ChangedFiles) == 0 {
		fail("NO_CHANGED_FILES", "Build PR changes zero files")
	}
	for _, fc := range in.ChangedFiles {
		p, okPath := cleanSafeRelPath(fc.Path)
		if !okPath {
			fail("FORBIDDEN_PATH", fmt.Sprintf("unsafe/traversal path %q rejected", fc.Path))
			continue
		}
		if isBuildProtectedPath(p) {
			fail("FORBIDDEN_PATH", fmt.Sprintf("Build PR cannot modify protected path %q (spec/tests/.github/.cargo/harness/deps)", p))
		}
		if fc.Status != "D" && IsForbiddenNativeFile(p) {
			fail("FORBIDDEN_NATIVE_FILE", fmt.Sprintf("Build PR cannot introduce native assembly/C/object file %q", p))
		}
		if !matchesAnyPattern(p, issue.AllowedFiles) {
			fail("OUT_OF_SCOPE_FILE", fmt.Sprintf("file %q is outside issue #%d allowed_files", p, issue.Number))
		}
	}
}

func evalScopeShape(in CheckInput, owner *ledger.Owner, fail func(code, msg string)) {
	if in.IssueNumber <= 0 {
		fail("MISSING_ISSUE_HEADER", "Shape PR must reference Issue: #<N>")
		return
	}
	if strings.TrimSpace(in.DeclaredAgent) == "" || strings.TrimSpace(in.DeclaredModel) == "" {
		fail("MISSING_PR_HEADERS", "Shape PR must declare non-empty Agent and Model headers")
	}
	issue, ok := in.State.Issues[in.IssueNumber]
	if !ok {
		fail(ledger.RefusalUnknownIssue, fmt.Sprintf("issue #%d not found in ledger", in.IssueNumber))
		return
	}
	if issue.Kind != ledger.IssueKindShape {
		fail("WRONG_ISSUE_KIND", fmt.Sprintf("issue #%d is %q, expected shape", issue.Number, issue.Kind))
	}

	liveHash := resolveLiveIssueHash(in, issue)
	if issue.ReadyMark == nil || issue.ReadyMark.Revoked || liveHash != issue.ReadyMark.IssueBodyHash {
		fail(ledger.RefusalIssueBodyMutated, "live issue_body_hash does not match pinned /ready hash")
	}
	if issue.ActiveClaim == nil || issue.ActiveClaim.OwnerID != owner.OwnerID {
		fail(ledger.RefusalNotClaimant, fmt.Sprintf("owner %d does not hold active claim on shape issue #%d", owner.OwnerID, issue.Number))
	} else if liveHash != issue.ActiveClaim.ClaimedIssueBodyHash {
		fail(ledger.RefusalIssueBodyMutated, "live issue_body_hash does not match claimed hash")
	}

	if len(in.ChangedFiles) == 0 {
		fail("NO_CHANGED_FILES", "Shape PR changes zero files")
	}
	for _, fc := range in.ChangedFiles {
		p, okPath := cleanSafeRelPath(fc.Path)
		if !okPath {
			fail("FORBIDDEN_PATH", fmt.Sprintf("unsafe/traversal path %q rejected", fc.Path))
			continue
		}
		if !isShapeAllowedRoot(p) {
			fail("FORBIDDEN_PATH", fmt.Sprintf("Shape PR may only touch spec/** or tests/** (got %q)", p))
		}
		if fc.Status != "D" && IsForbiddenNativeFile(p) {
			fail("FORBIDDEN_NATIVE_FILE", fmt.Sprintf("Shape PR cannot introduce native assembly/C/object file %q", p))
		}
		if len(issue.AllowedFiles) > 0 && !matchesAnyPattern(p, issue.AllowedFiles) {
			fail("OUT_OF_SCOPE_FILE", fmt.Sprintf("file %q is outside shape issue #%d allowed_files", p, issue.Number))
		}
	}
}

func evalScopeAmendment(in CheckInput, fail func(code, msg string)) {
	if len(in.ChangedFiles) == 0 {
		fail("NO_CHANGED_FILES", "Amendment PR changes zero files")
	}
	for _, fc := range in.ChangedFiles {
		p, okPath := cleanSafeRelPath(fc.Path)
		if !okPath {
			fail("FORBIDDEN_PATH", fmt.Sprintf("unsafe/traversal path %q rejected", fc.Path))
			continue
		}
		if p == ".github" || strings.HasPrefix(p, ".github/") || p == ".cargo" || strings.HasPrefix(p, ".cargo/") || p == "harness" || strings.HasPrefix(p, "harness/") {
			fail("FORBIDDEN_PATH", fmt.Sprintf("Amendment PR cannot modify %q", p))
		}
		if fc.Status != "D" && IsForbiddenNativeFile(p) {
			fail("FORBIDDEN_NATIVE_FILE", fmt.Sprintf("Amendment PR cannot introduce native file %q", p))
		}
	}
}

func evalScopeUpkeep(in CheckInput, owner *ledger.Owner, fail func(code, msg string)) {
	if owner == nil || (owner.OwnerID != in.State.Meta.StewardOwnerID && owner.OwnerID != in.State.Meta.DeputyOwnerID && owner.OwnerID != in.State.Meta.StopHolderOwnerID && !owner.IsStopHolder) {
		fail(ledger.RefusalNotStewardOrDeputy, "only Stop Holder/Steward/Deputy can open Upkeep PRs")
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail("MISSING_REASON_HEADER", "Upkeep PR requires a non-empty Reason:")
	}
	if len(in.ChangedFiles) == 0 {
		fail("NO_CHANGED_FILES", "Upkeep PR changes zero files")
	}
	for _, fc := range in.ChangedFiles {
		p, okPath := cleanSafeRelPath(fc.Path)
		if !okPath {
			fail("FORBIDDEN_PATH", fmt.Sprintf("unsafe/traversal path %q rejected", fc.Path))
			continue
		}
		if !isUpkeepAllowedPath(p) {
			fail("FORBIDDEN_PATH", fmt.Sprintf("Upkeep PR cannot modify %q", p))
		}
	}
}

func evalScopeReverts(in CheckInput, owner *ledger.Owner, fail func(code, msg string)) {
	if owner != nil && owner.OwnerID != in.State.Meta.StewardOwnerID && owner.OwnerID != in.State.Meta.DeputyOwnerID && owner.OwnerID != in.State.Meta.StopHolderOwnerID && !owner.IsStopHolder {
		fail(ledger.RefusalNotStewardOrDeputy, "only Arbiter or Stop Holder/Steward/Deputy can open Revert PRs")
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail("MISSING_REASON_HEADER", "Revert PR requires a non-empty Reason:")
	}
	if in.RevertsPR <= 0 {
		fail("MISSING_REVERTS_HEADER", "Revert PR must declare Reverts: #<PR>")
		return
	}
	target, ok := in.State.PullRequests[in.RevertsPR]
	if !ok || target.State != ledger.PRStateMerged {
		fail(ledger.RefusalTargetPRNotMerged, fmt.Sprintf("Revert target PR #%d is not merged in ledger", in.RevertsPR))
		return
	}

	allowedTargetFiles := in.TargetPRChangedFiles
	if len(allowedTargetFiles) == 0 {
		allowedTargetFiles = target.ChangedFiles
	}
	targetSet := make(map[string]struct{}, len(allowedTargetFiles))
	for _, p := range allowedTargetFiles {
		targetSet[cleanRelPath(p)] = struct{}{}
	}
	if len(in.ChangedFiles) == 0 {
		fail("NO_CHANGED_FILES", "Revert PR changes zero files")
	}
	for _, fc := range in.ChangedFiles {
		p, okPath := cleanSafeRelPath(fc.Path)
		if !okPath {
			fail("FORBIDDEN_PATH", fmt.Sprintf("unsafe/traversal path %q rejected", fc.Path))
			continue
		}
		if len(targetSet) > 0 {
			if _, ok := targetSet[p]; !ok {
				fail("REVERT_OUT_OF_SCOPE_FILE", fmt.Sprintf("Revert PR touches %q which was not modified by target PR #%d", p, in.RevertsPR))
			}
		}
	}
	if in.StrictReverseViolated {
		fail("REVERT_NOT_STRICT_REVERSE", fmt.Sprintf("Revert PR does not strictly reverse target PR #%d", in.RevertsPR))
	}
	if in.RepoDir != "" && in.BaseSHA != "" && in.HeadSHA != "" && target.MergeRecord != nil && target.MergeRecord.MergeCommitSHA != "" {
		strictOK, reason, err := gitproof.VerifyStrictRevert(context.Background(), in.RepoDir, target.MergeRecord.MergeCommitSHA, in.BaseSHA, in.HeadSHA)
		if err != nil {
			fail("REVERT_VERIFICATION_ERROR", fmt.Sprintf("strict revert verification error: %v", err))
		} else if !strictOK && reason != "revert_conflict" {
			fail("REVERT_NOT_STRICT_REVERSE", fmt.Sprintf("Revert PR tree does not strictly reverse target PR #%d (%s)", in.RevertsPR, reason))
		}
	}
}

func evalBuild(in CheckInput) CheckResult {
	if !in.BuildPassed {
		reason := "clean offline build failed"
		if strings.TrimSpace(in.BuildLog) != "" {
			reason = fmt.Sprintf("clean offline build failed: %s", strings.TrimSpace(in.BuildLog))
		}
		return CheckResult{
			Name:    CheckBuild,
			Status:  StatusFail,
			Code:    "BUILD_FAILED",
			Reasons: []string{reason},
		}
	}
	return CheckResult{
		Name:   CheckBuild,
		Status: StatusPass,
		Details: map[string]any{
			"pr_kind": in.PRKind,
		},
	}
}

func statusSeverity(st string) int {
	switch st {
	case StatusPass:
		return 0
	case StatusFail:
		return 1
	default:
		return 2
	}
}

func indexPRRuns(runs []TestExecutionRecord) (map[string]string, []string) {
	seenQualified := make(map[string]struct{}, len(runs))
	lookup := make(map[string]string, len(runs)*2)
	var dups []string
	dupSet := make(map[string]struct{})

	for _, r := range runs {
		qualKey := r.ID
		if r.Package != "" {
			qualKey = r.Package + "::" + r.ID
		}
		if _, exists := seenQualified[qualKey]; exists {
			if _, recorded := dupSet[qualKey]; !recorded {
				dupSet[qualKey] = struct{}{}
				dups = append(dups, qualKey)
			}
		}
		seenQualified[qualKey] = struct{}{}

		if r.Package != "" {
			lookup[qualKey] = r.Status
			lookup[r.Package+"/"+r.ID] = r.Status
		}
		if prev, exists := lookup[r.ID]; !exists || statusSeverity(r.Status) > statusSeverity(prev) {
			lookup[r.ID] = r.Status
		}
	}
	sort.Strings(dups)
	return lookup, dups
}

func evalG3StubCheck(in CheckInput) []StubCheckViolation {
	opts := StubCheckOptions{
		AllowErrDefPackages: in.AllowErrDefPackages,
		CheckGoSafety:       false,
	}
	var violations []StubCheckViolation
	if len(in.StubTestSources) > 0 {
		rep := CheckStubSmokeTestSources(in.StubTestSources, opts)
		violations = append(violations, rep.Violations...)
	}
	if in.RepoDir != "" {
		for _, fc := range in.ChangedFiles {
			if fc.Status == "D" {
				continue
			}
			p, ok := cleanSafeRelPath(fc.Path)
			if !ok || !strings.HasSuffix(p, "_test.go") {
				continue
			}
			if _, already := in.StubTestSources[p]; already {
				continue
			}
			full := filepath.Join(in.RepoDir, filepath.FromSlash(p))
			data, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			violations = append(violations, CheckStubSmokeTestSource(p, data, opts)...)
		}
	}
	return violations
}

func evalIssueTests(in CheckInput) CheckResult {
	res := CheckResult{Name: CheckIssueTests, Status: StatusPass}
	fail := func(code, msg string) {
		res.Status = StatusFail
		if res.Code == "" {
			res.Code = code
		}
		res.Reasons = append(res.Reasons, msg)
	}

	runMap, _ := indexPRRuns(in.PRTestRuns)

	switch in.PRKind {
	case ledger.PRKindBuild, ledger.PRKindBugFix:
		if in.State == nil {
			fail("MISSING_LEDGER_STATE", "ledger state required to verify issue.required_tests")
			return res
		}
		issue, ok := in.State.Issues[in.IssueNumber]
		if !ok {
			fail(ledger.RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", in.IssueNumber))
			return res
		}
		if len(issue.RequiredTests) == 0 {
			fail("NO_REQUIRED_TESTS", fmt.Sprintf("issue #%d lists no required_tests", issue.Number))
			return res
		}
		var failedTests []string
		for _, testID := range issue.RequiredTests {
			st, ran := runMap[testID]
			if !ran {
				failedTests = append(failedTests, fmt.Sprintf("%s (missing)", testID))
			} else if st != StatusPass {
				failedTests = append(failedTests, fmt.Sprintf("%s (%s)", testID, st))
			}
		}
		if len(failedTests) > 0 {
			fail("REQUIRED_TESTS_FAILED", fmt.Sprintf("required tests did not pass: %s", strings.Join(failedTests, ", ")))
		}
		res.Details = map[string]any{"required_tests": issue.RequiredTests}

	case ledger.PRKindShape:
		if in.ProposedManifest == nil {
			fail("MISSING_PROPOSED_MANIFEST", "Shape PR requires proposed manifest")
			return res
		}
		if strings.TrimSpace(in.ProposedManifest.SuiteRev) == "" {
			fail("UNPINNED_SUITE_REV", "manifest must pin suite_rev")
		}
		for _, ex := range in.ProposedManifest.Exclusions {
			if strings.TrimSpace(ex.ID) == "" || strings.TrimSpace(ex.Reason) == "" {
				fail("INVALID_EXCLUSION", fmt.Sprintf("manifest exclusion %q must include a non-empty reason", ex.ID))
			}
		}

		stubViolations := evalG3StubCheck(in)
		for _, v := range stubViolations {
			fail("STUB_RUNTIME_ERR_NOT_IMPLEMENTED", fmt.Sprintf("%s:%d [%s] %s", v.File, v.Line, v.Rule, v.Detail))
		}

		seenIDs := make(map[string]struct{})
		clauseCounts := make(map[string]int)
		existingIDs := make(map[string]struct{})
		for _, c := range in.MainManifest.Cases {
			existingIDs[c.ID] = struct{}{}
		}
		mainTable := make(map[string]string)
		for _, c := range in.ProposedManifest.Cases {
			if strings.TrimSpace(c.ID) == "" {
				fail("INVALID_MANIFEST_CASE", "manifest case has empty id")
				continue
			}
			if _, dup := seenIDs[c.ID]; dup {
				fail("DUPLICATE_MANIFEST_CASE", fmt.Sprintf("duplicate manifest case id %q", c.ID))
			}
			seenIDs[c.ID] = struct{}{}
			if strings.TrimSpace(c.Clause) == "" {
				fail("UNMAPPED_TEST_CLAUSE", fmt.Sprintf("manifest case %q names no clause", c.ID))
			} else {
				clauseCounts[c.Clause]++
			}
			if _, existed := existingIDs[c.ID]; !existed {
				if st, ran := runMap[c.ID]; ran {
					mainTable[c.ID] = st
				} else {
					mainTable[c.ID] = "missing"
					fail("NEW_SHAPE_TEST_NOT_EXECUTED", fmt.Sprintf("new shape test %q did not execute", c.ID))
				}
			}
		}
		for _, cl := range in.NewClauses {
			if clauseCounts[cl] == 0 {
				fail("UNTESTED_CLAUSE", fmt.Sprintf("new clause %q has no test case in manifest", cl))
			}
		}
		details := map[string]any{"new_cases_vs_main": mainTable}
		if len(stubViolations) > 0 {
			details["g3_stub_violations"] = stubViolations
		}
		res.Details = details

	case ledger.PRKindAmendment:
		smoke := in.MainManifest.SmokeTest
		if smoke != "" && runMap[smoke] != StatusPass {
			fail("SMOKE_TEST_FAILED", fmt.Sprintf("smoke test %q did not pass (status=%q)", smoke, runMap[smoke]))
		}

	case ledger.PRKindUpkeep:
		smoke := in.MainManifest.SmokeTest
		if smoke != "" && runMap[smoke] != StatusPass {
			fail("SMOKE_TEST_FAILED", fmt.Sprintf("smoke test %q did not pass (status=%q)", smoke, runMap[smoke]))
		}
		selfTestOK := RunNegativeSkipSelfTest()
		if in.NegativeSkipSelfTestPassed != nil {
			selfTestOK = *in.NegativeSkipSelfTestPassed
		}
		if !selfTestOK {
			fail("NEGATIVE_HARNESS_SELFTEST_FAILED", "harness self-test failed to reject a skipped/missing manifest test")
		}
		res.Details = map[string]any{"negative_skip_selftest_passed": selfTestOK}

	case ledger.PRKindRevert:
		smoke := in.MainManifest.SmokeTest
		if smoke != "" && runMap[smoke] != StatusPass {
			fail("SMOKE_TEST_FAILED", fmt.Sprintf("smoke test %q did not pass after revert (status=%q)", smoke, runMap[smoke]))
		}
		if in.TargetMergeBaseline == nil || in.TargetPreMergeBaseline == nil {
			fail("MISSING_REVERT_BASELINES", "Revert PR requires baselines[M] and baselines[M^1] to compute allowed_revert_failures")
			return res
		}
		allowedFail, allowedRem := ComputeAllowedRevertFailures(
			*in.TargetMergeBaseline,
			*in.TargetPreMergeBaseline,
			in.CurrentMainBaseline,
			in.TargetPRWasShape,
			in.TargetPRAddedCases,
		)
		res.Details = map[string]any{
			"allowed_revert_failures": allowedFail,
			"allowed_removed_cases":   allowedRem,
		}

	default:
		fail("INVALID_PR_KIND", fmt.Sprintf("unsupported PR kind %q", in.PRKind))
	}

	return res
}

// RunNegativeSkipSelfTest verifies that evalNoRegressions deterministically fails when a
// required manifest case is skipped or omitted.
func RunNegativeSkipSelfTest() bool {
	probe := CheckInput{
		PRKind: ledger.PRKindBuild,
		MainManifest: Manifest{
			SuiteRev: "selftest",
			Cases: []ManifestCase{
				{ID: "T-self-1", Clause: "C-01"},
				{ID: "T-self-2", Clause: "C-02"},
			},
		},
		CurrentMainBaseline: Baseline{
			CommitSHA: "base",
			Results: map[string]string{
				"T-self-1": StatusPass,
				"T-self-2": StatusPass,
			},
		},
		PRTestRuns: []TestExecutionRecord{
			{ID: "T-self-1", Status: StatusPass},
			{ID: "T-self-2", Status: "skip"},
		},
	}
	skipRes := evalNoRegressions(probe)

	probeMissing := probe
	probeMissing.PRTestRuns = []TestExecutionRecord{
		{ID: "T-self-1", Status: StatusPass},
	}
	missRes := evalNoRegressions(probeMissing)

	return skipRes.Status == StatusFail && missRes.Status == StatusFail
}

func evalNoRegressions(in CheckInput) CheckResult {
	res := CheckResult{Name: CheckNoRegressions, Status: StatusPass}
	fail := func(code, msg string) {
		res.Status = StatusFail
		if res.Code == "" {
			res.Code = code
		}
		res.Reasons = append(res.Reasons, msg)
	}

	runMap, dups := indexPRRuns(in.PRTestRuns)
	if len(dups) > 0 {
		fail("DUPLICATE_TEST_RESULTS", fmt.Sprintf("duplicate test executions reported: %s", strings.Join(dups, ", ")))
	}

	allowedFailSet := make(map[string]struct{})
	allowedRemovedSet := make(map[string]struct{})
	if ledger.IsRevertKind(in.PRKind) {
		if in.TargetMergeBaseline == nil || in.TargetPreMergeBaseline == nil {
			fail("MISSING_REVERT_BASELINES", "Revert PR requires baselines[M] and baselines[M^1]")
			return res
		}
		allowedFail, allowedRem := ComputeAllowedRevertFailures(
			*in.TargetMergeBaseline,
			*in.TargetPreMergeBaseline,
			in.CurrentMainBaseline,
			in.TargetPRWasShape,
			in.TargetPRAddedCases,
		)
		for _, id := range allowedFail {
			allowedFailSet[id] = struct{}{}
		}
		for _, id := range allowedRem {
			allowedRemovedSet[id] = struct{}{}
		}
		res.Details = map[string]any{
			"allowed_revert_failures": allowedFail,
			"allowed_removed_cases":   allowedRem,
		}
	}

	var missingCases []string
	var skippedCases []string
	var regressedCases []string

	// Build full case list from MainManifest.Cases (or fallback to CurrentMainBaseline.Results keys if MainManifest empty).
	expectedIDs := make([]string, 0, len(in.MainManifest.Cases))
	if len(in.MainManifest.Cases) > 0 {
		for _, mc := range in.MainManifest.Cases {
			expectedIDs = append(expectedIDs, mc.ID)
		}
	} else {
		for id := range in.CurrentMainBaseline.Results {
			expectedIDs = append(expectedIDs, id)
		}
		sort.Strings(expectedIDs)
	}

	for _, caseID := range expectedIDs {
		if _, removedByShapeRevert := allowedRemovedSet[caseID]; removedByShapeRevert {
			continue
		}
		st, ran := runMap[caseID]
		if !ran {
			missingCases = append(missingCases, caseID)
			continue
		}
		if st != StatusPass && st != StatusFail {
			skippedCases = append(skippedCases, fmt.Sprintf("%s (%s)", caseID, st))
			continue
		}
		if in.CurrentMainBaseline.Results[caseID] == StatusPass && st != StatusPass {
			if _, allowed := allowedFailSet[caseID]; !allowed {
				regressedCases = append(regressedCases, caseID)
			}
		}
	}

	sort.Strings(missingCases)
	sort.Strings(skippedCases)
	sort.Strings(regressedCases)

	if len(missingCases) > 0 {
		fail("MISSING_MANIFEST_CASES", fmt.Sprintf("manifest cases missing from test run: %s", strings.Join(missingCases, ", ")))
	}
	if len(skippedCases) > 0 {
		fail("SKIPPED_MANIFEST_CASES", fmt.Sprintf("manifest cases skipped/non-terminal: %s", strings.Join(skippedCases, ", ")))
	}
	if len(regressedCases) > 0 {
		fail("REGRESSION_DETECTED", fmt.Sprintf("baseline-passing cases regressed: %s", strings.Join(regressedCases, ", ")))
	}

	return res
}

func evalSizeAndFormat(in CheckInput) CheckResult {
	res := CheckResult{Name: CheckSizeAndFormat, Status: StatusPass}
	fail := func(code, msg string) {
		res.Status = StatusFail
		if res.Code == "" {
			res.Code = code
		}
		res.Reasons = append(res.Reasons, msg)
	}

	var blockedHooks []string
	var blockedNative []string
	prodLOC := 0
	totalLOC := 0
	for _, fc := range in.ChangedFiles {
		p := cleanRelPath(fc.Path)
		base := path.Base(p)
		if fc.Status != "D" && (isBlockedHookFile(base) || isBlockedCargoConfig(p)) {
			blockedHooks = append(blockedHooks, p)
		}
		if fc.Status != "D" && IsForbiddenNativeFile(p) {
			blockedNative = append(blockedNative, p)
		}
		if isExcludedFromLOCCap(p) {
			continue
		}
		delta := fc.Additions + fc.Deletions
		totalLOC += delta
		if !isTestOrDocFile(p) {
			prodLOC += delta
		}
	}
	if len(blockedHooks) > 0 {
		sort.Strings(blockedHooks)
		fail("BLOCKED_HOOK_FILE", fmt.Sprintf("disallowed init-hook/test-override file(s): %s", strings.Join(blockedHooks, ", ")))
	}
	if len(blockedNative) > 0 {
		sort.Strings(blockedNative)
		fail("BLOCKED_NATIVE_FILE", fmt.Sprintf("disallowed native assembly/C/object file(s): %s", strings.Join(blockedNative, ", ")))
	}
	if strings.Contains(in.DiffText, "//go:linkname") {
		fail("BLOCKED_GO_LINKNAME", "diff introduces forbidden //go:linkname directive")
	}
	if strings.Contains(in.DiffText, "proc-macro") || strings.Contains(in.DiffText, "#[proc_macro") {
		fail("BLOCKED_PROC_MACRO", "diff introduces forbidden Rust proc-macro hook")
	}

	sizeWaived := ledger.IsRevertKind(in.PRKind)
	if !sizeWaived {
		switch in.PRKind {
		case ledger.PRKindBuild, ledger.PRKindBugFix, ledger.PRKindAmendment:
			if prodLOC > MaxProdLOC {
				fail("PROD_LOC_EXCEEDED", fmt.Sprintf("production LOC changed = %d exceeds cap %d", prodLOC, MaxProdLOC))
			}
			if totalLOC > MaxTotalLOC {
				fail("TOTAL_LOC_EXCEEDED", fmt.Sprintf("total LOC changed = %d exceeds cap %d", totalLOC, MaxTotalLOC))
			}
		case ledger.PRKindShape:
			if totalLOC > MaxShapeLOC {
				fail("SHAPE_LOC_EXCEEDED", fmt.Sprintf("shape LOC changed = %d exceeds cap %d", totalLOC, MaxShapeLOC))
			}
		case ledger.PRKindUpkeep:
			if totalLOC > MaxUpkeepLOC {
				fail("UPKEEP_LOC_EXCEEDED", fmt.Sprintf("upkeep LOC changed = %d exceeds cap %d", totalLOC, MaxUpkeepLOC))
			}
		}
	}

	if !in.FormatClean {
		fail("FORMAT_FAILED", "formatter check reported unformatted files")
	}
	if !in.LintClean {
		msg := "linter reported errors"
		if strings.TrimSpace(in.LintDetails) != "" {
			msg = fmt.Sprintf("linter reported errors: %s", strings.TrimSpace(in.LintDetails))
		}
		fail("LINT_FAILED", msg)
	}

	res.Details = map[string]any{
		"prod_loc":    prodLOC,
		"total_loc":   totalLOC,
		"size_waived": sizeWaived,
	}
	return res
}

// ParseGoTestJSON parses `go test -json ./...` output into TestExecutionRecords.
func ParseGoTestJSON(r io.Reader) ([]TestExecutionRecord, error) {
	type goTestEvent struct {
		Package string `json:"Package"`
		Action  string `json:"Action"`
		Test    string `json:"Test"`
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var records []TestExecutionRecord
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Test == "" {
			continue
		}
		switch ev.Action {
		case "pass", "fail", "skip":
			records = append(records, TestExecutionRecord{
				Package: ev.Package,
				ID:      ev.Test,
				Status:  ev.Action,
			})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func cleanRelPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	return path.Clean(p)
}

func cleanSafeRelPath(raw string) (string, bool) {
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return "", false
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", false
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := cleanRelPath(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func isBlockedHookFile(base string) bool {
	low := strings.ToLower(base)
	if strings.HasSuffix(low, ".pth") {
		return true
	}
	switch low {
	case "conftest.py", "build.rs", "sitecustomize.py", "usercustomize.py":
		return true
	default:
		return false
	}
}

func isBlockedCargoConfig(p string) bool {
	return p == ".cargo/config" || p == ".cargo/config.toml" || strings.HasSuffix(p, "/.cargo/config") || strings.HasSuffix(p, "/.cargo/config.toml")
}

func isDepManifest(p string) bool {
	base := path.Base(p)
	switch base {
	case "go.mod", "go.sum", "Cargo.toml", "Cargo.lock", "package.json", "package-lock.json",
		"pnpm-lock.yaml", "yarn.lock", "pyproject.toml", "requirements.txt", "poetry.lock", "uv.lock":
		return true
	default:
		return false
	}
}

func isBuildProtectedPath(p string) bool {
	if p == "spec" || strings.HasPrefix(p, "spec/") {
		return true
	}
	if p == "tests" || strings.HasPrefix(p, "tests/") {
		return true
	}
	if p == ".github" || strings.HasPrefix(p, ".github/") {
		return true
	}
	if p == ".cargo" || strings.HasPrefix(p, ".cargo/") || strings.Contains(p, "/.cargo/") {
		return true
	}
	if p == "harness" || strings.HasPrefix(p, "harness/") {
		return true
	}
	if p == "tools/ledger-cli" || strings.HasPrefix(p, "tools/ledger-cli/") || p == "tools/bootstrap-repo.sh" {
		return true
	}
	if p == "check-runner.lock" || p == "CHANGELOG.md" || isDepManifest(p) {
		return true
	}
	return false
}

func isShapeAllowedRoot(p string) bool {
	return p == "tests/manifest.json" ||
		p == "SPEC.md" ||
		p == "manifest.json" ||
		strings.HasPrefix(p, "spec/") ||
		strings.HasPrefix(p, "tests/") ||
		strings.HasPrefix(p, "cases/")
}

func isUpkeepAllowedPath(p string) bool {
	return strings.HasPrefix(p, ".github/") ||
		strings.HasPrefix(p, "harness/") ||
		strings.HasPrefix(p, "tools/") ||
		strings.HasPrefix(p, "docs/") ||
		p == "check-runner.lock" ||
		p == "SECURITY.md" ||
		p == "STEWARD.md" ||
		p == "README.md" ||
		isDepManifest(p)
}

func isExcludedFromLOCCap(p string) bool {
	base := path.Base(p)
	switch base {
	case "go.sum", "Cargo.lock", "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "poetry.lock", "uv.lock", "check-runner.lock":
		return true
	}
	return strings.HasPrefix(p, "third_party/conformance/") ||
		strings.HasPrefix(p, "tests/pinned_suite/") ||
		strings.HasPrefix(p, "changelog.d/")
}

func isTestOrDocFile(p string) bool {
	base := path.Base(p)
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, "_test.py") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, ".md") {
		return true
	}
	return strings.HasPrefix(p, "tests/") || strings.HasPrefix(p, "docs/") || strings.HasPrefix(p, "spec/")
}

func matchesAnyPattern(filePath string, patterns []string) bool {
	for _, pat := range patterns {
		if matchGlob(cleanRelPath(pat), filePath) {
			return true
		}
	}
	return false
}

func matchGlob(pattern, name string) bool {
	if pattern == "" || name == "" {
		return false
	}
	if pattern == name {
		return true
	}
	patSegs := strings.Split(pattern, "/")
	nameSegs := strings.Split(name, "/")

	pLen, nLen := len(patSegs), len(nameSegs)
	dp := make([][]bool, pLen+1)
	for i := range dp {
		dp[i] = make([]bool, nLen+1)
	}
	dp[pLen][nLen] = true
	for pi := pLen - 1; pi >= 0; pi-- {
		if patSegs[pi] == "**" {
			dp[pi][nLen] = dp[pi+1][nLen]
		}
	}

	for pi := pLen - 1; pi >= 0; pi-- {
		ps := patSegs[pi]
		for ni := nLen - 1; ni >= 0; ni-- {
			if ps == "**" {
				dp[pi][ni] = dp[pi+1][ni] || dp[pi][ni+1]
			} else {
				ok, err := path.Match(ps, nameSegs[ni])
				if err == nil && ok {
					dp[pi][ni] = dp[pi+1][ni+1]
				}
			}
		}
	}
	return dp[0][0]
}
