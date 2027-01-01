package checks

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribute-sh/arbiter/ledger"
)

func gitExec(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestExactRevertDeltaProtectsLaterPRB(t *testing.T) {
	// Pre-merge M^1: C01 passing; A's tests (C02) failing; B's tests (C03) failing
	preM := Baseline{CommitSHA: "m0", Results: map[string]string{"C01": "pass", "C02": "fail", "C03": "fail"}}
	// Merge M (PR #A): C01, C02 passing; C03 failing
	mergeM := Baseline{CommitSHA: "mA", Results: map[string]string{"C01": "pass", "C02": "pass", "C03": "fail"}}
	// Current main after PR #B merged: C01, C02, C03 all passing!
	curMain := Baseline{CommitSHA: "mB", Results: map[string]string{"C01": "pass", "C02": "pass", "C03": "pass"}}

	allowedFail, _ := ComputeAllowedRevertFailures(mergeM, preM, curMain, false, nil)
	if !slices.Equal(allowedFail, []string{"C02"}) {
		t.Fatalf("expected allowed_revert_failures=[C02] only (protecting PR #B's C03), got %v", allowedFail)
	}

	// Build a ledger state with revert PR #99 and test EvaluateCanMerge:
	st := ledger.NewLedgerState()
	prNum := 99
	st.PullRequests[prNum] = &ledger.PullRequest{
		Number:        prNum,
		Kind:          ledger.PRKindRevert,
		AuthorOwnerID: 0, // Automated Arbiter revert
		HeadSHA:       "rev1",
		BaseSHA:       "mB",
		State:         ledger.PRStateOpen,
	}

	// Case 1: Revert causes C02 to fail while C01 & PR #B's C03 stay green -> PASS!
	okChecks, _ := json.Marshal(ChecksPayload{
		MainManifest: &Manifest{Cases: []ManifestCase{
			{ID: "C01", Clause: "C01"}, {ID: "C02", Clause: "C02"}, {ID: "C03", Clause: "C03"},
		}},
		CurrentMainBaseline:    &curMain,
		TargetMergeBaseline:    &mergeM,
		TargetPreMergeBaseline: &preM,
		Cases:                  map[string]string{"C01": "pass", "C02": "fail", "C03": "pass"},
	})
	repOK := EvaluateCanMerge(context.Background(), CanMergeOptions{
		State: st, PRNumber: prNum, HeadSHA: "rev1", BaseSHA: "mB", ChecksData: okChecks, AllowAutoRevert: true,
	})
	if !repOK.Ready || repOK.StatusContext != "arbiter/ready" {
		t.Fatalf("expected revert preserving PR #B's C03 to be ready, got %+v", repOK)
	}

	// Case 2: Revert breaks PR #B's C03 -> REJECTED!
	badChecks, _ := json.Marshal(ChecksPayload{
		MainManifest: &Manifest{Cases: []ManifestCase{
			{ID: "C01", Clause: "C01"}, {ID: "C02", Clause: "C02"}, {ID: "C03", Clause: "C03"},
		}},
		CurrentMainBaseline:    &curMain,
		TargetMergeBaseline:    &mergeM,
		TargetPreMergeBaseline: &preM,
		Cases:                  map[string]string{"C01": "pass", "C02": "fail", "C03": "fail"},
	})
	repBad := EvaluateCanMerge(context.Background(), CanMergeOptions{
		State: st, PRNumber: prNum, HeadSHA: "rev1", BaseSHA: "mB", ChecksData: badChecks, AllowAutoRevert: true,
	})
	if repBad.Ready {
		t.Fatalf("expected revert breaking PR #B's C03 to be rejected, got %+v", repBad)
	}
}

func TestCanMergeGitProofChecksFreshAndObjections(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "b.go"), []byte("package b\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "base")

	gitExec(t, repo, "checkout", "-b", "pr1")
	_ = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc OK() int { return 1 }\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "impl")
	confirmedHead := gitExec(t, repo, "rev-parse", "HEAD")

	// Main advances on b.go
	gitExec(t, repo, "checkout", "main")
	_ = os.WriteFile(filepath.Join(repo, "b.go"), []byte("package b\nfunc Other() {}\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "main b")
	mainBase := gitExec(t, repo, "rev-parse", "HEAD")

	// Clean rebase of PR onto advanced main
	gitExec(t, repo, "checkout", "-b", "pr1-rebased", confirmedHead)
	gitExec(t, repo, "rebase", "main")
	cleanRebaseHead := gitExec(t, repo, "rev-parse", "HEAD")

	// Sneaky edit on top of rebase
	gitExec(t, repo, "checkout", "-b", "pr1-sneaky", cleanRebaseHead)
	_ = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc OK() int { return 999 }\n"), 0o644)
	gitExec(t, repo, "add", "a.go")
	gitExec(t, repo, "commit", "--amend", "-m", "sneaky rebase")
	sneakyHead := gitExec(t, repo, "rev-parse", "HEAD")

	st := ledger.NewLedgerState()
	st.PullRequests[10] = &ledger.PullRequest{
		Number:        10,
		Kind:          ledger.PRKindBuild,
		AuthorOwnerID: 101,
		HeadSHA:       confirmedHead,
		BaseSHA:       mainBase,
		State:         ledger.PRStateOpen,
		Confirmations: []ledger.Confirmation{{
			OwnerID:          102,
			ConfirmedHeadSHA: confirmedHead,
			CommentID:        50,
			Rationale:        "Verified implementation",
			FreshCasePath:    "tests/fresh/c01.json",
		}},
		Objections: []ledger.Objection{{
			CommentID:       40,
			OwnerID:         103,
			HeadSHA:         "older000",
			Reason:          "fixed earlier",
			Status:          ledger.ObjectionStatusResolvedByBuilder,
			ResolvedHeadSHA: confirmedHead,
		}},
	}

	passChecks := []byte(`{"passed":true,"summary":{"total":2,"passed":2,"failed":0,"errors":0,"skipped":0},"cases":{"C01/smoke":"pass"}}`)
	skipChecks := []byte(`{"passed":true,"skipped_count":1,"summary":{"total":2,"passed":1,"failed":0,"errors":0,"skipped":1}}`)
	passFresh := []byte(`{"passed":true,"cases":{"fresh/c01":"pass"}}`)
	failFresh := []byte(`{"passed":false,"cases":{"fresh/c01":"fail"}}`)

	// 1. Clean rebase preserves confirmation & passes -> ready=true!
	repClean := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, RepoDir: repo, PRNumber: 10, HeadSHA: cleanRebaseHead, BaseSHA: mainBase, ChecksData: passChecks, FreshData: passFresh,
	})
	if !repClean.Ready || repClean.CleanUpdateProof == nil || repClean.CleanUpdateProof.UpdateKind != "rebase" {
		t.Fatalf("expected clean rebase ready=true, got %+v", repClean)
	}

	// 2. Sneaky edit rejected!
	repSneaky := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, RepoDir: repo, PRNumber: 10, HeadSHA: sneakyHead, BaseSHA: mainBase, ChecksData: passChecks, FreshData: passFresh,
	})
	if repSneaky.Ready || !slices.Contains(repSneaky.Codes, "CLEAN_UPDATE_REJECTED") {
		t.Fatalf("expected sneaky edit rejected with CLEAN_UPDATE_REJECTED, got %+v", repSneaky)
	}

	// 3. Skipped check rejected!
	repSkip := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, RepoDir: repo, PRNumber: 10, HeadSHA: cleanRebaseHead, BaseSHA: mainBase, ChecksData: skipChecks, FreshData: passFresh,
	})
	if repSkip.Ready || !slices.Contains(repSkip.Codes, "SKIPPED_CHECK_FORBIDDEN") {
		t.Fatalf("expected skipped check rejected, got %+v", repSkip)
	}

	// 4. Failing fresh case rejected!
	repFreshFail := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, RepoDir: repo, PRNumber: 10, HeadSHA: cleanRebaseHead, BaseSHA: mainBase, ChecksData: passChecks, FreshData: failFresh,
	})
	if repFreshFail.Ready || !slices.Contains(repFreshFail.Codes, "FRESH_CASES_FAILED") {
		t.Fatalf("expected failing fresh case rejected, got %+v", repFreshFail)
	}

	// 5. Stopped system rejected!
	st.System.Stopped = true
	st.System.StoppedReason = "halt"
	repStop := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, RepoDir: repo, PRNumber: 10, HeadSHA: cleanRebaseHead, BaseSHA: mainBase, ChecksData: passChecks, FreshData: passFresh,
	})
	if repStop.Ready || !slices.Contains(repStop.Codes, ledger.RefusalSystemStopped) {
		t.Fatalf("expected stopped system rejected, got %+v", repStop)
	}
}

