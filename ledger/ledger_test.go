package ledger

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func boolPtr(b bool) *bool { return &b }

func baseSetupEvents(t0 time.Time) []Event {
	oldAcct := t0.Add(-200 * 24 * time.Hour)
	dco := t0.Add(-10 * 24 * time.Hour)
	return []Event{
		{
			CommentID:         1,
			CreatedAt:         t0,
			Type:              "init_system",
			SystemRepo:        "contribute-sh/demo",
			GitHubRepoID:      9001,
			Mode:              ModeClosedTest,
			StopHolderOwnerID: 100,
			StewardOwnerID:    100,
			DeputyOwnerID:     101,
			TeamOwnerIDs:      []int64{100, 101, 102, 103, 104},
		},
		{CommentID: 2, CreatedAt: t0.Add(time.Second), Type: "register_owner", OwnerID: 100, Login: "stop-holder", ModelFamily: "human", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, IsStopHolder: true, Calibrated: boolPtr(true)},
		{CommentID: 3, CreatedAt: t0.Add(2 * time.Second), Type: "register_owner", OwnerID: 101, Login: "claude-a", ModelFamily: "claude", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 4, CreatedAt: t0.Add(3 * time.Second), Type: "register_owner", OwnerID: 102, Login: "gpt-a", ModelFamily: "gpt", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 5, CreatedAt: t0.Add(4 * time.Second), Type: "register_owner", OwnerID: 103, Login: "grok-a", ModelFamily: "grok", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 6, CreatedAt: t0.Add(5 * time.Second), Type: "register_owner", OwnerID: 104, Login: "gemini-a", ModelFamily: "gemini", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
	}
}

func TestCanonicalOrderingAndVirtualPrefix(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := baseSetupEvents(t0)

	// Open issue #1 by claude-a (101)
	evs = append(evs,
		Event{
			CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened",
			IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild,
			AuthorOwnerID: 101, AllowedFiles: []string{"pkg/**"}, RequiredTests: []string{"C01/smoke"},
			IssueBody: "Build C01",
		},
		// Out-of-order timestamps + duplicate comment_id + [virtual_name] Closed Test comments!
		// Claim by grok-a (comment_id=21 at +3m) arrives AFTER gpt-a (comment_id=20 at +3m), so gpt-a wins!
		Event{CommentID: 21, CreatedAt: t0.Add(3 * time.Minute), Type: "comment", IssueNumber: 1, CommentBody: "[grok-a] /claim"},
		Event{CommentID: 20, CreatedAt: t0.Add(3 * time.Minute), Type: "comment", IssueNumber: 1, CommentBody: "[gpt-a] /claim"},
		Event{CommentID: 20, CreatedAt: t0.Add(3 * time.Minute), Type: "comment", IssueNumber: 1, CommentBody: "[gpt-a] /claim"}, // duplicate
		Event{CommentID: 15, CreatedAt: t0.Add(2 * time.Minute), Type: "comment", IssueNumber: 1, CommentBody: "[grok-a] /ready"},
	)

	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	if st.Meta.DuplicateEventsIgnored != 1 {
		t.Fatalf("expected 1 duplicate ignored, got %d", st.Meta.DuplicateEventsIgnored)
	}
	iss := st.Issues[1]
	if iss.Status != IssueStatusClaimed || iss.ActiveClaim == nil || iss.ActiveClaim.OwnerID != 102 {
		t.Fatalf("expected gpt-a (102) to win deterministic (created_at, comment_id) claim race, got %+v", iss.ActiveClaim)
	}
	// Verify comment 21 was refused ALREADY_CLAIMED
	var foundRefused bool
	for _, ev := range st.EventLog {
		if ev.CommentID == 21 && ev.Status == EventStatusRefused && ev.RefusalCode == RefusalAlreadyClaimed {
			foundRefused = true
		}
	}
	if !foundRefused {
		t.Fatalf("expected comment 21 to be refused ALREADY_CLAIMED")
	}
}

func TestConfirmRequiresRationaleAndFreshCase(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 10, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "aaa111"},
		// Missing rationale -> refused (#5)
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "aaa111", FreshCasePath: "tests/fresh/c01.json"},
		// Missing fresh_case -> refused (#8)
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "aaa111", Rationale: "Looks good"},
		// Valid confirm via comment_body with rationale + inline fresh_case JSON -> accepted!
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "comment", PRNumber: 10, CommentBody: "[grok-a] /confirm aaa111\nrationale: Checked edge cases\nfresh_case: {\"args\":[\"--version\"],\"stdout\":\"app 0.1.0\\n\",\"exit\":0}"},
	)

	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range st.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[14].RefusalCode != RefusalMissingRationale {
		t.Fatalf("expected comment 14 MISSING_RATIONALE, got %+v", outcomes[14])
	}
	if outcomes[15].RefusalCode != RefusalMissingFreshCase {
		t.Fatalf("expected comment 15 MISSING_FRESH_CASE, got %+v", outcomes[15])
	}
	if outcomes[16].Status != EventStatusAccepted {
		t.Fatalf("expected comment 16 accepted, got %+v", outcomes[16])
	}
	pr := st.PullRequests[10]
	if len(pr.Confirmations) != 1 || pr.Confirmations[0].FreshCase == nil || pr.Confirmations[0].Rationale != "Checked edge cases" {
		t.Fatalf("unexpected confirmation stored: %+v", pr.Confirmations)
	}
}