func TestCheckReleaseGateRejectsBadAndAcceptsClean(t *testing.T) {
	ctx := context.Background()
	for _, k := range privilegedEnvKeys {
		t.Setenv(k, "")
	}
	repo := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repo, "tests", "manifest.d"), 0o755)
	_ = os.MkdirAll(filepath.Join(repo, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "tests", "manifest.d", "C01.json"), []byte(`{"clause":"C01","required":true,"cases":["C01/smoke"]}`), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "VERSION"), []byte("0.1.0\n"), 0o644)

	// Bad binary outputs "hello 0.0.0" (#15) and README lacks Usage!
	binPath := filepath.Join(repo, "bin", "hello")
	_ = os.WriteFile(binPath, []byte("#!/bin/sh\necho 'hello 0.0.0'\n"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n\n## Build\n\nRun make build.\n"), 0o644)

	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := ledger.NewLedgerState()
	st.System.SoakStartedAt = &t0

	trials := &TrialsDocument{
		Trials: []TrialRecord{
			{TrialID: "t1", Runner: "alice", Passed: true, Unaided: true},
			{TrialID: "t2", Runner: "bob", Passed: true, Unaided: true},
		},
		Cases: map[string]string{"C01/smoke": "pass"},
	}

	// 1. Bad candidate fails for placeholder 0.0.0, version mismatch, missing README Usage, and soak < 72h!
	repBad := CheckRelease(ctx, ReleaseCheckOptions{
		RepoDir: repo, State: st, Trials: trials, SoakHours: 72, Now: t0.Add(24 * time.Hour),
	})
	if repBad.Ready {
		t.Fatalf("expected bad release candidate rejected, got %+v", repBad)
	}
	for _, wantCode := range []string{"PLACEHOLDER_BINARY_VERSION", "VERSION_MISMATCH", "README_MISSING_USAGE", "SOAK_NOT_ELAPSED"} {
		if !slices.Contains(repBad.Codes, wantCode) {
			t.Fatalf("expected code %s in %v", wantCode, repBad.Codes)
		}
	}

	// 2. Fix binary to read VERSION and add README Usage + advance clock >= 72h -> PASS!
	_ = os.WriteFile(binPath, []byte("#!/bin/sh\necho \"hello $(cat VERSION)\"\n"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n\n## Build\n\nmake build\n\n## Usage\n\n./bin/hello --version\n"), 0o644)

	repOK := CheckRelease(ctx, ReleaseCheckOptions{
		RepoDir: repo, State: st, Trials: trials, SoakHours: 72, Now: t0.Add(73 * time.Hour),
	})
	if !repOK.Ready || repOK.ProposedTag != "v0.1.0" || repOK.RequiredClausesPass != 1 || repOK.IndependentTrials != 2 {
		t.Fatalf("expected clean release candidate ready=true, got %+v", repOK)
	}

	// 3. C-1: DisableHostExec or privileged token env refuses host execution (HOST_EXEC_FORBIDDEN),
	//    while pre-captured BinaryVersionOutput from check-runner@sha256 succeeds with zero host exec!
	repNoHost := CheckRelease(ctx, ReleaseCheckOptions{
		RepoDir: repo, State: st, Trials: trials, SoakHours: 72, Now: t0.Add(73 * time.Hour), DisableHostExec: true,
	})
	if repNoHost.Ready || !slices.Contains(repNoHost.Codes, "HOST_EXEC_FORBIDDEN") {
		t.Fatalf("expected HOST_EXEC_FORBIDDEN with DisableHostExec, got %+v", repNoHost)
	}

	t.Setenv("ARBITER_TOKEN", "ghs_secret_token_must_never_run_repo_binary")
	repWithToken := CheckRelease(ctx, ReleaseCheckOptions{
		RepoDir: repo, State: st, Trials: trials, SoakHours: 72, Now: t0.Add(73 * time.Hour),
	})
	if repWithToken.Ready || !slices.Contains(repWithToken.Codes, "HOST_EXEC_FORBIDDEN") {
		t.Fatalf("expected HOST_EXEC_FORBIDDEN when ARBITER_TOKEN is set, got %+v", repWithToken)
	}

	// Sandboxed pre-captured version output succeeds even with DisableHostExec + ARBITER_TOKEN set.
	repSandboxed := CheckRelease(ctx, ReleaseCheckOptions{
		RepoDir: repo, State: st, Trials: trials, SoakHours: 72, Now: t0.Add(73 * time.Hour),
		DisableHostExec: true, BinaryVersionOutput: "hello 0.1.0",
	})
	if !repSandboxed.Ready || repSandboxed.BinaryVersionOutput != "hello 0.1.0" {
		t.Fatalf("expected sandboxed BinaryVersionOutput to succeed, got %+v", repSandboxed)
	}
}

func TestG3StubCheck(t *testing.T) {
	badStub := `package api_test
import ("errors"; "testing")
func TestStub(t *testing.T) {
	if !errors.Is(nil, ErrNotImplemented) { t.Fatal("bad") }
}
`
	goodStub := `package api_test
import "testing"
var _ func(int) int = func(x int) int { return x }
func TestStubsCompile(t *testing.T) {}
`
	vBad := CheckStubSmokeTestSource("tests/stubs_test.go", []byte(badStub), StubCheckOptions{CheckGoSafety: true})
	if len(vBad) == 0 || vBad[0].Rule != "stub_runtime_err_not_implemented" {
		t.Fatalf("expected G3 runtime ErrNotImplemented violation, got %+v", vBad)
	}
	vGood := CheckStubSmokeTestSource("tests/stubs_test.go", []byte(goodStub), StubCheckOptions{CheckGoSafety: true})
	if len(vGood) != 0 {
		t.Fatalf("expected clean compile-time stub test to pass, got %+v", vGood)
	}
}

func TestCanMergeFailClosedChecksAndFreshResults(t *testing.T) {
	ctx := context.Background()
	st := ledger.NewLedgerState()
	st.PullRequests[77] = &ledger.PullRequest{
		Number:        77,
		Kind:          ledger.PRKindBuild,
		AuthorOwnerID: 101,
		HeadSHA:       "abc123",
		BaseSHA:       "base00",
		State:         ledger.PRStateOpen,
		Confirmations: []ledger.Confirmation{{
			OwnerID:          102,
			ConfirmedHeadSHA: "abc123",
			CommentID:        90,
			Rationale:        "Verified implementation",
			FreshCasePath:    "tests/fresh/c01.json",
		}},
		Objections: []ledger.Objection{},
	}

	passFresh := []byte(`{"passed":true,"cases":{"fresh/c01":"pass"}}`)

	// (a) GitHub check_runs with a failing run -> ready=false (CHECK_RUN_FAILED)
	ghFailChecks := []byte(`{"head_sha":"abc123","check_runs":[{"name":"scope","status":"completed","conclusion":"success"},{"name":"build","status":"completed","conclusion":"failure"}]}`)
	repGHFail := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghFailChecks, FreshData: passFresh,
	})
	if repGHFail.Ready || !slices.Contains(repGHFail.Codes, "CHECK_RUN_FAILED") {
		t.Fatalf("expected failing GitHub check_run rejected with CHECK_RUN_FAILED, got %+v", repGHFail)
	}

	// (a2) GitHub check_runs with skipped / in_progress / mismatched head_sha / missing required check -> ready=false
	ghSkipChecks := []byte(`{"head_sha":"abc123","check_runs":[{"name":"scope","status":"completed","conclusion":"skipped"}]}`)
	repGHSkip := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghSkipChecks, FreshData: passFresh,
	})
	if repGHSkip.Ready || !slices.Contains(repGHSkip.Codes, "SKIPPED_CHECK_FORBIDDEN") {
		t.Fatalf("expected skipped GitHub check_run rejected, got %+v", repGHSkip)
	}

	ghInProg := []byte(`{"head_sha":"abc123","check_runs":[{"name":"build","status":"in_progress","conclusion":""}]}`)
	repGHInProg := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghInProg, FreshData: passFresh,
	})
	if repGHInProg.Ready || !slices.Contains(repGHInProg.Codes, "CHECK_RUN_INCOMPLETE") {
		t.Fatalf("expected in_progress GitHub check_run rejected, got %+v", repGHInProg)
	}

	ghBadSHA := []byte(`{"head_sha":"wrong999","check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`)
	repGHBadSHA := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghBadSHA, FreshData: passFresh,
	})
	if repGHBadSHA.Ready || !slices.Contains(repGHBadSHA.Codes, "CHECKS_HEAD_SHA_MISMATCH") {
		t.Fatalf("expected mismatched head_sha rejected, got %+v", repGHBadSHA)
	}

	ghMissingReq := []byte(`{"head_sha":"abc123","required_checks":["scope","build"],"check_runs":[{"name":"scope","status":"completed","conclusion":"success"}]}`)
	repGHMissingReq := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghMissingReq, FreshData: passFresh,
	})
	if repGHMissingReq.Ready || !slices.Contains(repGHMissingReq.Codes, "MISSING_REQUIRED_CHECK") {
		t.Fatalf("expected missing required check rejected, got %+v", repGHMissingReq)
	}

	// (b) GitHub check_runs with all passing runs + matching head_sha -> ready=true!
	ghPassChecks := []byte(`{"head_sha":"abc123","required_checks":["scope","build"],"check_runs":[{"name":"scope","status":"completed","conclusion":"success"},{"name":"build","status":"completed","conclusion":"success"}]}`)
	repGHPass := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghPassChecks, FreshData: passFresh,
	})
	if !repGHPass.Ready || repGHPass.StatusContext != "arbiter/ready" {
		t.Fatalf("expected all-passing GitHub check_runs ready=true, got %+v", repGHPass)
	}

	// (c) Unknown empty JSON `{}` (and empty check_runs `[]`) -> ready=false (UNRECOGNIZED_CHECKS_PAYLOAD / EMPTY_CHECK_RUNS)
	repEmptyObj := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: []byte(`{}`), FreshData: passFresh,
	})
	if repEmptyObj.Ready || !slices.Contains(repEmptyObj.Codes, "UNRECOGNIZED_CHECKS_PAYLOAD") {
		t.Fatalf("expected empty JSON {} rejected with UNRECOGNIZED_CHECKS_PAYLOAD, got %+v", repEmptyObj)
	}

	repEmptyRuns := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: []byte(`{"head_sha":"abc123","check_runs":[]}`), FreshData: passFresh,
	})
	if repEmptyRuns.Ready || !slices.Contains(repEmptyRuns.Codes, "EMPTY_CHECK_RUNS") {
		t.Fatalf("expected empty check_runs rejected with EMPTY_CHECK_RUNS, got %+v", repEmptyRuns)
	}

	// (d) `{"passed": true, "cases": {}}` (no summary) with fresh cases in confirmations -> ready=false (EMPTY_FRESH_RESULTS)
	repEmptyFresh := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghPassChecks, FreshData: []byte(`{"passed":true,"cases":{}}`),
	})
	if repEmptyFresh.Ready || !slices.Contains(repEmptyFresh.Codes, "EMPTY_FRESH_RESULTS") || repEmptyFresh.FreshCasesVerified {
		t.Fatalf("expected empty fresh cases {} rejected with EMPTY_FRESH_RESULTS, got %+v", repEmptyFresh)
	}

	// (d2) `{"cases": {"fresh/c01": "pass"}}` without passed=true -> ready=false (FRESH_CASES_FAILED)
	repNoPassedFlag := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghPassChecks, FreshData: []byte(`{"cases":{"fresh/c01":"pass"}}`),
	})
	if repNoPassedFlag.Ready || !slices.Contains(repNoPassedFlag.Codes, "FRESH_CASES_FAILED") {
		t.Fatalf("expected fresh-results missing passed=true rejected, got %+v", repNoPassedFlag)
	}

	// (d3) C-3: `{"passed":true,"summary":{"total":0,"passed":0,"failed":0}}` with fresh cases in confirmations -> ready=false (EMPTY_FRESH_RESULTS)
	repZeroSummary := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 77, HeadSHA: "abc123", BaseSHA: "base00", ChecksData: ghPassChecks,
		FreshData: []byte(`{"passed":true,"summary":{"total":0,"passed":0,"failed":0,"errors":0,"skipped":0},"cases":{}}`),
	})
	if repZeroSummary.Ready || !slices.Contains(repZeroSummary.Codes, "EMPTY_FRESH_RESULTS") || repZeroSummary.FreshCasesVerified {
		t.Fatalf("expected summary.total=0 fresh results rejected with EMPTY_FRESH_RESULTS, got %+v", repZeroSummary)
	}
}