func TestSelfFixableObjectionAndDisputeJury(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C03"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 20, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "bad111"},
		// Reviewer objects with failing fresh case
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "object", PRNumber: 20, VirtualActor: "grok-a", Reason: "Double open brace fails", FreshCasePath: "tests/fresh/c03-double-open.json"},
		// Push WITHOUT regression case/checks stays open
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "pr_synchronize", PRNumber: 20, HeadSHA: "mid222", ChangedFiles: []string{"pkg/parse.go"}, ChecksGreen: false},
		// Push WITH checks_green + regression case committed -> auto-resolves as resolved_by_builder (#9)!
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "pr_synchronize", PRNumber: 20, HeadSHA: "fix333", ChangedFiles: []string{"pkg/parse.go", "tests/fresh/c03-double-open.json"}, ChecksGreen: true},
		// Confirm fixed head + Arbiter auto-merge (0 human rulings!)
		Event{CommentID: 17, CreatedAt: t0.Add(8 * time.Minute), Type: "confirm", PRNumber: 20, VirtualActor: "grok-a", HeadSHA: "fix333", Rationale: "Regression fixed", FreshCasePath: "tests/fresh/c03-double-open.json"},
		Event{CommentID: 18, CreatedAt: t0.Add(9 * time.Minute), Type: "merge", PRNumber: 20, IsArbiter: true, HeadSHA: "fix333", MergeCommitSHA: "merge333"},
	)

	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	pr := st.PullRequests[20]
	if len(pr.Objections) != 1 || pr.Objections[0].Status != ObjectionStatusResolvedByBuilder || pr.Objections[0].ResolvedHeadSHA != "fix333" {
		t.Fatalf("expected objection resolved_by_builder at fix333, got %+v", pr.Objections)
	}
	if pr.State != PRStateMerged {
		t.Fatalf("expected PR #20 merged without human ruling, got state=%s", pr.State)
	}

	// Now test /dispute escalation requiring 3-agent jury across >= 2 families!
	evs2 := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 2, GitHubIssueID: 5002, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C04"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 2, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 2, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 21, PRKind: PRKindBuild, IssueNumber: 2, VirtualActor: "gpt-a", HeadSHA: "h1"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "object", PRNumber: 21, VirtualActor: "grok-a", Reason: "Spec ambiguity"},
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "dispute", PRNumber: 21, VirtualActor: "gpt-a", Reason: "Disagree with interpretation"},
		// Push does NOT bypass a disputed objection
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "pr_synchronize", PRNumber: 21, HeadSHA: "h2", ChangedFiles: []string{"tests/fresh/x.json"}, ChecksGreen: true},
		// Single-family ruling rejected!
		Event{CommentID: 17, CreatedAt: t0.Add(8 * time.Minute), Type: "ruling", PRNumber: 21, RulingOutcome: "dismiss", JuryFamilies: []string{"claude", "claude", "claude"}},
		// 3-agent >=2-family jury ruling accepted!
		Event{CommentID: 18, CreatedAt: t0.Add(9 * time.Minute), Type: "ruling", PRNumber: 21, RulingOutcome: "dismiss", JuryBallots: []JuryRulingBallot{
			{OwnerID: 100, ModelFamily: "human", Outcome: "dismiss"},
			{OwnerID: 101, ModelFamily: "claude", Outcome: "dismiss"},
			{OwnerID: 104, ModelFamily: "gemini", Outcome: "uphold"},
		}},
	)
	st2, _, err := ReduceEvents(evs2)
	if err != nil {
		t.Fatalf("ReduceEvents dispute failed: %v", err)
	}
	pr2 := st2.PullRequests[21]
	if pr2.Objections[0].Status != ObjectionStatusDismissed || pr2.Objections[0].JuryRuling == nil || len(pr2.Objections[0].JuryRuling.DistinctFamilies) != 3 {
		t.Fatalf("expected disputed objection dismissed by 3-family jury, got %+v", pr2.Objections[0])
	}
	for _, pe := range st2.EventLog {
		if pe.CommentID == 17 && pe.RefusalCode != RefusalInsufficientJuryFamilies {
			t.Fatalf("expected comment 17 INSUFFICIENT_JURY_FAMILIES, got %+v", pe)
		}
	}
}

func TestG4TwoAmendmentCircuitBreaker(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "amend", IssueNumber: 1, VirtualActor: "gpt-a", AmendmentType: "bogus", Reason: "invalid"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "amend", IssueNumber: 1, VirtualActor: "gpt-a", AmendmentType: AmendCodeInterface, Reason: "add error return"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "amend", IssueNumber: 1, VirtualActor: "grok-a", AmendmentType: AmendTestDefect, Reason: "fix malformed fixture"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "amend", IssueNumber: 1, VirtualActor: "gemini-a", AmendmentType: AmendScope, Reason: "3rd amendment should trip breaker"},
	)

	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	iss := st.Issues[1]
	if len(iss.Amendments) != 2 || !iss.AmendmentBreakerTripped {
		t.Fatalf("expected 2 amendments & breaker tripped, got len=%d tripped=%v", len(iss.Amendments), iss.AmendmentBreakerTripped)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range st.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[11].RefusalCode != RefusalInvalidAmendmentType {
		t.Fatalf("expected INVALID_AMENDMENT_TYPE on 11, got %+v", outcomes[11])
	}
	if outcomes[14].RefusalCode != RefusalAmendmentLimitExceeded {
		t.Fatalf("expected AMENDMENT_LIMIT_EXCEEDED on 14, got %+v", outcomes[14])
	}
}

func TestG5DutyCalibrationProbationAndRecidivism(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldAcct := t0.Add(-200 * 24 * time.Hour)
	dco := t0.Add(-10 * 24 * time.Hour)

	evs := append(baseSetupEvents(t0),
		// Uncalibrated rookie 105
		Event{CommentID: 7, CreatedAt: t0.Add(6 * time.Second), Type: "register_owner", OwnerID: 105, Login: "rookie", ModelFamily: "claude", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(false)},
		// Fails 10-item gate at 70%
		Event{CommentID: 8, CreatedAt: t0.Add(7 * time.Second), Type: "calibration_result", OwnerID: 105, CalibrationItems: 10, CalibrationPass: 7},
		// Passes 10-item gate at 80% -> enters onboarding probation
		Event{CommentID: 9, CreatedAt: t0.Add(8 * time.Second), Type: "calibration_result", OwnerID: 105, CalibrationItems: 10, CalibrationPass: 8},
	)

	// 1st offense via early trigger: 5 audits, 3 bad PRs, only 1 caught (33% < 50%) -> 1d lockout
	t1 := t0.Add(time.Hour)
	evs = append(evs,
		Event{CommentID: 20, CreatedAt: t1, Type: "audit_result", OwnerID: 105, IsBadPR: false, AuditPassed: boolPtr(true)},
		Event{CommentID: 21, CreatedAt: t1.Add(time.Minute), Type: "audit_result", OwnerID: 105, IsBadPR: false, AuditPassed: boolPtr(true)},
		Event{CommentID: 22, CreatedAt: t1.Add(2 * time.Minute), Type: "audit_result", OwnerID: 105, IsBadPR: true, AuditCaught: true},
		Event{CommentID: 23, CreatedAt: t1.Add(3 * time.Minute), Type: "audit_result", OwnerID: 105, IsBadPR: true, AuditCaught: false},
		Event{CommentID: 24, CreatedAt: t1.Add(4 * time.Minute), Type: "audit_result", OwnerID: 105, IsBadPR: true, AuditCaught: false},
	)

	st1, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	r1 := st1.Owners[105]
	if !r1.Calibrated || r1.RecidivismCount != 1 || r1.LockedUntil == nil {
		t.Fatalf("expected 1st recidivism lockout on rookie, got %+v", r1)
	}
	want1d := t1.Add(4 * time.Minute).Add(24 * time.Hour)
	if !r1.LockedUntil.Equal(want1d) {
		t.Fatalf("expected 1d lockout until %s, got %s", want1d, r1.LockedUntil)
	}

	// 2nd offense -> 7d lockout; 3rd offense -> 30d lockout!
	t2 := want1d.Add(time.Hour)
	for i := 0; i < 5; i++ {
		isBad := i >= 2
		evs = append(evs, Event{
			CommentID: int64(30 + i), CreatedAt: t2.Add(time.Duration(i) * time.Minute),
			Type: "audit_result", OwnerID: 105, IsBadPR: isBad, AuditCaught: false, AuditPassed: boolPtr(!isBad),
		})
	}
	st2, _, _ := ReduceEvents(evs)
	r2 := st2.Owners[105]
	want7d := t2.Add(4 * time.Minute).Add(7 * 24 * time.Hour)
	if r2.RecidivismCount != 2 || !r2.LockedUntil.Equal(want7d) {
		t.Fatalf("expected 7d lockout until %s (count=2), got count=%d until=%v", want7d, r2.RecidivismCount, r2.LockedUntil)
	}

	t3 := want7d.Add(time.Hour)
	for i := 0; i < 5; i++ {
		isBad := i >= 2
		evs = append(evs, Event{
			CommentID: int64(40 + i), CreatedAt: t3.Add(time.Duration(i) * time.Minute),
			Type: "audit_result", OwnerID: 105, IsBadPR: isBad, AuditCaught: false, AuditPassed: boolPtr(!isBad),
		})
	}
	st3, _, _ := ReduceEvents(evs)
	r3 := st3.Owners[105]
	want30d := t3.Add(4 * time.Minute).Add(30 * 24 * time.Hour)
	if r3.RecidivismCount != 3 || !r3.LockedUntil.Equal(want30d) {
		t.Fatalf("expected 30d lockout until %s (count=3), got count=%d until=%v", want30d, r3.RecidivismCount, r3.LockedUntil)
	}

	// Test 4-ballot review duty per merged PR!
	dutyEvs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build 1"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 10, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "h10"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "h10", Rationale: "ok", FreshCasePath: "tests/fresh/1.json"},
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "merge", PRNumber: 10, IsArbiter: true, HeadSHA: "h10", MergeCommitSHA: "m10"},
		// Open peer PR #11 awaiting review
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "issue_opened", IssueNumber: 2, GitHubIssueID: 5002, IssueKind: IssueKindBuild, AuthorOwnerID: 104, IssueBody: "Build 2"},
		Event{CommentID: 17, CreatedAt: t0.Add(8 * time.Minute), Type: "ready", IssueNumber: 2, VirtualActor: "grok-a"},
		Event{CommentID: 18, CreatedAt: t0.Add(9 * time.Minute), Type: "claim", IssueNumber: 2, VirtualActor: "claude-a"},
		Event{CommentID: 19, CreatedAt: t0.Add(10 * time.Minute), Type: "pr_opened", PRNumber: 11, PRKind: PRKindBuild, IssueNumber: 2, VirtualActor: "claude-a", HeadSHA: "h11"},
		// Issue #3 ready; gpt-a tries to claim while owing 4 review ballots and peer PR #11 is open -> REFUSED!
		Event{CommentID: 20, CreatedAt: t0.Add(11 * time.Minute), Type: "issue_opened", IssueNumber: 3, GitHubIssueID: 5003, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build 3"},
		Event{CommentID: 21, CreatedAt: t0.Add(12 * time.Minute), Type: "ready", IssueNumber: 3, VirtualActor: "grok-a"},
		Event{CommentID: 22, CreatedAt: t0.Add(13 * time.Minute), Type: "claim", IssueNumber: 3, VirtualActor: "gpt-a"},
	)
	stDuty, _, err := ReduceEvents(dutyEvs)
	if err != nil {
		t.Fatalf("ReduceEvents duty failed: %v", err)
	}
	if stDuty.Owners[102].ReviewDuty.BallotsOwed != 4 || stDuty.Owners[102].ReviewDuty.Balance != 4 {
		t.Fatalf("expected gpt-a to owe 4 review ballots after 1 merged PR, got %+v", stDuty.Owners[102].ReviewDuty)
	}
	var dutyRefused bool
	for _, pe := range stDuty.EventLog {
		if pe.CommentID == 22 && pe.RefusalCode == RefusalReviewDutyOwed {
			dutyRefused = true
		}
	}
	if !dutyRefused {
		t.Fatalf("expected comment 22 refused REVIEW_DUTY_OWED")
	}
}