func TestSecurityPhase0CanMergeAssignedPanelAndMultiFamily(t *testing.T) {
	ctx := context.Background()
	st := ledger.NewLedgerState()
	st.Owners[101] = &ledger.Owner{OwnerID: 101, Login: "author", ModelFamily: "claude", Calibrated: true}
	st.Owners[102] = &ledger.Owner{OwnerID: 102, Login: "gpt-1", ModelFamily: "gpt", Calibrated: true}
	st.Owners[103] = &ledger.Owner{OwnerID: 103, Login: "gpt-2", ModelFamily: "gpt", Calibrated: true}
	st.Owners[104] = &ledger.Owner{OwnerID: 104, Login: "grok-1", ModelFamily: "grok", Calibrated: true}

	ghPassChecks := []byte(`{"head_sha":"h1","check_runs":[{"name":"scope","status":"completed","conclusion":"success"}]}`)
	passFresh2 := []byte(`{"passed":true,"summary":{"total":2,"passed":2,"failed":0,"errors":0,"skipped":0,"fresh_total":2,"fresh_passed":2},"cases":{"f1":"pass","f2":"pass"}}`)

	// 1. Confirmation from an owner NOT in ReviewAssignments is ignored!
	st.PullRequests[80] = &ledger.PullRequest{
		Number: 80, Kind: ledger.PRKindBuild, AuthorOwnerID: 101, HeadSHA: "h1", BaseSHA: "b0", State: ledger.PRStateOpen,
		ReviewAssignments: []ledger.ReviewAssignment{{OwnerID: 104, ModelFamily: "grok"}},
		Confirmations: []ledger.Confirmation{{
			OwnerID: 102, ModelFamily: "gpt", ConfirmedHeadSHA: "h1", CommentID: 1, Rationale: "unassigned", FreshCasePath: "tests/fresh/f1.json",
		}},
	}
	repUnassigned := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 80, HeadSHA: "h1", BaseSHA: "b0", ChecksData: ghPassChecks,
		FreshData: []byte(`{"passed":true,"summary":{"total":1,"passed":1,"failed":0,"fresh_total":1,"fresh_passed":1},"cases":{"f1":"pass"}}`),
	})
	if repUnassigned.Ready || !slices.Contains(repUnassigned.Codes, ledger.RefusalReviewerNotAssigned) {
		t.Fatalf("expected unassigned reviewer confirmation ignored -> REVIEWER_NOT_ASSIGNED, got %+v", repUnassigned)
	}

	// 2. Shape PR (requires 2 confirmations) confirmed by 2 same-family owners when >=2 families exist -> INSUFFICIENT_JURY_FAMILIES!
	st.PullRequests[81] = &ledger.PullRequest{
		Number: 81, Kind: ledger.PRKindShape, AuthorOwnerID: 101, HeadSHA: "h1", BaseSHA: "b0", State: ledger.PRStateOpen,
		ReviewAssignments: []ledger.ReviewAssignment{
			{OwnerID: 102, ModelFamily: "gpt"},
			{OwnerID: 103, ModelFamily: "gpt"},
		},
		Confirmations: []ledger.Confirmation{
			{OwnerID: 102, ModelFamily: "gpt", ConfirmedHeadSHA: "h1", CommentID: 1, Rationale: "ok 1", FreshCasePath: "tests/fresh/f1.json"},
			{OwnerID: 103, ModelFamily: "gpt", ConfirmedHeadSHA: "h1", CommentID: 2, Rationale: "ok 2", FreshCasePath: "tests/fresh/f2.json"},
		},
	}
	repSameFam := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 81, HeadSHA: "h1", BaseSHA: "b0", ChecksData: ghPassChecks, FreshData: passFresh2,
	})
	if repSameFam.Ready || !slices.Contains(repSameFam.Codes, ledger.RefusalInsufficientJuryFamilies) {
		t.Fatalf("expected same-family shape confirmations rejected with INSUFFICIENT_JURY_FAMILIES, got %+v", repSameFam)
	}

	// 3. Shape PR confirmed by 2 distinct families (gpt + grok) -> ready=true!
	st.PullRequests[81].ReviewAssignments[1] = ledger.ReviewAssignment{OwnerID: 104, ModelFamily: "grok"}
	st.PullRequests[81].Confirmations[1].OwnerID = 104
	st.PullRequests[81].Confirmations[1].ModelFamily = "grok"
	repMultiFam := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 81, HeadSHA: "h1", BaseSHA: "b0", ChecksData: ghPassChecks, FreshData: passFresh2,
	})
	if !repMultiFam.Ready {
		t.Fatalf("expected multi-family shape confirmations ready=true, got %+v", repMultiFam)
	}

	// 4. When the only second-family owner (104/grok) is locked out at LastReconciledAt,
	// a legitimately drawn single-family panel (102 + 103) must NOT fail INSUFFICIENT_JURY_FAMILIES.
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	lockUntil := now.Add(24 * time.Hour)
	st.Meta.LastReconciledAt = now
	st.Owners[104].LockedUntil = &lockUntil
	st.PullRequests[82] = &ledger.PullRequest{
		Number: 82, Kind: ledger.PRKindShape, AuthorOwnerID: 101, HeadSHA: "h1", BaseSHA: "b0", State: ledger.PRStateOpen,
		ReviewAssignments: []ledger.ReviewAssignment{
			{OwnerID: 102, ModelFamily: "gpt"},
			{OwnerID: 103, ModelFamily: "gpt"},
		},
		Confirmations: []ledger.Confirmation{
			{OwnerID: 102, ModelFamily: "gpt", ConfirmedHeadSHA: "h1", CommentID: 1, Rationale: "ok 1", FreshCasePath: "tests/fresh/f1.json"},
			{OwnerID: 103, ModelFamily: "gpt", ConfirmedHeadSHA: "h1", CommentID: 2, Rationale: "ok 2", FreshCasePath: "tests/fresh/f2.json"},
		},
	}
	repLockedOutSecond := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 82, HeadSHA: "h1", BaseSHA: "b0", ChecksData: ghPassChecks, FreshData: passFresh2,
	})
	if !repLockedOutSecond.Ready {
		t.Fatalf("expected single-family panel allowed when only other family is locked out, got %+v", repLockedOutSecond)
	}

	// 5. Same when owner 104 is NOT locked out, but was redrawn for silence on this PR.
	st.Owners[104].LockedUntil = nil
	st.PullRequests[82].ReviewAssignments = append(st.PullRequests[82].ReviewAssignments, ledger.ReviewAssignment{
		OwnerID: 104, ModelFamily: "grok", Redrawn: true,
	})
	repRedrawnSecond := EvaluateCanMerge(ctx, CanMergeOptions{
		State: st, PRNumber: 82, HeadSHA: "h1", BaseSHA: "b0", ChecksData: ghPassChecks, FreshData: passFresh2,
	})
	if !repRedrawnSecond.Ready {
		t.Fatalf("expected single-family panel allowed when only other family was redrawn for silence, got %+v", repRedrawnSecond)
	}
}