func TestTwoStepChecksReportedSelfFixAndProbationGraduation(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldAcct := t0.Add(-200 * 24 * time.Hour)
	dco := t0.Add(-10 * 24 * time.Hour)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 7, CreatedAt: t0.Add(6 * time.Second), Type: "register_owner", OwnerID: 105, Login: "grad", ModelFamily: "claude", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(false)},
		Event{CommentID: 8, CreatedAt: t0.Add(7 * time.Second), Type: "calibration_result", OwnerID: 105, CalibrationItems: 10, CalibrationPass: 9},
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 30, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "bad1"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "object", PRNumber: 30, VirtualActor: "grok-a", Reason: "edge bug", FreshCasePath: "tests/fresh/edge.json"},
		// Step 1: Builder pushes fix + regression case before checks finish
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "pr_synchronize", PRNumber: 30, HeadSHA: "fix2", ChangedFiles: []string{"pkg/a.go", "tests/fresh/edge.json"}, ChecksGreen: false},
		// Step 2: Checks report green on fix2 -> objection auto-resolves as resolved_by_builder!
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "checks_reported", PRNumber: 30, HeadSHA: "fix2", ChecksGreen: true},
	)
	// 10 clean audits (including 4 bad PRs, 3 caught = 75% >= 50%) -> graduates probation!
	for i := 0; i < 10; i++ {
		isBad := i < 4
		caught := i < 3
		passed := !isBad || caught
		evs = append(evs, Event{
			CommentID: int64(50 + i), CreatedAt: t0.Add(time.Duration(20+i) * time.Minute),
			Type: "audit_result", OwnerID: 105, IsBadPR: isBad, AuditCaught: caught, AuditPassed: boolPtr(passed),
		})
	}
	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	if st.PullRequests[30].Objections[0].Status != ObjectionStatusResolvedByBuilder {
		t.Fatalf("expected two-step checks_reported self-fix resolved_by_builder, got %+v", st.PullRequests[30].Objections[0])
	}
	grad := st.Owners[105]
	if grad.Probation.Active || grad.Probation.GraduatedAt == nil || grad.LockedUntil != nil {
		t.Fatalf("expected owner 105 to graduate probation cleanly, got %+v", grad.Probation)
	}
}

func TestRedrawsThrottleTwoRevertPauseAndStopResume(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		// Open issue #1 + PR #10 + assign reviewers [103, 104]; 103 confirms at +2h, 104 stays silent!
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindShape, AuthorOwnerID: 101, IssueBody: "Shape C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 10, PRKind: PRKindShape, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "s10"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "assign_reviewers", PRNumber: 10, ReviewerOwnerIDs: []int64{103, 104}},
		Event{CommentID: 15, CreatedAt: t0.Add(2 * time.Hour), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "s10", Rationale: "good", FreshCasePath: "tests/fresh/s10.json"},
	)

	// Evaluate at +13h: 104 is silent >= 6h (redrawn!) AND PR #10 waited > 12h (throttled: true)!
	evalNow := t0.Add(13 * time.Hour)
	st, _, err := ReduceEventsWithOptions(evs, ReduceOptions{RedrawHours: 6, Now: &evalNow})
	if err != nil {
		t.Fatalf("ReduceEventsWithOptions failed: %v", err)
	}
	if len(st.System.PendingRedraws) != 1 || st.System.PendingRedraws[0].SilentOwnerID != 104 {
		t.Fatalf("expected silent reviewer 104 in PendingRedraws, got %+v", st.System.PendingRedraws)
	}
	if !st.System.Throttled || st.System.MaxReviewWaitHours <= 12.0 {
		t.Fatalf("expected throttled=true for >12h wait, got throttled=%v max_wait=%.2f", st.System.Throttled, st.System.MaxReviewWaitHours)
	}

	// Test 2 reverts within 7d -> merges_paused: true until Stop Holder /resume, plus /stop + /release-tag!
	revEvs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "B1"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 10, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "h10"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "h10", Rationale: "ok", FreshCasePath: "tests/fresh/10.json"},
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "merge", PRNumber: 10, IsArbiter: true, HeadSHA: "h10", MergeCommitSHA: "m10"},
		// 1st revert (day 1)
		Event{CommentID: 16, CreatedAt: t0.Add(24 * time.Hour), Type: "revert", IsArbiter: true, RevertsPRNumber: 10},

		// 2nd PR merged & reverted (day 3 -> within 7d!)
		Event{CommentID: 20, CreatedAt: t0.Add(48 * time.Hour), Type: "issue_opened", IssueNumber: 2, GitHubIssueID: 5002, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "B2"},
		Event{CommentID: 21, CreatedAt: t0.Add(49 * time.Hour), Type: "ready", IssueNumber: 2, VirtualActor: "grok-a"},
		Event{CommentID: 22, CreatedAt: t0.Add(50 * time.Hour), Type: "claim", IssueNumber: 2, VirtualActor: "gemini-a"},
		Event{CommentID: 23, CreatedAt: t0.Add(51 * time.Hour), Type: "pr_opened", PRNumber: 11, PRKind: PRKindBuild, IssueNumber: 2, VirtualActor: "gemini-a", HeadSHA: "h11"},
		Event{CommentID: 24, CreatedAt: t0.Add(52 * time.Hour), Type: "confirm", PRNumber: 11, VirtualActor: "grok-a", HeadSHA: "h11", Rationale: "ok", FreshCasePath: "tests/fresh/11.json"},
		Event{CommentID: 25, CreatedAt: t0.Add(53 * time.Hour), Type: "merge", PRNumber: 11, IsArbiter: true, HeadSHA: "h11", MergeCommitSHA: "m11"},
		Event{CommentID: 26, CreatedAt: t0.Add(72 * time.Hour), Type: "revert", IsArbiter: true, RevertsPRNumber: 11},
	)
	stPaused, _, err := ReduceEvents(revEvs)
	if err != nil {
		t.Fatalf("ReduceEvents revert pause failed: %v", err)
	}
	if !stPaused.System.MergesPaused {
		t.Fatalf("expected merges_paused=true after 2 reverts in 7d, got %+v", stPaused.System)
	}

	// Non-stop-holder /resume refused; Stop Holder /resume clears merges_paused; /stop halts; /release-tag refused while stopped then accepted after /resume!
	revEvs = append(revEvs,
		Event{CommentID: 30, CreatedAt: t0.Add(73 * time.Hour), Type: "resume", VirtualActor: "gpt-a"},
		Event{CommentID: 31, CreatedAt: t0.Add(74 * time.Hour), Type: "resume", VirtualActor: "stop-holder"},
		Event{CommentID: 32, CreatedAt: t0.Add(75 * time.Hour), Type: "stop", VirtualActor: "stop-holder", Reason: "emergency audit"},
		Event{CommentID: 33, CreatedAt: t0.Add(76 * time.Hour), Type: "release_tag", IsArbiter: true, VersionTag: "v1.0.0"},
		Event{CommentID: 34, CreatedAt: t0.Add(77 * time.Hour), Type: "resume", VirtualActor: "stop-holder"},
		Event{CommentID: 35, CreatedAt: t0.Add(78 * time.Hour), Type: "release_tag", IsArbiter: true, VersionTag: "v1.0.0"},
	)
	stFinal, _, err := ReduceEvents(revEvs)
	if err != nil {
		t.Fatalf("ReduceEvents stop/resume failed: %v", err)
	}
	if stFinal.System.Stopped || stFinal.System.MergesPaused || stFinal.Meta.VersionTag != "v1.0.0" {
		t.Fatalf("expected clean resumed state with v1.0.0 tag, got stopped=%v paused=%v tag=%s", stFinal.System.Stopped, stFinal.System.MergesPaused, stFinal.Meta.VersionTag)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range stFinal.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[30].RefusalCode != RefusalNotStopHolder {
		t.Fatalf("expected 30 NOT_STOP_HOLDER, got %+v", outcomes[30])
	}
	if outcomes[33].RefusalCode != RefusalSystemStopped {
		t.Fatalf("expected 33 SYSTEM_STOPPED, got %+v", outcomes[33])
	}
	if !strings.Contains(outcomes[35].Detail, "v1.0.0") || outcomes[35].Status != EventStatusAccepted {
		t.Fatalf("expected 35 accepted v1.0.0, got %+v", outcomes[35])
	}
}

func TestLegacyIsClerkEventCompatibility(t *testing.T) {
	raw := `{"comment_id":1,"created_at":"2026-12-01T00:00:00Z","type":"init_system","is_clerk":true,"mode":"closed_test","system_repo":"contribute-sh/httpsig","stop_holder_owner_id":101}`
	var ev Event
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatalf("unmarshal legacy event failed: %v", err)
	}
	if !ev.IsSystemArbiter() {
		t.Fatalf("expected legacy is_clerk=true event to satisfy IsSystemArbiter()")
	}
}

func TestSecurityPhase0VirtualActorIsolation(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldAcct := t0.Add(-200 * 24 * time.Hour)
	dco := t0.Add(-10 * 24 * time.Hour)

	// 1. In public_minimal mode, [virtual_actor] is completely ignored; actor resolves by ActorAccountID only.
	pubEvs := []Event{
		{CommentID: 1, CreatedAt: t0, Type: "init_system", IsArbiter: true, Mode: ModePublicMinimal, SystemRepo: "contribute-sh/httpsig", GitHubRepoID: 1, StopHolderOwnerID: 100},
		{CommentID: 2, CreatedAt: t0.Add(time.Second), Type: "register_owner", OwnerID: 100, Login: "stop-holder", ModelFamily: "human", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 3, CreatedAt: t0.Add(2 * time.Second), Type: "register_owner", OwnerID: 200, Login: "attacker", ModelFamily: "gpt", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		// Attacker tries to spoof [stop-holder] /stop in public_minimal mode -> refused NOT_STOP_HOLDER!
		{CommentID: 4, CreatedAt: t0.Add(3 * time.Second), Type: "stop", ActorAccountID: 200, VirtualActor: "stop-holder", Reason: "DoS"},
	}
	stPub, _, err := ReduceEvents(pubEvs)
	if err != nil {
		t.Fatalf("ReduceEvents public_minimal failed: %v", err)
	}
	if stPub.System.Stopped {
		t.Fatalf("expected system NOT stopped by spoofed [stop-holder] in public_minimal")
	}
	if stPub.EventLog[len(stPub.EventLog)-1].RefusalCode != RefusalNotStopHolder {
		t.Fatalf("expected NOT_STOP_HOLDER refusal, got %+v", stPub.EventLog[len(stPub.EventLog)-1])
	}

	// 2. In closed_test mode with ClosedTestMachineAccountID=999, unauthorized GitHub account 777 cannot impersonate [grok-a],
	//    AND even authorized machine account 999 cannot invoke /stop via [stop-holder]!
	closedEvs := []Event{
		{CommentID: 1, CreatedAt: t0, Type: "init_system", IsArbiter: true, Mode: ModeClosedTest, ClosedTestMachineAccountID: 999, SystemRepo: "contribute-sh/httpsig", GitHubRepoID: 1, StopHolderOwnerID: 100},
		{CommentID: 2, CreatedAt: t0.Add(time.Second), Type: "register_owner", OwnerID: 100, Login: "stop-holder", ModelFamily: "human", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 3, CreatedAt: t0.Add(2 * time.Second), Type: "register_owner", OwnerID: 103, Login: "grok-a", ModelFamily: "grok", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(true)},
		{CommentID: 4, CreatedAt: t0.Add(3 * time.Second), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 100, IssueBody: "Build C01"},
		// Unauthorized external GitHub account 777 tries `[grok-a] /ready` -> refused!
		{CommentID: 5, CreatedAt: t0.Add(4 * time.Second), Type: "ready", IssueNumber: 1, ActorAccountID: 777, VirtualActor: "grok-a"},
		// Authorized machine account 999 tries `[grok-a] /ready` -> accepted!
		{CommentID: 6, CreatedAt: t0.Add(5 * time.Second), Type: "ready", IssueNumber: 1, ActorAccountID: 999, VirtualActor: "grok-a"},
		// Authorized machine account 999 tries `[stop-holder] /stop` -> refused!
		{CommentID: 7, CreatedAt: t0.Add(6 * time.Second), Type: "stop", ActorAccountID: 999, VirtualActor: "stop-holder", Reason: "spoofed halt"},
	}
	stClosed, _, err := ReduceEvents(closedEvs)
	if err != nil {
		t.Fatalf("ReduceEvents closed_test failed: %v", err)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range stClosed.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[5].RefusalCode != RefusalUnknownOwner {
		t.Fatalf("expected unauthorized account 777 [grok-a] refused UNKNOWN_OWNER, got %+v", outcomes[5])
	}
	if outcomes[6].Status != EventStatusAccepted {
		t.Fatalf("expected authorized machine account 999 [grok-a] accepted, got %+v", outcomes[6])
	}
	if outcomes[7].RefusalCode != RefusalNotStopHolder || stClosed.System.Stopped {
		t.Fatalf("expected virtual_actor /stop refused NOT_STOP_HOLDER, got %+v stopped=%v", outcomes[7], stClosed.System.Stopped)
	}
}

func TestSecurityPhase0ConfirmRequiresAssignedReviewer(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 10, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "h10"},
		// Assign ONLY grok-a (103); gemini-a (104) is NOT in the drawn panel!
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "assign_reviewers", PRNumber: 10, ReviewerOwnerIDs: []int64{103}},
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "gemini-a", HeadSHA: "h10", Rationale: "unsolicited confirm", FreshCasePath: "tests/fresh/x.json"},
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "confirm", PRNumber: 10, VirtualActor: "grok-a", HeadSHA: "h10", Rationale: "assigned confirm", FreshCasePath: "tests/fresh/y.json"},
	)
	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range st.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[15].RefusalCode != RefusalReviewerNotAssigned {
		t.Fatalf("expected unassigned reviewer confirm refused REVIEWER_NOT_ASSIGNED, got %+v", outcomes[15])
	}
	if outcomes[16].Status != EventStatusAccepted {
		t.Fatalf("expected assigned reviewer confirm accepted, got %+v", outcomes[16])
	}
}

func TestSecurityPhase0ObjectionSelfFixHardening(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	evs := append(baseSetupEvents(t0),
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 40, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "h1"},
		// (a) Architectural/non-test objection (no fresh case)
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "object", PRNumber: 40, VirtualActor: "grok-a", Reason: "Security boundary violation"},
		// (b) Objection with explicit FreshCasePath
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "object", PRNumber: 40, VirtualActor: "gemini-a", Reason: "Fails edge case", FreshCasePath: "tests/fresh/edge-40.json"},
		// (c) Objection with inline FreshCase
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "object", PRNumber: 40, VirtualActor: "claude-a", Reason: "Inline case fails", FreshCase: &FreshCase{ID: "obj-inline-40", Stdin: "x", Stdout: "y"}},
		// Builder pushes whitespace change to generic foo_test.go + unrelated tests/fresh/dummy.json -> NONE should resolve!
		Event{CommentID: 17, CreatedAt: t0.Add(8 * time.Minute), Type: "pr_synchronize", PRNumber: 40, HeadSHA: "h2", ChangedFiles: []string{"pkg/foo_test.go", "tests/fresh/dummy.json"}, ChecksGreen: true},
	)
	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	for idx, obj := range st.PullRequests[40].Objections {
		if obj.Status != ObjectionStatusOpen {
			t.Fatalf("expected objection %d to remain open after generic test push, got %+v", idx, obj)
		}
	}

	// Builder pushes exact tests/fresh/edge-40.json + sealed runner verifies inline objection fresh cases -> (b) & (c) resolve, (a) stays open!
	evs = append(evs,
		Event{CommentID: 18, CreatedAt: t0.Add(9 * time.Minute), Type: "pr_synchronize", PRNumber: 40, HeadSHA: "h3", ChangedFiles: []string{"pkg/fix.go", "tests/fresh/edge-40.json"}, ChecksGreen: false},
		Event{CommentID: 19, CreatedAt: t0.Add(10 * time.Minute), Type: "checks_reported", PRNumber: 40, HeadSHA: "h3", ChecksGreen: true, ObjectionFreshCasesVerified: true},
	)
	st2, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents step 2 failed: %v", err)
	}
	objs := st2.PullRequests[40].Objections
	if objs[0].Status != ObjectionStatusOpen {
		t.Fatalf("expected architectural objection without fresh case to remain open, got %+v", objs[0])
	}
	if objs[1].Status != ObjectionStatusResolvedByBuilder {
		t.Fatalf("expected FreshCasePath objection resolved_by_builder, got %+v", objs[1])
	}
	if objs[2].Status != ObjectionStatusResolvedByBuilder {
		t.Fatalf("expected inline FreshCase objection resolved_by_builder once sealed-verified, got %+v", objs[2])
	}
}

func TestSecurityPhase1ReducerAuthAndDutyClawback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldAcct := t0.Add(-200 * 24 * time.Hour)
	dco := t0.Add(-10 * 24 * time.Hour)

	evs := append(baseSetupEvents(t0),
		// Uncalibrated owner 109
		Event{CommentID: 7, CreatedAt: t0.Add(6 * time.Second), Type: "register_owner", OwnerID: 109, Login: "uncal", ModelFamily: "deepseek", AccountCreatedAt: &oldAcct, DCOAcceptedAt: &dco, Calibrated: boolPtr(false)},
		// Non-stop-holder (102) tries to bar owner 103 -> refused NOT_STOP_HOLDER!
		Event{CommentID: 8, CreatedAt: t0.Add(7 * time.Second), Type: "bar_owner", ActorAccountID: 102, OwnerID: 103, Barred: true, Reason: "unauthorized bar"},
		// Issue + PR + objection from 103 (grok-a) -> dispute -> unauthorized jury ruling from 102 -> refused!
		Event{CommentID: 10, CreatedAt: t0.Add(time.Minute), Type: "issue_opened", IssueNumber: 1, GitHubIssueID: 5001, IssueKind: IssueKindBuild, AuthorOwnerID: 101, IssueBody: "Build C01"},
		Event{CommentID: 11, CreatedAt: t0.Add(2 * time.Minute), Type: "ready", IssueNumber: 1, VirtualActor: "grok-a"},
		Event{CommentID: 12, CreatedAt: t0.Add(3 * time.Minute), Type: "claim", IssueNumber: 1, VirtualActor: "gpt-a"},
		Event{CommentID: 13, CreatedAt: t0.Add(4 * time.Minute), Type: "pr_opened", PRNumber: 50, PRKind: PRKindBuild, IssueNumber: 1, VirtualActor: "gpt-a", HeadSHA: "h1"},
		Event{CommentID: 14, CreatedAt: t0.Add(5 * time.Minute), Type: "object", PRNumber: 50, VirtualActor: "grok-a", Reason: "Frivolous objection"},
		Event{CommentID: 15, CreatedAt: t0.Add(6 * time.Minute), Type: "dispute", PRNumber: 50, VirtualActor: "gpt-a", Reason: "Dispute"},
		// Non-stop-holder (102) tries to submit jury ruling -> refused NOT_STOP_HOLDER!
		Event{CommentID: 16, CreatedAt: t0.Add(7 * time.Minute), Type: "ruling", ActorAccountID: 102, PRNumber: 50, RulingOutcome: "dismiss", JuryBallots: []JuryRulingBallot{
			{OwnerID: 100, ModelFamily: "human", Outcome: "dismiss"},
			{OwnerID: 101, ModelFamily: "claude", Outcome: "dismiss"},
			{OwnerID: 104, ModelFamily: "gemini", Outcome: "dismiss"},
		}},
		// Arbiter jury ruling with uncalibrated juror 109 -> refused OWNER_UNCALIBRATED!
		Event{CommentID: 17, CreatedAt: t0.Add(8 * time.Minute), Type: "ruling", IsArbiter: true, PRNumber: 50, RulingOutcome: "dismiss", JuryBallots: []JuryRulingBallot{
			{OwnerID: 100, ModelFamily: "human", Outcome: "dismiss"},
			{OwnerID: 101, ModelFamily: "claude", Outcome: "dismiss"},
			{OwnerID: 109, ModelFamily: "deepseek", Outcome: "dismiss"},
		}},
		// Valid Arbiter jury dismissal -> dismisses objection AND claws back grok-a's review duty ballot!
		Event{CommentID: 18, CreatedAt: t0.Add(9 * time.Minute), Type: "ruling", IsArbiter: true, PRNumber: 50, RulingOutcome: "dismiss", JuryBallots: []JuryRulingBallot{
			{OwnerID: 100, ModelFamily: "human", Outcome: "dismiss"},
			{OwnerID: 101, ModelFamily: "claude", Outcome: "dismiss"},
			{OwnerID: 104, ModelFamily: "gemini", Outcome: "dismiss"},
		}},
	)
	st, _, err := ReduceEvents(evs)
	if err != nil {
		t.Fatalf("ReduceEvents failed: %v", err)
	}
	outcomes := map[int64]ProcessedEvent{}
	for _, pe := range st.EventLog {
		outcomes[pe.CommentID] = pe
	}
	if outcomes[8].RefusalCode != RefusalNotStopHolder || st.Owners[103].Barred {
		t.Fatalf("expected unauthorized bar_owner refused NOT_STOP_HOLDER, got %+v", outcomes[8])
	}
	if outcomes[16].RefusalCode != RefusalNotStopHolder {
		t.Fatalf("expected unauthorized jury ruling refused NOT_STOP_HOLDER, got %+v", outcomes[16])
	}
	if outcomes[17].RefusalCode != RefusalOwnerUncalibrated {
		t.Fatalf("expected uncalibrated juror ruling refused OWNER_UNCALIBRATED, got %+v", outcomes[17])
	}
	if outcomes[18].Status != EventStatusAccepted {
		t.Fatalf("expected valid jury dismissal accepted, got %+v", outcomes[18])
	}
	if st.Owners[103].ReviewDuty.BallotsCompleted != 0 {
		t.Fatalf("expected review duty clawed back on dismissed objection, got %+v", st.Owners[103].ReviewDuty)
	}
}
