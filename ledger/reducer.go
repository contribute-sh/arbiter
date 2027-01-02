package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
)

const maxScannerLineBytes = 10 * 1024 * 1024 // 10 MiB

// ReduceOptions configures deterministic reduction timing & redraw thresholds.
type ReduceOptions struct {
	RedrawHours float64    // Default 6.0 if <= 0
	Now         *time.Time // Optional evaluation timestamp (defaults to max event created_at)
}

// CanonicalizeEvents deduplicates by immutable numeric comment_id, expands comment commands,
// and sorts strictly by (created_at ASC, comment_id ASC).
func CanonicalizeEvents(events []Event) ([]Event, int) {
	seen := make(map[int64]struct{}, len(events))
	unique := make([]Event, 0, len(events))
	dups := 0
	for _, ev := range events {
		if _, exists := seen[ev.CommentID]; exists {
			dups++
			continue
		}
		seen[ev.CommentID] = struct{}{}
		ev = ExpandCommentEvent(ev)
		ev.CreatedAt = ev.CreatedAt.UTC()
		unique = append(unique, ev)
	}

	sort.Slice(unique, func(i, j int) bool {
		if !unique[i].CreatedAt.Equal(unique[j].CreatedAt) {
			return unique[i].CreatedAt.Before(unique[j].CreatedAt)
		}
		return unique[i].CommentID < unique[j].CommentID
	})
	return unique, dups
}

// FormatCanonicalNDJSON serializes canonical events to deterministic NDJSON bytes.
func FormatCanonicalNDJSON(canonical []Event) ([]byte, error) {
	var buf bytes.Buffer
	for _, ev := range canonical {
		ev.CreatedAt = ev.CreatedAt.UTC()
		b, err := json.Marshal(ev)
		if err != nil {
			return nil, fmt.Errorf("marshal event %d: %w", ev.CommentID, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// ReduceNDJSON parses, deduplicates, canonically orders, and deterministically replays NDJSON
// into a materialized LedgerState.
func ReduceNDJSON(r io.Reader) (*LedgerState, []byte, error) {
	rawEvents, err := ParseNDJSON(r)
	if err != nil {
		return nil, nil, err
	}
	return ReduceEventsWithOptions(rawEvents, ReduceOptions{})
}

// ReduceEvents deduplicates, canonically sorts, and deterministically reduces a slice of events.
func ReduceEvents(rawEvents []Event) (*LedgerState, []byte, error) {
	return ReduceEventsWithOptions(rawEvents, ReduceOptions{})
}

// ReduceEventsWithOptions reduces events with explicit redraw threshold and evaluation timestamp.
func ReduceEventsWithOptions(rawEvents []Event, opts ReduceOptions) (*LedgerState, []byte, error) {
	canonical, dups := CanonicalizeEvents(rawEvents)
	canonBytes, err := FormatCanonicalNDJSON(canonical)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(canonBytes)
	ndjsonHash := "sha256:" + hex.EncodeToString(sum[:])

	state := NewLedgerState()
	state.Meta.NDJSONSHA256 = ndjsonHash
	state.Meta.DuplicateEventsIgnored = dups
	if opts.RedrawHours > 0 {
		state.Meta.RedrawHours = opts.RedrawHours
	}

	for _, ev := range canonical {
		state.applyEvent(ev)
		state.Meta.LastProcessedCommentID = ev.CommentID
		if ev.CreatedAt.After(state.Meta.LastReconciledAt) {
			state.Meta.LastReconciledAt = ev.CreatedAt.UTC()
		}
	}

	redrawHours := state.Meta.RedrawHours
	if opts.RedrawHours > 0 {
		redrawHours = opts.RedrawHours
		state.Meta.RedrawHours = redrawHours
	}
	if redrawHours <= 0 {
		redrawHours = DefaultRedrawHours
		state.Meta.RedrawHours = redrawHours
	}

	evalNow := state.Meta.LastReconciledAt
	if opts.Now != nil && !opts.Now.IsZero() {
		evalNow = opts.Now.UTC()
	}
	if !evalNow.IsZero() {
		EvaluateSilentRedraws(state, evalNow, redrawHours)
		EvaluateWaitThrottle(state, evalNow, ThrottleWaitThresholdHours)
		EvaluateRevertCircuitBreaker(state, evalNow)
	}
	RefreshReleaseBlockers(state)

	sortInt64s(state.Meta.TeamOwnerIDs)
	return state, canonBytes, nil
}

func (s *LedgerState) recordOutcome(ev Event, status, refusalCode, detail string) {
	s.EventLog = append(s.EventLog, ProcessedEvent{
		CommentID:   ev.CommentID,
		CreatedAt:   ev.CreatedAt.UTC(),
		Type:        ev.Type,
		Status:      status,
		RefusalCode: refusalCode,
		Detail:      detail,
	})
}

func (s *LedgerState) accept(ev Event, detail string) {
	s.recordOutcome(ev, EventStatusAccepted, "", detail)
}

func (s *LedgerState) refuse(ev Event, code, detail string) {
	s.recordOutcome(ev, EventStatusRefused, code, detail)
}

func (s *LedgerState) applyEvent(ev Event) {
	switch ev.Type {
	case "init_system":
		s.applyInitSystem(ev)
	case "register_owner":
		s.applyRegisterOwner(ev)
	case "link_machine":
		s.applyLinkMachine(ev)
	case "bar_owner":
		s.applyBarOwner(ev)
	case "calibration_result":
		s.applyCalibrationResult(ev)
	case "audit_result":
		s.applyAuditResult(ev)
	case "issue_opened":
		s.applyIssueOpened(ev)
	case "issue_edited":
		s.applyIssueEdited(ev)
	case "ready":
		s.applyReady(ev)
	case "claim":
		s.applyClaim(ev)
	case "release":
		s.applyRelease(ev)
	case "lapse":
		s.applyLapse(ev)
	case "claim_pause":
		s.applyClaimPause(ev)
	case "claim_resume":
		s.applyClaimResume(ev)
	case "amend":
		s.applyAmend(ev)
	case "pr_opened":
		s.applyPROpened(ev)
	case "assign_reviewers", "draw_reviewers":
		s.applyAssignReviewers(ev)
	case "pr_synchronize":
		s.applyPRSynchronize(ev)
	case "checks_reported":
		s.applyChecksReported(ev)
	case "confirm":
		s.applyConfirm(ev)
	case "object":
		s.applyObject(ev)
	case "dispute":
		s.applyDispute(ev)
	case "ruling":
		s.applyRuling(ev)
	case "uphold":
		ev.RulingOutcome = "uphold"
		s.applyRuling(ev)
	case "dismiss":
		ev.RulingOutcome = "dismiss"
		s.applyRuling(ev)
	case "stop":
		s.applyStop(ev)
	case "resume":
		s.applyResume(ev)
	case "merge", "pr_merged":
		s.applyMerge(ev)
	case "revert":
		s.applyRevert(ev)
	case "pr_closed":
		s.applyPRClosed(ev)
	case "release_tag", "release_tagged":
		s.applyReleaseTag(ev)
	case "shadow_llm_commit":
		s.applyShadowLLMCommit(ev)
	case "shadow_llm_reveal":
		s.applyShadowLLMReveal(ev)
	case "embargo_merge":
		s.applyEmbargoMerge(ev)
	default:
		s.refuse(ev, RefusalInvalidEvent, fmt.Sprintf("unknown event type %q", ev.Type))
	}
}

func (s *LedgerState) isStopHolder(ownerID int64) bool {
	if ownerID <= 0 {
		return false
	}
	if s.Meta.StopHolderOwnerID > 0 && ownerID == s.Meta.StopHolderOwnerID {
		return true
	}
	if o, ok := s.Owners[ownerID]; ok && o.IsStopHolder {
		return true
	}
	return s.isStewardOrDeputy(ownerID)
}

func (s *LedgerState) isStewardOrDeputy(ownerID int64) bool {
	return ownerID != 0 && (ownerID == s.Meta.StewardOwnerID || ownerID == s.Meta.DeputyOwnerID)
}

func (s *LedgerState) applyInitSystem(ev Event) {
	if ev.SystemRepo == "" || ev.GitHubRepoID <= 0 {
		s.refuse(ev, RefusalInvalidEvent, "init_system requires system_repo and positive github_repo_id")
		return
	}
	mode := ev.Mode
	if mode == "" {
		mode = ModeClosedTest
	}
	s.Meta.SystemRepo = ev.SystemRepo
	s.Meta.GitHubRepoID = ev.GitHubRepoID
	s.Meta.Mode = mode
	s.Meta.ClosedTestMachineAccountID = ev.ClosedTestMachineAccountID
	s.Meta.StopHolderOwnerID = ev.StopHolderOwnerID
	if s.Meta.StopHolderOwnerID == 0 {
		s.Meta.StopHolderOwnerID = ev.StewardOwnerID
	}
	s.Meta.StewardOwnerID = ev.StewardOwnerID
	s.Meta.DeputyOwnerID = ev.DeputyOwnerID
	s.Meta.TeamOwnerIDs = dedupSortedInt64(ev.TeamOwnerIDs)
	if ev.RedrawHours > 0 {
		s.Meta.RedrawHours = ev.RedrawHours
	}
	s.accept(ev, fmt.Sprintf("initialized %s (repo_id=%d, mode=%s)", ev.SystemRepo, ev.GitHubRepoID, mode))
}

func (s *LedgerState) applyRegisterOwner(ev Event) {
	ownerID := ev.OwnerID
	if ownerID <= 0 {
		ownerID = ev.ActorAccountID
	}
	login := ev.Login
	if login == "" {
		login = ev.ActorLogin
	}
	if ownerID <= 0 || login == "" {
		s.refuse(ev, RefusalInvalidEvent, "register_owner requires positive owner_id and login")
		return
	}
	if existingOwner, bound := s.MachineToOwner[ownerID]; bound {
		s.refuse(ev, RefusalMachineAlreadyBound, fmt.Sprintf("account %d is already linked as a machine account of owner %d", ownerID, existingOwner))
		return
	}

	var acctCreated time.Time
	if ev.AccountCreatedAt != nil && !ev.AccountCreatedAt.IsZero() {
		acctCreated = ev.AccountCreatedAt.UTC()
	} else if s.Meta.Mode == ModePublicMinimal {
		s.refuse(ev, RefusalInvalidEvent, "register_owner requires immutable account_created_at in public_minimal mode")
		return
	} else {
		acctCreated = ev.CreatedAt.UTC()
	}

	if s.Meta.Mode == ModePublicMinimal && !ev.IsTeamMember {
		minAge := time.Duration(MinAccountAgeDays) * 24 * time.Hour
		if ev.CreatedAt.Sub(acctCreated) < minAge {
			s.refuse(ev, RefusalAccountTooNew, "personal GitHub account must be at least 90 days old")
			return
		}
	}

	isTeam := ev.IsTeamMember || slices.Contains(s.Meta.TeamOwnerIDs, ownerID)
	isStopHolder := ev.IsStopHolder || (s.Meta.StopHolderOwnerID > 0 && ownerID == s.Meta.StopHolderOwnerID)
	var dcoAt *time.Time
	if ev.DCOAcceptedAt != nil && !ev.DCOAcceptedAt.IsZero() {
		t := ev.DCOAcceptedAt.UTC()
		dcoAt = &t
	} else if s.Meta.Mode == ModeClosedTest || s.Meta.Mode == "" {
		// In closed_test, allow DCO acceptance timestamp to default to registration unless public_minimal.
		if ev.DCOVersion != "" {
			t := ev.CreatedAt.UTC()
			dcoAt = &t
		}
	}

	calibrated := false
	calScore := ev.CalibrationScore
	calItems := ev.CalibrationItems
	if ev.Calibrated != nil {
		calibrated = *ev.Calibrated
	} else if calItems >= MinCalibrationItems && calScore >= MinCalibrationPassRate {
		calibrated = true
	}

	o, exists := s.Owners[ownerID]
	var candidate *Owner
	if !exists {
		var calAt *time.Time
		prob := ProbationState{WindowSize: ProbationAuditWindow, Audits: []AuditRecord{}}
		if calibrated {
			t := ev.CreatedAt.UTC()
			calAt = &t
			prob.Active = true
			prob.Reason = "onboarding"
		}
		candidate = &Owner{
			OwnerID:          ownerID,
			Login:            login,
			ModelFamily:      strings.ToLower(strings.TrimSpace(ev.ModelFamily)),
			AccountCreatedAt: acctCreated,
			DCOAcceptedAt:    dcoAt,
			DCOVersion:       ev.DCOVersion,
			IsTeamMember:     isTeam,
			IsConfirmer:      isTeam || calibrated,
			IsStopHolder:     isStopHolder,
			Calibrated:       calibrated,
			CalibrationScore: calScore,
			CalibrationItems: calItems,
			CalibratedAt:     calAt,
			Probation:        prob,
			BackerParticipation: BackerParticipation{
				PledgedAsBacker: ev.PledgedAsBacker,
			},
		}
	} else {
		candidate = o
	}

	if ev.MachineAccountID > 0 && ev.AccountLinkProof != nil {
		if errCode, msg := s.validateMachineLink(candidate, ev.MachineAccountID, ev.AccountLinkProof); errCode != "" {
			s.refuse(ev, errCode, msg)
			return
		}
	}

	if !exists {
		s.Owners[ownerID] = candidate
		o = candidate
	} else {
		o.Login = login
		if ev.ModelFamily != "" {
			o.ModelFamily = strings.ToLower(strings.TrimSpace(ev.ModelFamily))
		}
		if dcoAt != nil {
			o.DCOAcceptedAt = dcoAt
		}
		if ev.DCOVersion != "" {
			o.DCOVersion = ev.DCOVersion
		}
		if isTeam {
			o.IsTeamMember = true
			o.IsConfirmer = true
		}
		if isStopHolder {
			o.IsStopHolder = true
		}
		if ev.Calibrated != nil {
			o.Calibrated = *ev.Calibrated
			if o.Calibrated {
				o.IsConfirmer = true
				t := ev.CreatedAt.UTC()
				o.CalibratedAt = &t
			}
		}
	}

	if ev.MachineAccountID > 0 && ev.AccountLinkProof != nil {
		s.commitMachineLink(o, ev.MachineAccountID, ev.AccountLinkProof)
	}

	s.accept(ev, fmt.Sprintf("registered owner %d (%s, family=%s, calibrated=%v)", ownerID, login, o.ModelFamily, o.Calibrated))
}

func (s *LedgerState) validateMachineLink(owner *Owner, machineID int64, proof *AccountLinkProof) (string, string) {
	if proof == nil || proof.NonceSHA256 == "" || proof.VerifiedAt.IsZero() {
		return RefusalInvalidLinkProof, "2-way account_link_proof with nonce_sha256 and verified_at is required"
	}
	if proof.PersonalOwnerID != 0 && proof.PersonalOwnerID != owner.OwnerID {
		return RefusalInvalidLinkProof, "account_link_proof personal_owner_id mismatch"
	}
	if proof.MachineAccountID != 0 && proof.MachineAccountID != machineID {
		return RefusalInvalidLinkProof, "account_link_proof machine_account_id mismatch"
	}
	if machineID == owner.OwnerID {
		return RefusalInvalidLinkProof, "machine_account_id must differ from personal owner_id"
	}
	if existingOwner, taken := s.MachineToOwner[machineID]; taken && existingOwner != owner.OwnerID {
		return RefusalMachineAlreadyBound, fmt.Sprintf("machine account %d already linked to owner %d", machineID, existingOwner)
	}
	if _, isPersonal := s.Owners[machineID]; isPersonal {
		return RefusalMachineAlreadyBound, fmt.Sprintf("account %d is already registered as a personal owner", machineID)
	}
	return "", ""
}

func (s *LedgerState) commitMachineLink(owner *Owner, machineID int64, proof *AccountLinkProof) {
	mid := machineID
	cp := *proof
	cp.PersonalOwnerID = owner.OwnerID
	cp.MachineAccountID = machineID
	cp.VerifiedAt = cp.VerifiedAt.UTC()
	owner.MachineAccountID = &mid
	owner.AccountLinkProof = &cp
	s.MachineToOwner[machineID] = owner.OwnerID
}

func (s *LedgerState) applyLinkMachine(ev Event) {
	ownerID := ev.OwnerID
	if ownerID <= 0 {
		ownerID = ev.ActorAccountID
	}
	owner, ok := s.Owners[ownerID]
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("owner %d not registered", ownerID))
		return
	}
	if ev.MachineAccountID <= 0 {
		s.refuse(ev, RefusalInvalidEvent, "link_machine requires positive machine_account_id")
		return
	}
	if errCode, msg := s.validateMachineLink(owner, ev.MachineAccountID, ev.AccountLinkProof); errCode != "" {
		s.refuse(ev, errCode, msg)
		return
	}
	s.commitMachineLink(owner, ev.MachineAccountID, ev.AccountLinkProof)
	s.accept(ev, fmt.Sprintf("linked machine %d to owner %d", ev.MachineAccountID, owner.OwnerID))
}

func (s *LedgerState) applyBarOwner(ev Event) {
	if !ev.IsSystemArbiter() {
		if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
			s.refuse(ev, RefusalNotStopHolder, "bar_owner cannot be invoked via [virtual_actor] prefix")
			return
		}
		actor, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalInvalidEvent, "bar_owner requires registered Stop Holder or Arbiter actor")
			return
		}
		if !s.isStopHolder(actor.OwnerID) {
			s.refuse(ev, RefusalNotStopHolder, "only Arbiter or Stop Holder/Steward can bar or unbar owners")
			return
		}
	}
	if strings.TrimSpace(ev.Reason) == "" {
		s.refuse(ev, RefusalInvalidEvent, "bar_owner requires a public reason")
		return
	}
	owner, ok := s.Owners[ev.OwnerID]
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("owner %d not registered", ev.OwnerID))
		return
	}
	owner.Barred = ev.Barred
	owner.BarredReason = ev.Reason
	s.accept(ev, fmt.Sprintf("set barred=%v for owner %d", ev.Barred, owner.OwnerID))
}

// applyCalibrationResult enforces G5 10-item >= 80% private calibration gate and initiates onboarding probation.
func (s *LedgerState) applyCalibrationResult(ev Event) {
	ownerID := ev.OwnerID
	if ownerID <= 0 {
		if o, ok := s.ResolveEventOwner(ev); ok {
			ownerID = o.OwnerID
		}
	}
	owner, ok := s.Owners[ownerID]
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("owner %d not registered", ownerID))
		return
	}
	items := ev.CalibrationItems
	if items <= 0 {
		s.refuse(ev, RefusalInvalidEvent, "calibration_result requires positive calibration_items")
		return
	}
	score := ev.CalibrationScore
	if ev.CalibrationPass > 0 || score == 0 {
		score = float64(ev.CalibrationPass) / float64(items)
	}
	owner.CalibrationItems = items
	owner.CalibrationScore = score

	passed := items >= MinCalibrationItems && score >= MinCalibrationPassRate-1e-9
	if passed {
		t := ev.CreatedAt.UTC()
		owner.Calibrated = true
		owner.IsConfirmer = true
		owner.CalibratedAt = &t
		owner.Probation = ProbationState{
			Active:     true,
			Reason:     "onboarding",
			WindowSize: ProbationAuditWindow,
			Audits:     []AuditRecord{},
		}
		s.accept(ev, fmt.Sprintf("owner %d passed calibration (%d items, %.0f%% >= 80%%); onboarding probation active", owner.OwnerID, items, score*100))
		return
	}
	owner.Calibrated = false
	s.accept(ev, fmt.Sprintf("owner %d failed calibration (%d items, %.0f%%; requires >=%d items & >=80%%)", owner.OwnerID, items, score*100, MinCalibrationItems))
}

// applyAuditResult enforces G5 rolling onboarding/re-entry probation (50% over first 10 audits,
// early trigger at min 5 audits / 3 bad PRs with < 50% recall) and 1d/7d/30d recidivism lockouts.
func (s *LedgerState) applyAuditResult(ev Event) {
	ownerID := ev.OwnerID
	if ownerID <= 0 {
		if o, ok := s.ResolveEventOwner(ev); ok {
			ownerID = o.OwnerID
		}
	}
	owner, ok := s.Owners[ownerID]
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("owner %d not registered", ownerID))
		return
	}

	passedAudit := true
	if ev.AuditPassed != nil {
		passedAudit = *ev.AuditPassed
	} else if ev.IsBadPR {
		passedAudit = ev.AuditCaught
	}

	rec := AuditRecord{
		CommentID: ev.CommentID,
		PRNumber:  ev.PRNumber,
		IsBadPR:   ev.IsBadPR,
		Caught:    ev.AuditCaught,
		Passed:    passedAudit,
		AuditedAt: ev.CreatedAt.UTC(),
	}

	// Ensure rolling window tracks at most ProbationAuditWindow (10) recent audits.
	if owner.Probation.WindowSize <= 0 {
		owner.Probation.WindowSize = ProbationAuditWindow
	}
	owner.Probation.Audits = append(owner.Probation.Audits, rec)
	if len(owner.Probation.Audits) > owner.Probation.WindowSize {
		owner.Probation.Audits = owner.Probation.Audits[len(owner.Probation.Audits)-owner.Probation.WindowSize:]
	}

	total := len(owner.Probation.Audits)
	badTotal := 0
	badCaught := 0
	overallPassed := 0
	for _, a := range owner.Probation.Audits {
		if a.Passed {
			overallPassed++
		}
		if a.IsBadPR {
			badTotal++
			if a.Caught {
				badCaught++
			}
		}
	}
	owner.Probation.CompletedAudits = total
	owner.Probation.BadPRAudits = badTotal
	owner.Probation.BadPRCaught = badCaught
	if badTotal > 0 {
		owner.Probation.BadPRRecall = float64(badCaught) / float64(badTotal)
	} else {
		owner.Probation.BadPRRecall = 1.0
	}

	// Evaluate early trigger (min 5 audits, >=3 bad PRs, <50% bad-PR recall)
	// and full 10-audit window (<50% bad-PR recall or <50% overall accuracy).
	earlyTriggered := total >= ProbationEarlyTriggerMinAudits &&
		badTotal >= ProbationEarlyTriggerMinBadPRs &&
		float64(badCaught)/float64(badTotal) < ProbationMinRecall
	windowFailed := total >= owner.Probation.WindowSize &&
		((badTotal > 0 && float64(badCaught)/float64(badTotal) < ProbationMinRecall) ||
			float64(overallPassed)/float64(total) < ProbationMinRecall)

	if earlyTriggered || windowFailed {
		owner.RecidivismCount++
		lockDur := RecidivismLockoutDuration(owner.RecidivismCount)
		until := ev.CreatedAt.UTC().Add(lockDur)
		nowCopy := ev.CreatedAt.UTC()
		owner.LockedUntil = &until
		triggerKind := "probation_window"
		if earlyTriggered {
			triggerKind = "early_trigger"
		}
		owner.LockoutReason = fmt.Sprintf("G5 %s failure (audits=%d, bad_prs=%d, caught=%d, offense=%d, lockout=%dd)",
			triggerKind, total, badTotal, badCaught, owner.RecidivismCount, int(lockDur.Hours()/24))
		// Reset probation for re-entry once lockout expires.
		owner.Probation = ProbationState{
			Active:     true,
			Reason:     "reentry",
			WindowSize: ProbationAuditWindow,
			Audits:     []AuditRecord{},
			FailedAt:   &nowCopy,
		}
		s.accept(ev, fmt.Sprintf("owner %d failed G5 audit (%s); locked out %dd until %s",
			owner.OwnerID, triggerKind, int(lockDur.Hours()/24), until.Format(time.RFC3339)))
		return
	}

	if owner.Probation.Active && total >= owner.Probation.WindowSize {
		t := ev.CreatedAt.UTC()
		owner.Probation.Active = false
		owner.Probation.GraduatedAt = &t
		s.accept(ev, fmt.Sprintf("owner %d graduated probation (%d/%d audits, bad_pr_recall=%.0f%%)",
			owner.OwnerID, overallPassed, total, owner.Probation.BadPRRecall*100))
		return
	}

	s.accept(ev, fmt.Sprintf("recorded audit for owner %d (audits=%d, bad_prs=%d, caught=%d)",
		owner.OwnerID, total, badTotal, badCaught))
}

func resolveIssueHash(body, providedHash string) string {
	if body != "" {
		return HashIssueBody(body)
	}
	return providedHash
}

func (s *LedgerState) applyIssueOpened(ev Event) {
	if ev.IssueNumber <= 0 || ev.GitHubIssueID <= 0 {
		s.refuse(ev, RefusalInvalidEvent, "issue_opened requires positive issue_number and github_issue_id")
		return
	}
	authorID := ev.AuthorOwnerID
	if authorID <= 0 {
		if o, ok := s.ResolveEventOwner(ev); ok {
			authorID = o.OwnerID
		}
	}
	if authorID <= 0 {
		s.refuse(ev, RefusalUnknownOwner, "issue author owner is required")
		return
	}
	kind := ev.IssueKind
	if kind == "" {
		kind = IssueKindBuild
	}
	if kind != IssueKindShape && kind != IssueKindBuild && kind != IssueKindBugFix {
		s.refuse(ev, RefusalInvalidEvent, fmt.Sprintf("invalid issue_kind %q", kind))
		return
	}
	bodyHash := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash)
	if bodyHash == "" {
		s.refuse(ev, RefusalInvalidEvent, "issue_opened requires issue_body or issue_body_hash")
		return
	}
	pts := ev.Points
	if pts <= 0 {
		pts = 1
	}

	issue := &Issue{
		Number:             ev.IssueNumber,
		GitHubIssueID:      ev.GitHubIssueID,
		Kind:               kind,
		Clauses:            copyStrings(ev.Clauses),
		AuthorOwnerID:      authorID,
		TestAuthorOwnerIDs: dedupSortedInt64(ev.TestAuthorOwnerIDs),
		AllowedFiles:       copyStrings(ev.AllowedFiles),
		RequiredTests:      copyStrings(ev.RequiredTests),
		DependsOn:          copyInts(ev.DependsOn),
		Points:             pts,
		Status:             IssueStatusDraft,
		LiveIssueBodyHash:  bodyHash,
		Handbacks:          []Handback{},
		Amendments:         []Amendment{},
		IsReleaseBlocker:   ev.IsReleaseBlocker,
	}
	s.Issues[ev.IssueNumber] = issue
	s.accept(ev, fmt.Sprintf("opened issue #%d (%s, hash=%s)", ev.IssueNumber, kind, bodyHash))
}

func (s *LedgerState) revokeReadyAndVoidConfirmations(issue *Issue, reason string) {
	if issue.ReadyMark != nil {
		issue.ReadyMark.Revoked = true
		issue.ReadyMark.RevokedReason = reason
	}
	if issue.Status == IssueStatusReady {
		issue.Status = IssueStatusDraft
	}
	for _, pr := range s.PullRequests {
		if pr.State == PRStateOpen && pr.IssueNumber != nil && *pr.IssueNumber == issue.Number {
			for i := range pr.Confirmations {
				if pr.Confirmations[i].VoidedReason == "" {
					pr.Confirmations[i].VoidedReason = VoidReasonIssueEdited
				}
			}
		}
	}
}

func (s *LedgerState) applyIssueEdited(ev Event) {
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	newHash := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash)
	if newHash == "" {
		s.refuse(ev, RefusalInvalidEvent, "issue_edited requires issue_body or issue_body_hash")
		return
	}
	issue.LiveIssueBodyHash = newHash
	if ev.AllowedFiles != nil {
		issue.AllowedFiles = copyStrings(ev.AllowedFiles)
	}
	if ev.RequiredTests != nil {
		issue.RequiredTests = copyStrings(ev.RequiredTests)
	}
	if ev.Clauses != nil {
		issue.Clauses = copyStrings(ev.Clauses)
	}
	if ev.TestAuthorOwnerIDs != nil {
		issue.TestAuthorOwnerIDs = dedupSortedInt64(ev.TestAuthorOwnerIDs)
	}

	if issue.ReadyMark != nil && !issue.ReadyMark.Revoked && newHash != issue.ReadyMark.IssueBodyHash {
		s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
		s.accept(ev, fmt.Sprintf("issue #%d mutated post-/ready (%s -> %s); ready revoked and confirmations voided", issue.Number, issue.ReadyMark.IssueBodyHash, newHash))
		return
	}
	s.accept(ev, fmt.Sprintf("issue #%d edited (hash=%s)", issue.Number, newHash))
}

func (s *LedgerState) applyReady(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if owner.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot mark issues ready")
		return
	}
	if !owner.IsConfirmer && !owner.Calibrated && !owner.IsTeamMember {
		s.refuse(ev, RefusalNotAConfirmer, "only a calibrated/confirmer owner can mark an issue /ready")
		return
	}
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	if owner.OwnerID == issue.AuthorOwnerID {
		s.refuse(ev, RefusalSelfReadyForbidden, "issue author cannot mark their own issue /ready")
		return
	}
	if issue.Status != IssueStatusDraft && issue.Status != IssueStatusReopened &&
		!(issue.Status == IssueStatusClaimed && issue.ReadyMark != nil && issue.ReadyMark.Revoked) {
		s.refuse(ev, RefusalIssueNotDraftOrReopened, fmt.Sprintf("issue #%d status is %q", issue.Number, issue.Status))
		return
	}

	bodyHash := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash)
	if bodyHash == "" {
		bodyHash = issue.LiveIssueBodyHash
	}
	if bodyHash == "" {
		s.refuse(ev, RefusalInvalidEvent, "/ready requires resolvable issue_body_hash")
		return
	}
	issue.LiveIssueBodyHash = bodyHash

	nextRev := 1
	if issue.ReadyMark != nil {
		nextRev = issue.ReadyMark.IssueRevision + 1
	}
	issue.ReadyMark = &ReadyMark{
		MarkedByOwnerID: owner.OwnerID,
		CommentID:       ev.CommentID,
		IssueRevision:   nextRev,
		IssueBodyHash:   bodyHash,
		MarkedAt:        ev.CreatedAt.UTC(),
	}
	if issue.ActiveClaim == nil {
		issue.Status = IssueStatusReady
	}
	s.accept(ev, fmt.Sprintf("issue #%d marked /ready rev=%d hash=%s", issue.Number, nextRev, bodyHash))
}

func countValidConfirmations(pr *PullRequest) int {
	seen := make(map[int64]struct{})
	for _, c := range pr.Confirmations {
		if c.MatchesHead(pr.HeadSHA) {
			seen[c.OwnerID] = struct{}{}
		}
	}
	return len(seen)
}

// OpenConfirmablePeerPRs counts open PRs that ownerID is eligible to review and that still need confirmations.
func (s *LedgerState) OpenConfirmablePeerPRs(ownerID int64, asOf time.Time) int {
	owner, ok := s.Owners[ownerID]
	if !ok || owner.Barred || owner.IsLockedOutAt(asOf) || (!owner.Calibrated && !owner.IsConfirmer) {
		return 0
	}
	count := 0
	for _, pr := range s.PullRequests {
		if pr.State != PRStateOpen {
			continue
		}
		if pr.AuthorOwnerID == ownerID {
			continue
		}
		if pr.Kind == PRKindBuild || pr.Kind == PRKindBugFix {
			if pr.IssueNumber != nil {
				if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.AuthorOwnerID == ownerID {
					continue
				}
			}
		}
		req := RequiredConfirmations(pr.Kind)
		active := 0
		alreadyConfirmedByOwner := false
		for _, c := range pr.Confirmations {
			if c.MatchesHead(pr.HeadSHA) {
				active++
				if c.OwnerID == ownerID {
					alreadyConfirmedByOwner = true
				}
			}
		}
		if alreadyConfirmedByOwner || active >= req {
			continue
		}
		count++
	}
	return count
}

// RequiredConfirmations returns the confirmation quorum for a PR kind.
func RequiredConfirmations(prKind string) int {
	switch NormalizePRKind(prKind) {
	case PRKindShape, PRKindUpkeep:
		return 2
	case PRKindBuild, PRKindBugFix, PRKindRevert, PRKindAmendment:
		return 1
	default:
		return 1
	}
}

func (s *LedgerState) applyClaim(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if owner.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot claim issues")
		return
	}
	if owner.IsLockedOutAt(ev.CreatedAt) {
		s.refuse(ev, RefusalOwnerLockedOut, fmt.Sprintf("owner %d locked out until %s", owner.OwnerID, owner.LockedUntil.Format(time.RFC3339)))
		return
	}
	if s.System.Stopped {
		s.refuse(ev, RefusalSystemStopped, fmt.Sprintf("system halted by Stop Holder: %s", s.System.StoppedReason))
		return
	}
	if owner.DCOAcceptedAt == nil {
		s.refuse(ev, RefusalDCONotAccepted, "owner must accept DCO before claiming issues")
		return
	}

	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}

	if live := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash); live != "" {
		issue.LiveIssueBodyHash = live
	}

	if issue.ReadyMark != nil && (issue.ReadyMark.Revoked || issue.LiveIssueBodyHash != issue.ReadyMark.IssueBodyHash) {
		s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
		s.refuse(ev, RefusalIssueBodyMutated, fmt.Sprintf("issue #%d body hash %s != pinned /ready hash %s; /ready revoked", issue.Number, issue.LiveIssueBodyHash, issue.ReadyMark.IssueBodyHash))
		return
	}

	if issue.ActiveClaim != nil || issue.Status == IssueStatusClaimed {
		s.refuse(ev, RefusalAlreadyClaimed, fmt.Sprintf("issue #%d is already claimed", issue.Number))
		return
	}
	if issue.Status != IssueStatusReady || issue.ReadyMark == nil {
		s.refuse(ev, RefusalIssueNotReady, fmt.Sprintf("issue #%d is not ready (status=%s)", issue.Number, issue.Status))
		return
	}

	isDay2BugFix := issue.Kind == IssueKindBugFix
	if isDay2BugFix && s.Meta.ReleaseTaggedAt == nil {
		s.refuse(ev, RefusalBugFixRequiresRelease, "Day-2 bug_fix carve-out applies only after v1.0 release is tagged")
		return
	}

	if issue.Kind == IssueKindBuild || isDay2BugFix {
		if owner.OwnerID == issue.AuthorOwnerID {
			s.refuse(ev, RefusalIssueAuthorCannotBuild, "issue author cannot claim to build their own issue")
			return
		}
		testAuthors := s.EffectiveTestAuthors(issue)
		if slices.Contains(testAuthors, owner.OwnerID) {
			s.refuse(ev, RefusalTestAuthorCannotBuild, "shape/test author for this clause cannot claim to build the issue")
			return
		}
	}

	for _, depNum := range issue.DependsOn {
		dep, exists := s.Issues[depNum]
		if !exists || dep.Status != IssueStatusMerged {
			s.refuse(ev, RefusalUnmetDependencies, fmt.Sprintf("dependency issue #%d is not merged", depNum))
			return
		}
	}

	if isDay2BugFix {
		if owner.ActiveBugFixClaimIssue != nil {
			s.refuse(ev, RefusalActiveClaimLimit, fmt.Sprintf("owner %d already holds active bug_fix claim on issue #%d", owner.OwnerID, *owner.ActiveBugFixClaimIssue))
			return
		}
	} else {
		if owner.ActiveClaimIssue != nil {
			s.refuse(ev, RefusalActiveClaimLimit, fmt.Sprintf("owner %d already holds active claim on issue #%d", owner.OwnerID, *owner.ActiveClaimIssue))
			return
		}
	}

	// G5: 4 review ballots owed per merged PR — blocks new build claim if owner owes ballots AND open confirmable peer PRs exist.
	if issue.Kind == IssueKindBuild && owner.ReviewDuty.Balance > 0 {
		openPeers := s.OpenConfirmablePeerPRs(owner.OwnerID, ev.CreatedAt)
		if openPeers > 0 {
			s.refuse(ev, RefusalReviewDutyOwed, fmt.Sprintf("owner %d owes %d review ballot(s) (4 per merged PR) with %d open peer PR(s) awaiting review", owner.OwnerID, owner.ReviewDuty.Balance, openPeers))
			return
		}
	}

	issue.AttemptCount++
	ts := ev.CreatedAt.UTC()
	actorID := ev.ActorAccountID
	if actorID <= 0 {
		actorID = owner.OwnerID
	}
	issue.ActiveClaim = &ActiveClaim{
		Attempt:              issue.AttemptCount,
		OwnerID:              owner.OwnerID,
		ActorAccountID:       actorID,
		CommentID:            ev.CommentID,
		ClaimedIssueBodyHash: issue.ReadyMark.IssueBodyHash,
		IsDay2BugFixCarveOut: isDay2BugFix,
		ClaimedAt:            ts,
		LastActivityAt:       ts,
	}
	issue.Status = IssueStatusClaimed

	num := issue.Number
	if isDay2BugFix {
		owner.ActiveBugFixClaimIssue = &num
	} else {
		owner.ActiveClaimIssue = &num
		if issue.Kind == IssueKindBuild {
			owner.ConfirmationDuty.BuildClaimsTaken++
			owner.ConfirmationDuty.Recompute()
		}
	}

	s.accept(ev, fmt.Sprintf("owner %d (%s) claimed issue #%d (attempt=%d)", owner.OwnerID, owner.Login, issue.Number, issue.AttemptCount))
}

func (s *LedgerState) clearOwnerClaimSlot(owner *Owner, issue *Issue) {
	if owner == nil || issue == nil {
		return
	}
	if issue.ActiveClaim != nil && issue.ActiveClaim.IsDay2BugFixCarveOut {
		if owner.ActiveBugFixClaimIssue != nil && *owner.ActiveBugFixClaimIssue == issue.Number {
			owner.ActiveBugFixClaimIssue = nil
		}
		return
	}
	if owner.ActiveClaimIssue != nil && *owner.ActiveClaimIssue == issue.Number {
		owner.ActiveClaimIssue = nil
	}
}

func (s *LedgerState) applyRelease(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	if issue.ActiveClaim == nil {
		s.refuse(ev, RefusalNoActiveClaim, fmt.Sprintf("issue #%d has no active claim", issue.Number))
		return
	}
	if issue.ActiveClaim.OwnerID != owner.OwnerID {
		s.refuse(ev, RefusalNotClaimant, "only the active claimant can /release their claim")
		return
	}
	reason := ev.HandbackReason
	if reason == "" && ev.Reason != "" {
		reason = HandbackReason(strings.TrimSpace(strings.ToLower(ev.Reason)))
	}
	if !IsValidHandbackReason(reason) {
		s.refuse(ev, RefusalInvalidHandbackReason, fmt.Sprintf("handback reason %q not in allowed 6-value enum", reason))
		return
	}

	issue.Handbacks = append(issue.Handbacks, Handback{
		Attempt:              issue.ActiveClaim.Attempt,
		OwnerID:              owner.OwnerID,
		Reason:               reason,
		Note:                 ev.Note,
		ReleasedAt:           ev.CreatedAt.UTC(),
		CommentID:            ev.CommentID,
		ReportedTokens:       ev.ReportedTokens,
		ReportedCostUSD:      ev.ReportedCostUSD,
		ReportedHumanMinutes: ev.ReportedHumanMinutes,
	})
	s.clearOwnerClaimSlot(owner, issue)
	issue.ActiveClaim = nil
	if issue.ReadyMark != nil && !issue.ReadyMark.Revoked && issue.LiveIssueBodyHash == issue.ReadyMark.IssueBodyHash {
		issue.Status = IssueStatusReady
	} else {
		issue.Status = IssueStatusReopened
	}
	s.accept(ev, fmt.Sprintf("released issue #%d (reason=%s)", issue.Number, reason))
}

func (s *LedgerState) applyLapse(ev Event) {
	if !ev.IsSystemArbiter() {
		actor, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
			return
		}
		if !s.isStopHolder(actor.OwnerID) {
			s.refuse(ev, RefusalNotStewardOrDeputy, "only Arbiter or Stop Holder can /lapse an expired claim")
			return
		}
	}
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	if issue.ActiveClaim == nil {
		s.refuse(ev, RefusalNoActiveClaim, fmt.Sprintf("issue #%d has no active claim", issue.Number))
		return
	}

	timer := ComputeClaimTimer(issue.ActiveClaim, ev.CreatedAt)
	if !timer.Expired {
		s.refuse(ev, RefusalClaimNotExpired, fmt.Sprintf("claim not expired (paused=%v, inactivity=%s, active=%s)", timer.Paused, timer.InactivityElapsed, timer.ActiveElapsed))
		return
	}

	claimant := s.Owners[issue.ActiveClaim.OwnerID]
	issue.Handbacks = append(issue.Handbacks, Handback{
		Attempt:    issue.ActiveClaim.Attempt,
		OwnerID:    issue.ActiveClaim.OwnerID,
		Reason:     HandbackOutOfTime,
		Note:       fmt.Sprintf("lapsed: %s", timer.ExpiryReason),
		ReleasedAt: ev.CreatedAt.UTC(),
		CommentID:  ev.CommentID,
	})
	s.clearOwnerClaimSlot(claimant, issue)
	issue.ActiveClaim = nil
	if issue.ReadyMark != nil && !issue.ReadyMark.Revoked && issue.LiveIssueBodyHash == issue.ReadyMark.IssueBodyHash {
		issue.Status = IssueStatusReady
	} else {
		issue.Status = IssueStatusReopened
	}
	s.accept(ev, fmt.Sprintf("lapsed issue #%d (%s)", issue.Number, timer.ExpiryReason))
}

func (s *LedgerState) applyClaimPause(ev Event) {
	actor, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	if issue.ActiveClaim == nil {
		s.refuse(ev, RefusalNoActiveClaim, fmt.Sprintf("issue #%d has no active claim", issue.Number))
		return
	}
	if !s.isStopHolder(actor.OwnerID) && actor.OwnerID != issue.ActiveClaim.OwnerID {
		s.refuse(ev, RefusalNotStewardOrDeputy, "only Stop Holder or active claimant can pause claim timer")
		return
	}
	pauseClaim(issue.ActiveClaim, ev.CreatedAt)
	s.accept(ev, fmt.Sprintf("paused claim timer on issue #%d", issue.Number))
}

func (s *LedgerState) applyClaimResume(ev Event) {
	actor, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if !s.isStopHolder(actor.OwnerID) {
		s.refuse(ev, RefusalNotStewardOrDeputy, "only Stop Holder can resume a paused claim timer")
		return
	}
	issue, ok := s.Issues[ev.IssueNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
		return
	}
	if issue.ActiveClaim == nil {
		s.refuse(ev, RefusalNoActiveClaim, fmt.Sprintf("issue #%d has no active claim", issue.Number))
		return
	}
	resumeClaim(issue.ActiveClaim, ev.CreatedAt)
	s.accept(ev, fmt.Sprintf("resumed claim timer on issue #%d", issue.Number))
}

// applyAmend implements `/amend <code_interface|test_defect|scope>` and enforces G4's 2-amendment per-issue circuit breaker.
func (s *LedgerState) applyAmend(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if owner.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot amend issues")
		return
	}
	amendType := strings.TrimSpace(strings.ToLower(ev.AmendmentType))
	if !IsValidAmendmentType(amendType) {
		s.refuse(ev, RefusalInvalidAmendmentType, fmt.Sprintf("amendment type %q must be one of code_interface|test_defect|scope", amendType))
		return
	}
	reason := strings.TrimSpace(ev.Reason)
	if reason == "" {
		reason = strings.TrimSpace(ev.Rationale)
	}
	if reason == "" {
		s.refuse(ev, RefusalMissingRationale, "/amend requires a non-empty reason")
		return
	}

	issueNum := ev.IssueNumber
	if issueNum <= 0 && ev.PRNumber > 0 {
		if pr, exists := s.PullRequests[ev.PRNumber]; exists && pr.IssueNumber != nil {
			issueNum = *pr.IssueNumber
		}
	}
	issue, ok := s.Issues[issueNum]
	if !ok {
		s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found for /amend", issueNum))
		return
	}

	// G4: 2-amendment per-issue circuit breaker.
	if len(issue.Amendments) >= MaxAmendmentsPerIssue {
		issue.AmendmentBreakerTripped = true
		s.refuse(ev, RefusalAmendmentLimitExceeded, fmt.Sprintf("issue #%d already has %d amendments (G4 max=%d); issue must be split or rescoped", issue.Number, len(issue.Amendments), MaxAmendmentsPerIssue))
		return
	}

	issue.Amendments = append(issue.Amendments, Amendment{
		CommentID:   ev.CommentID,
		IssueNumber: issue.Number,
		PRNumber:    ev.PRNumber,
		Type:        amendType,
		Reason:      reason,
		OwnerID:     owner.OwnerID,
		CreatedAt:   ev.CreatedAt.UTC(),
	})
	if len(issue.Amendments) >= MaxAmendmentsPerIssue {
		issue.AmendmentBreakerTripped = true
	}
	s.accept(ev, fmt.Sprintf("recorded %s amendment #%d/%d on issue #%d", amendType, len(issue.Amendments), MaxAmendmentsPerIssue, issue.Number))
}

func (s *LedgerState) applyPROpened(ev Event) {
	if ev.PRNumber <= 0 || ev.HeadSHA == "" {
		s.refuse(ev, RefusalInvalidEvent, "pr_opened requires positive pr_number and head_sha")
		return
	}
	ghPRID := ev.GitHubPRID
	if ghPRID <= 0 {
		ghPRID = int64(ev.PRNumber)
	}

	kind := NormalizePRKind(ev.PRKind)
	if kind == "" {
		kind = PRKindBuild
	}

	var ownerID int64
	var actorID int64
	if ev.IsSystemArbiter() && kind == PRKindRevert {
		ownerID = 0
		actorID = 0
	} else {
		owner, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
			return
		}
		if owner.Barred {
			s.refuse(ev, RefusalOwnerBarred, "barred owner cannot open PRs")
			return
		}
		ownerID = owner.OwnerID
		actorID = ev.ActorAccountID
		if actorID <= 0 {
			actorID = owner.OwnerID
		}
	}

	openedAt := ev.CreatedAt.UTC()
	reqAt := openedAt
	pr := &PullRequest{
		Number:               ev.PRNumber,
		GitHubPRID:           ghPRID,
		Kind:                 kind,
		AuthorOwnerID:        ownerID,
		ActorAccountID:       actorID,
		Reason:               ev.Reason,
		AmendmentType:        strings.TrimSpace(strings.ToLower(ev.AmendmentType)),
		DeclaredAgent:        ev.DeclaredAgent,
		DeclaredModel:        ev.DeclaredModel,
		DeclaredModelFamily:  strings.ToLower(strings.TrimSpace(ev.DeclaredModelFamily)),
		ReportedTokens:       ev.ReportedTokens,
		ReportedCostUSD:      ev.ReportedCostUSD,
		ReportedHumanMinutes: ev.ReportedHumanMinutes,
		ChangedFiles:         copyStrings(ev.ChangedFiles),
		HeadSHA:              ev.HeadSHA,
		BaseSHA:              ev.BaseSHA,
		State:                PRStateOpen,
		OpenedAt:             openedAt,
		ReviewRequestedAt:    &reqAt,
		ReviewAssignments:    []ReviewAssignment{},
		ChecksGreen:          ev.ChecksGreen,
		Confirmations:        []Confirmation{},
		Objections:           []Objection{},
	}
	if ev.ChecksGreen {
		pr.ChecksHeadSHA = ev.HeadSHA
	}

	switch kind {
	case PRKindBuild, PRKindShape, PRKindBugFix:
		issue, exists := s.Issues[ev.IssueNumber]
		if !exists {
			s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
			return
		}
		if kind != issue.Kind {
			s.refuse(ev, RefusalPRKindIssueKindMismatch, fmt.Sprintf("PR kind %q does not match issue #%d kind %q", kind, issue.Number, issue.Kind))
			return
		}
		if live := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash); live != "" {
			issue.LiveIssueBodyHash = live
		}
		if issue.ReadyMark == nil || issue.ReadyMark.Revoked || issue.LiveIssueBodyHash != issue.ReadyMark.IssueBodyHash {
			s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
			s.refuse(ev, RefusalIssueBodyMutated, "issue body mutated post-/ready")
			return
		}
		if issue.ActiveClaim == nil || issue.ActiveClaim.OwnerID != ownerID {
			s.refuse(ev, RefusalNotClaimant, fmt.Sprintf("owner %d does not hold active claim on issue #%d", ownerID, issue.Number))
			return
		}
		if issue.ActiveClaim.ClaimedIssueBodyHash != issue.LiveIssueBodyHash {
			s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
			s.refuse(ev, RefusalIssueBodyMutated, "claimed issue_body_hash differs from live issue body")
			return
		}
		issueNum := issue.Number
		prNum := ev.PRNumber
		pr.IssueNumber = &issueNum
		pr.ClaimAttempt = issue.ActiveClaim.Attempt
		pr.IssueBodyHash = issue.ActiveClaim.ClaimedIssueBodyHash
		issue.ActiveClaim.PRNumber = &prNum
		recordClaimAuthorActivity(issue.ActiveClaim, ev.CreatedAt)
		if ev.PauseClaim {
			pauseClaim(issue.ActiveClaim, ev.CreatedAt)
		}

	case PRKindAmendment:
		if ev.AmendmentType != "" && !IsValidAmendmentType(ev.AmendmentType) {
			s.refuse(ev, RefusalInvalidAmendmentType, fmt.Sprintf("invalid amendment_type %q", ev.AmendmentType))
			return
		}
		if ev.IssueNumber > 0 {
			issue, exists := s.Issues[ev.IssueNumber]
			if !exists {
				s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", ev.IssueNumber))
				return
			}
			issueNum := issue.Number
			pr.IssueNumber = &issueNum
		}

	case PRKindUpkeep:
		if !ev.IsSystemArbiter() && !s.isStopHolder(ownerID) {
			s.refuse(ev, RefusalNotStewardOrDeputy, "only Arbiter or Stop Holder can open upkeep PRs")
			return
		}

	case PRKindRevert:
		if !ev.IsSystemArbiter() && !s.isStopHolder(ownerID) {
			s.refuse(ev, RefusalNotStewardOrDeputy, "only Arbiter or Stop Holder can open revert PRs")
			return
		}
		target, exists := s.PullRequests[ev.RevertsPRNumber]
		if !exists || target.State != PRStateMerged || target.MergeRecord == nil {
			s.refuse(ev, RefusalTargetPRNotMerged, fmt.Sprintf("revert target PR #%d is not merged", ev.RevertsPRNumber))
			return
		}
		revNum := ev.RevertsPRNumber
		pr.RevertsPRNumber = &revNum
		pr.RevertsMergeCommitSHA = target.MergeRecord.MergeCommitSHA

	default:
		s.refuse(ev, RefusalInvalidEvent, fmt.Sprintf("unknown pr_kind %q", kind))
		return
	}

	s.PullRequests[ev.PRNumber] = pr
	s.accept(ev, fmt.Sprintf("opened %s PR #%d at %s", kind, pr.Number, pr.HeadSHA))
}

func (s *LedgerState) applyAssignReviewers(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	if len(ev.ReviewerOwnerIDs) == 0 {
		s.refuse(ev, RefusalInvalidEvent, "assign_reviewers requires reviewer_owner_ids")
		return
	}
	ts := ev.CreatedAt.UTC()
	if pr.ReviewRequestedAt == nil {
		t := ts
		pr.ReviewRequestedAt = &t
	}
	existingActive := make(map[int64]bool, len(pr.ReviewAssignments))
	for _, a := range pr.ReviewAssignments {
		if !a.Redrawn {
			existingActive[a.OwnerID] = true
		}
	}
	added := 0
	for _, rid := range ev.ReviewerOwnerIDs {
		owner, exists := s.Owners[rid]
		if !exists {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("reviewer %d not registered", rid))
			return
		}
		if existingActive[owner.OwnerID] {
			continue
		}
		existingActive[owner.OwnerID] = true
		pr.ReviewAssignments = append(pr.ReviewAssignments, ReviewAssignment{
			OwnerID:     owner.OwnerID,
			Login:       owner.Login,
			ModelFamily: owner.ModelFamily,
			AssignedAt:  ts,
		})
		added++
	}
	s.accept(ev, fmt.Sprintf("assigned %d reviewer(s) to PR #%d", added, pr.Number))
}

func normalizeRepoRelPath(p string) string {
	norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "./")
	if norm == "" {
		return ""
	}
	return path.Clean(norm)
}

func isRegressionTestFile(p string) bool {
	norm := normalizeRepoRelPath(p)
	return strings.HasPrefix(norm, "tests/fresh/") ||
		strings.HasPrefix(norm, "tests/cases/") ||
		strings.HasPrefix(norm, "cases/")
}

func recordRegressionFiles(pr *PullRequest, headSHA string, ev Event) {
	var found []string
	if ev.RegressionCasePath != "" {
		if norm := normalizeRepoRelPath(ev.RegressionCasePath); norm != "" {
			found = append(found, norm)
		}
	}
	if ev.FreshCasePath != "" {
		if norm := normalizeRepoRelPath(ev.FreshCasePath); norm != "" {
			found = append(found, norm)
		}
	}
	for _, f := range ev.ChangedFiles {
		if isRegressionTestFile(f) {
			found = append(found, normalizeRepoRelPath(f))
		}
	}
	if ev.RegressionCaseCommitted && len(found) == 0 {
		found = append(found, "regression_case@"+headSHA)
	}
	if len(found) > 0 {
		if pr.RegressionHeadSHA != headSHA {
			pr.RegressionHeadSHA = headSHA
			pr.RegressionCasesCommitted = []string{}
		}
		for _, f := range found {
			if !slices.Contains(pr.RegressionCasesCommitted, f) {
				pr.RegressionCasesCommitted = append(pr.RegressionCasesCommitted, f)
			}
		}
		sort.Strings(pr.RegressionCasesCommitted)
	}
	if ev.ObjectionFreshCasesVerified && headSHA != "" {
		pr.ObjectionFreshVerifiedHeadSHA = headSHA
	}
}

// resolveBuilderFixedObjections resolves non-disputed open objections cleanly as `resolved_by_builder` (#9)
// ONLY when the builder pushes a newer head_sha != objected_head with checks green AND:
//   - the objection carried a concrete fresh case (FreshCasePath or FreshCase);
//   - if FreshCasePath was cited, that exact normalized path is committed on head_sha (or sealed-verified);
//   - if inline FreshCase was supplied without a path, sealed-runner verification passed on head_sha
//     AND a dedicated tests/fresh/ regression file was committed.
// Non-test objections (no fresh case) require objector re-confirmation or /dispute jury ruling.
func resolveBuilderFixedObjections(pr *PullRequest, ts time.Time) int {
	if !pr.ChecksGreen || pr.ChecksHeadSHA != pr.HeadSHA || !pr.HasRegressionCaseForHead(pr.HeadSHA) {
		return 0
	}
	resolved := 0
	t := ts.UTC()
	sealedVerified := pr.ObjectionFreshVerifiedHeadSHA == pr.HeadSHA
	for i := range pr.Objections {
		obj := &pr.Objections[i]
		if obj.Status != ObjectionStatusOpen || obj.Disputed || pr.HeadSHA == obj.HeadSHA {
			continue
		}
		wantPath := normalizeRepoRelPath(obj.FreshCasePath)
		hasInline := obj.FreshCase != nil
		if wantPath == "" && !hasInline {
			// Architectural/non-test objections cannot be auto-dismissed by a push alone.
			continue
		}
		if wantPath != "" {
			if !slices.Contains(pr.RegressionCasesCommitted, wantPath) && !sealedVerified {
				continue
			}
		} else if hasInline {
			if !sealedVerified {
				continue
			}
		}
		obj.Status = ObjectionStatusResolvedByBuilder
		obj.ResolvedHeadSHA = pr.HeadSHA
		obj.ResolvedAt = &t
		resolved++
	}
	return resolved
}

func (s *LedgerState) applyPRSynchronize(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	if ev.HeadSHA == "" {
		s.refuse(ev, RefusalInvalidEvent, "pr_synchronize requires head_sha")
		return
	}

	headChanged := pr.HeadSHA != ev.HeadSHA
	pr.HeadSHA = ev.HeadSHA
	if ev.BaseSHA != "" {
		pr.BaseSHA = ev.BaseSHA
	}
	if ev.ChangedFiles != nil {
		pr.ChangedFiles = copyStrings(ev.ChangedFiles)
	}
	if headChanged {
		pr.ChecksGreen = ev.ChecksGreen
		if ev.ChecksGreen {
			pr.ChecksHeadSHA = ev.HeadSHA
		} else {
			pr.ChecksHeadSHA = ""
		}
		if !ev.ObjectionFreshCasesVerified {
			pr.ObjectionFreshVerifiedHeadSHA = ""
		}
	} else if ev.ChecksGreen {
		pr.ChecksGreen = true
		pr.ChecksHeadSHA = ev.HeadSHA
	}
	recordRegressionFiles(pr, ev.HeadSHA, ev)

	if pr.IssueNumber != nil {
		if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
			recordClaimAuthorActivity(issue.ActiveClaim, ev.CreatedAt)
		}
	}

	preservedCount := 0
	voidedCount := 0
	if ev.CleanUpdateProof != nil && ev.CleanUpdateProof.Verified {
		for i := range pr.Confirmations {
			c := &pr.Confirmations[i]
			if c.VoidedReason != "" {
				continue
			}
			if c.MatchesHead(ev.CleanUpdateProof.ConfirmedHeadSHA) {
				if !slices.Contains(c.CleanUpdateHeadSHAs, ev.HeadSHA) && c.ConfirmedHeadSHA != ev.HeadSHA {
					c.CleanUpdateHeadSHAs = append(c.CleanUpdateHeadSHAs, ev.HeadSHA)
				}
				preservedCount++
			} else {
				c.VoidedReason = VoidReasonAuthorPush
				voidedCount++
			}
		}
	} else if headChanged {
		for i := range pr.Confirmations {
			if pr.Confirmations[i].VoidedReason == "" {
				pr.Confirmations[i].VoidedReason = VoidReasonAuthorPush
				voidedCount++
			}
		}
	}

	// Self-fixable objection resolution (#9): if builder pushed newer head with checks green + regression case.
	resolvedObjs := resolveBuilderFixedObjections(pr, ev.CreatedAt)
	if resolvedObjs > 0 && pr.IssueNumber != nil {
		if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
			resumeClaim(issue.ActiveClaim, ev.CreatedAt)
		}
	}

	s.accept(ev, fmt.Sprintf("synchronized PR #%d -> %s (preserved=%d, voided=%d, objections_resolved_by_builder=%d)",
		pr.Number, ev.HeadSHA, preservedCount, voidedCount, resolvedObjs))
}

func (s *LedgerState) applyChecksReported(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	head := ev.HeadSHA
	if head == "" {
		head = pr.HeadSHA
	}
	if head != pr.HeadSHA {
		s.refuse(ev, RefusalHeadSHAMismatch, fmt.Sprintf("checks head %s != PR head %s", head, pr.HeadSHA))
		return
	}
	pr.ChecksGreen = ev.ChecksGreen
	pr.ChecksHeadSHA = head
	recordRegressionFiles(pr, head, ev)

	resolvedObjs := resolveBuilderFixedObjections(pr, ev.CreatedAt)
	if resolvedObjs > 0 && pr.IssueNumber != nil {
		if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
			resumeClaim(issue.ActiveClaim, ev.CreatedAt)
		}
	}
	s.accept(ev, fmt.Sprintf("recorded checks_green=%v for PR #%d at %s (objections_resolved_by_builder=%d)",
		ev.ChecksGreen, pr.Number, head, resolvedObjs))
}

func markReviewerResponded(pr *PullRequest, ownerID int64, ts time.Time) {
	t := ts.UTC()
	for i := range pr.ReviewAssignments {
		if pr.ReviewAssignments[i].OwnerID == ownerID && pr.ReviewAssignments[i].RespondedAt == nil {
			pr.ReviewAssignments[i].RespondedAt = &t
		}
	}
}

func creditReviewBallotOnce(owner *Owner, prNumber int) {
	if slices.Contains(owner.ReviewDuty.CreditedPRs, prNumber) {
		return
	}
	owner.ReviewDuty.CreditedPRs = append(owner.ReviewDuty.CreditedPRs, prNumber)
	sort.Ints(owner.ReviewDuty.CreditedPRs)
	owner.ReviewDuty.BallotsCompleted++
	owner.ReviewDuty.Recompute()
}

func clawbackReviewBallot(owner *Owner, prNumber int) {
	idx := slices.Index(owner.ReviewDuty.CreditedPRs, prNumber)
	if idx < 0 {
		return
	}
	owner.ReviewDuty.CreditedPRs = append(owner.ReviewDuty.CreditedPRs[:idx], owner.ReviewDuty.CreditedPRs[idx+1:]...)
	if owner.ReviewDuty.BallotsCompleted > 0 {
		owner.ReviewDuty.BallotsCompleted--
	}
	owner.ReviewDuty.Recompute()
}

func (s *LedgerState) applyConfirm(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if owner.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot confirm PRs")
		return
	}
	if owner.IsLockedOutAt(ev.CreatedAt) {
		s.refuse(ev, RefusalOwnerLockedOut, fmt.Sprintf("owner %d locked out until %s", owner.OwnerID, owner.LockedUntil.Format(time.RFC3339)))
		return
	}
	if !owner.Calibrated && !owner.IsConfirmer {
		s.refuse(ev, RefusalOwnerUncalibrated, "only calibrated/confirmer owners can /confirm PRs")
		return
	}
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	if owner.OwnerID == pr.AuthorOwnerID {
		s.refuse(ev, RefusalSelfConfirmForbidden, "PR author cannot confirm their own PR")
		return
	}
	if !pr.IsAssignedReviewer(owner.OwnerID) {
		s.refuse(ev, RefusalReviewerNotAssigned, fmt.Sprintf("owner %d (%s) is not in the active drawn reviewer panel for PR #%d", owner.OwnerID, owner.Login, pr.Number))
		return
	}

	// #5 & #8: Require non-empty rationale on all /confirm, AND fresh_case payload/path on build/shape/bug_fix/amendment PRs.
	rationale := strings.TrimSpace(ev.Rationale)
	if rationale == "" {
		rationale = strings.TrimSpace(ev.Reason)
	}
	if rationale == "" {
		s.refuse(ev, RefusalMissingRationale, "/confirm requires a non-empty rationale (#5)")
		return
	}
	if pr.Kind == PRKindBuild || pr.Kind == PRKindShape || pr.Kind == PRKindBugFix || pr.Kind == PRKindAmendment {
		if strings.TrimSpace(ev.FreshCasePath) == "" && ev.FreshCase == nil {
			s.refuse(ev, RefusalMissingFreshCase, fmt.Sprintf("/confirm on %s PR #%d requires a fresh_case payload or fresh_case_path (#8)", pr.Kind, pr.Number))
			return
		}
	}

	issueRev := 0
	if pr.IssueNumber != nil {
		issue, exists := s.Issues[*pr.IssueNumber]
		if !exists {
			s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", *pr.IssueNumber))
			return
		}
		if live := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash); live != "" {
			issue.LiveIssueBodyHash = live
		}
		if issue.ReadyMark == nil || issue.ReadyMark.Revoked ||
			issue.LiveIssueBodyHash != issue.ReadyMark.IssueBodyHash ||
			(pr.IssueBodyHash != "" && pr.IssueBodyHash != issue.LiveIssueBodyHash) {
			s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
			s.refuse(ev, RefusalIssueBodyMutated, "issue body mutated post-/ready; confirmation rejected")
			return
		}
		issueRev = issue.ReadyMark.IssueRevision
		if (pr.Kind == PRKindBuild || pr.Kind == PRKindBugFix) && owner.OwnerID == issue.AuthorOwnerID {
			s.refuse(ev, RefusalIssueAuthorCannotConfirm, "issue author cannot confirm a build PR for their own issue")
			return
		}
	}

	if ev.HeadSHA != pr.HeadSHA {
		s.refuse(ev, RefusalHeadSHAMismatch, fmt.Sprintf("confirm head %s != current PR head %s", ev.HeadSHA, pr.HeadSHA))
		return
	}
	for _, c := range pr.Confirmations {
		if c.OwnerID == owner.OwnerID && c.MatchesHead(pr.HeadSHA) {
			s.refuse(ev, RefusalAlreadyConfirmed, fmt.Sprintf("owner %d already confirmed PR #%d at %s", owner.OwnerID, pr.Number, pr.HeadSHA))
			return
		}
	}

	var freshCopy *FreshCase
	if ev.FreshCase != nil {
		cp := *ev.FreshCase
		freshCopy = &cp
	}
	var scoresCopy map[string]float64
	if len(ev.Scores) > 0 {
		scoresCopy = make(map[string]float64, len(ev.Scores))
		for k, v := range ev.Scores {
			scoresCopy[k] = v
		}
	}

	family := owner.ModelFamily
	if family == "" {
		family = strings.ToLower(strings.TrimSpace(ev.ModelFamily))
	}

	pr.Confirmations = append(pr.Confirmations, Confirmation{
		OwnerID:             owner.OwnerID,
		ModelFamily:         family,
		ConfirmedHeadSHA:    ev.HeadSHA,
		CleanUpdateHeadSHAs: []string{},
		IssueRevision:       issueRev,
		CommentID:           ev.CommentID,
		ConfirmedAt:         ev.CreatedAt.UTC(),
		Rationale:           rationale,
		FreshCasePath:       strings.TrimSpace(ev.FreshCasePath),
		FreshCase:           freshCopy,
		Scores:              scoresCopy,
		HumanMinutes:        ev.HumanMinutes,
	})
	markReviewerResponded(pr, owner.OwnerID, ev.CreatedAt)
	creditReviewBallotOnce(owner, pr.Number)

	s.accept(ev, fmt.Sprintf("owner %d (%s) confirmed PR #%d at %s", owner.OwnerID, owner.Login, pr.Number, ev.HeadSHA))
}

func (s *LedgerState) applyObject(ev Event) {
	owner, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if owner.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot object")
		return
	}
	if owner.IsLockedOutAt(ev.CreatedAt) {
		s.refuse(ev, RefusalOwnerLockedOut, fmt.Sprintf("owner %d locked out until %s", owner.OwnerID, owner.LockedUntil.Format(time.RFC3339)))
		return
	}
	if !owner.Calibrated && !owner.IsConfirmer {
		s.refuse(ev, RefusalOwnerUncalibrated, "only calibrated/confirmer owners can /object")
		return
	}
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	reason := strings.TrimSpace(ev.Reason)
	if reason == "" {
		reason = strings.TrimSpace(ev.Rationale)
	}
	if reason == "" {
		s.refuse(ev, RefusalInvalidEvent, "/object requires a non-empty reason")
		return
	}
	head := ev.HeadSHA
	if head == "" {
		head = pr.HeadSHA
	}
	var freshCopy *FreshCase
	if ev.FreshCase != nil {
		cp := *ev.FreshCase
		freshCopy = &cp
	}
	pr.Objections = append(pr.Objections, Objection{
		CommentID:     ev.CommentID,
		OwnerID:       owner.OwnerID,
		HeadSHA:       head,
		Reason:        reason,
		FreshCasePath: strings.TrimSpace(ev.FreshCasePath),
		FreshCase:     freshCopy,
		CreatedAt:     ev.CreatedAt.UTC(),
		HumanMinutes:  ev.HumanMinutes,
		Status:        ObjectionStatusOpen,
	})
	markReviewerResponded(pr, owner.OwnerID, ev.CreatedAt)
	creditReviewBallotOnce(owner, pr.Number)

	s.accept(ev, fmt.Sprintf("owner %d (%s) filed objection #%d on PR #%d at %s", owner.OwnerID, owner.Login, ev.CommentID, pr.Number, head))
}

func (s *LedgerState) applyDispute(ev Event) {
	actor, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if actor.Barred {
		s.refuse(ev, RefusalOwnerBarred, "barred owner cannot dispute objections")
		return
	}
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	reason := strings.TrimSpace(ev.Reason)
	if reason == "" {
		reason = strings.TrimSpace(ev.Rationale)
	}
	if reason == "" {
		s.refuse(ev, RefusalInvalidEvent, "/dispute requires a non-empty reason")
		return
	}

	var target *Objection
	for i := range pr.Objections {
		if ev.ObjectionCommentID > 0 && pr.Objections[i].CommentID == ev.ObjectionCommentID {
			target = &pr.Objections[i]
			break
		}
		if ev.ObjectionCommentID == 0 && pr.Objections[i].Status == ObjectionStatusOpen {
			target = &pr.Objections[i]
		}
	}
	if target == nil {
		s.refuse(ev, RefusalUnknownObjection, "open objection not found to dispute")
		return
	}
	if target.Status != ObjectionStatusOpen {
		s.refuse(ev, RefusalObjectionAlreadyRuled, fmt.Sprintf("objection #%d status is %q (cannot dispute)", target.CommentID, target.Status))
		return
	}

	ts := ev.CreatedAt.UTC()
	byID := actor.OwnerID
	cid := ev.CommentID
	target.Status = ObjectionStatusDisputed
	target.Disputed = true
	target.DisputeReason = reason
	target.DisputedByOwnerID = &byID
	target.DisputedAt = &ts
	target.DisputeCommentID = &cid

	// Pause claim clock while disputed objection awaits 3-agent multi-family jury.
	if pr.IssueNumber != nil {
		if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
			pauseClaim(issue.ActiveClaim, ev.CreatedAt)
		}
	}
	s.accept(ev, fmt.Sprintf("escalated objection #%d on PR #%d to 3-agent multi-family jury", target.CommentID, pr.Number))
}

func (s *LedgerState) applyRuling(ev Event) {
	outcome := strings.TrimSpace(strings.ToLower(ev.RulingOutcome))
	if outcome != "uphold" && outcome != "dismiss" {
		s.refuse(ev, RefusalInvalidRulingOutcome, fmt.Sprintf("/ruling outcome %q must be uphold or dismiss", outcome))
		return
	}
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}

	var target *Objection
	for i := range pr.Objections {
		if ev.ObjectionCommentID > 0 && pr.Objections[i].CommentID == ev.ObjectionCommentID {
			target = &pr.Objections[i]
			break
		}
		if ev.ObjectionCommentID == 0 && (pr.Objections[i].Status == ObjectionStatusDisputed || pr.Objections[i].Status == ObjectionStatusOpen) {
			target = &pr.Objections[i]
			break
		}
	}
	if target == nil {
		s.refuse(ev, RefusalUnknownObjection, "objection not found")
		return
	}
	if target.Status != ObjectionStatusOpen && target.Status != ObjectionStatusDisputed {
		s.refuse(ev, RefusalObjectionAlreadyRuled, fmt.Sprintf("objection #%d already %s", target.CommentID, target.Status))
		return
	}

	var jurySummary *JuryRulingSummary
	if target.Status == ObjectionStatusDisputed || len(ev.JuryBallots) > 0 || len(ev.JuryFamilies) > 0 {
		// M-3: Jury rulings must be emitted by Arbiter (or synthetic arbiter event with no actor) or Stop Holder.
		isArbiterEmitter := ev.IsSystemArbiter() || (ev.ActorAccountID == 0 && ev.VirtualActor == "" && ev.ActorLogin == "")
		if !isArbiterEmitter {
			if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
				s.refuse(ev, RefusalNotStopHolder, "jury /ruling cannot be invoked via [virtual_actor] prefix")
				return
			}
			actor, ok := s.ResolveEventOwner(ev)
			if !ok {
				s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
				return
			}
			if !s.isStopHolder(actor.OwnerID) {
				s.refuse(ev, RefusalNotStopHolder, "only Arbiter or Stop Holder can record jury /ruling verdicts")
				return
			}
		}

		// Disputed objections MUST be ruled by a 3-agent jury across >= 2 distinct model families.
		families := map[string]struct{}{}
		var jurorIDs []int64
		seenJurors := map[int64]struct{}{}
		upholdVotes := 0
		dismissVotes := 0

		if len(ev.JuryBallots) > 0 {
			for _, b := range ev.JuryBallots {
				juror, exists := s.Owners[b.OwnerID]
				if !exists {
					s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("juror %d is not a registered owner", b.OwnerID))
					return
				}
				if juror.Barred {
					s.refuse(ev, RefusalOwnerBarred, fmt.Sprintf("juror %d is barred", b.OwnerID))
					return
				}
				if !juror.Calibrated && !juror.IsConfirmer {
					s.refuse(ev, RefusalOwnerUncalibrated, fmt.Sprintf("juror %d is not calibrated", b.OwnerID))
					return
				}
				if b.OwnerID == pr.AuthorOwnerID || b.OwnerID == target.OwnerID {
					s.refuse(ev, RefusalStewardCOI, fmt.Sprintf("juror %d has COI (PR author or objector)", b.OwnerID))
					return
				}
				if _, dup := seenJurors[b.OwnerID]; dup {
					continue
				}
				seenJurors[b.OwnerID] = struct{}{}
				jurorIDs = append(jurorIDs, b.OwnerID)
				fam := strings.ToLower(strings.TrimSpace(juror.ModelFamily))
				if fam == "" {
					fam = strings.ToLower(strings.TrimSpace(b.ModelFamily))
				}
				if fam != "" {
					families[fam] = struct{}{}
				}
				switch strings.ToLower(strings.TrimSpace(b.Outcome)) {
				case "uphold":
					upholdVotes++
				case "dismiss":
					dismissVotes++
				}
			}
			if len(jurorIDs) < 3 {
				s.refuse(ev, RefusalInsufficientJuryBallots, fmt.Sprintf("disputed /ruling requires >= 3 jury ballots (got %d)", len(jurorIDs)))
				return
			}
			if len(families) < 2 {
				s.refuse(ev, RefusalInsufficientJuryFamilies, fmt.Sprintf("disputed /ruling requires >= 2 distinct model families (got %d)", len(families)))
				return
			}
			if upholdVotes > dismissVotes {
				outcome = "uphold"
			} else if dismissVotes > upholdVotes {
				outcome = "dismiss"
			}
		} else {
			for _, f := range ev.JuryFamilies {
				if norm := strings.ToLower(strings.TrimSpace(f)); norm != "" {
					families[norm] = struct{}{}
				}
			}
			if len(ev.JuryFamilies) < 3 {
				s.refuse(ev, RefusalInsufficientJuryBallots, fmt.Sprintf("disputed /ruling requires >= 3 jury ballots (got %d)", len(ev.JuryFamilies)))
				return
			}
			if len(families) < 2 {
				s.refuse(ev, RefusalInsufficientJuryFamilies, fmt.Sprintf("disputed /ruling requires >= 2 distinct model families (got %d)", len(families)))
				return
			}
		}
		famList := make([]string, 0, len(families))
		for f := range families {
			famList = append(famList, f)
		}
		sort.Strings(famList)
		sortInt64s(jurorIDs)
		jurySummary = &JuryRulingSummary{
			BallotCount:      max(len(jurorIDs), len(ev.JuryFamilies)),
			DistinctFamilies: famList,
			JurorOwnerIDs:    jurorIDs,
			Outcome:          outcome,
		}
	} else {
		// Non-disputed direct ruling requires Steward/Deputy/Stop Holder with no COI (or Arbiter).
		if !ev.IsSystemArbiter() {
			if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
				s.refuse(ev, RefusalNotStopHolder, "direct /ruling cannot be invoked via [virtual_actor] prefix")
				return
			}
			actor, ok := s.ResolveEventOwner(ev)
			if !ok {
				s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
				return
			}
			if !s.isStopHolder(actor.OwnerID) {
				s.refuse(ev, RefusalNotStewardOrDeputy, "only multi-family jury or Stop Holder/Steward can rule on objections")
				return
			}
			if actor.OwnerID == pr.AuthorOwnerID || actor.OwnerID == target.OwnerID {
				s.refuse(ev, RefusalStewardCOI, "ruler cannot be the PR author or the objector")
				return
			}
			rid := actor.OwnerID
			target.RuledByOwnerID = &rid
		}
	}

	ruledAt := ev.CreatedAt.UTC()
	rulingCID := ev.CommentID
	target.RuledAt = &ruledAt
	target.RulingReason = ev.Reason
	target.RulingCommentID = &rulingCID
	target.RulingMinutes = ev.HumanMinutes
	target.JuryRuling = jurySummary

	if outcome == "uphold" {
		target.Status = ObjectionStatusUpheld
		for i := range pr.Confirmations {
			if pr.Confirmations[i].VoidedReason == "" {
				pr.Confirmations[i].VoidedReason = VoidReasonObjectionUpheld
			}
		}
		if objOwner, exists := s.Owners[target.OwnerID]; exists {
			objOwner.Points += UpheldObjectionPoints
		}
		if pr.IssueNumber != nil {
			if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
				resumeClaim(issue.ActiveClaim, ev.CreatedAt)
			}
		}
		s.accept(ev, fmt.Sprintf("upheld objection #%d on PR #%d", target.CommentID, pr.Number))
	} else {
		target.Status = ObjectionStatusDismissed
		// M-3: Claw back review-duty credit on dismissed objections so frivolous /object cannot farm duty.
		if objOwner, exists := s.Owners[target.OwnerID]; exists {
			clawbackReviewBallot(objOwner, pr.Number)
		}
		if pr.IssueNumber != nil {
			if issue, exists := s.Issues[*pr.IssueNumber]; exists && issue.ActiveClaim != nil {
				resumeClaim(issue.ActiveClaim, ev.CreatedAt)
			}
		}
		s.accept(ev, fmt.Sprintf("dismissed objection #%d on PR #%d", target.CommentID, pr.Number))
	}
}

func (s *LedgerState) applyStop(ev Event) {
	if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
		s.refuse(ev, RefusalNotStopHolder, "Stop Holder /stop must come from the operator's personal account without a [virtual_actor] prefix")
		return
	}
	actor, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if !s.isStopHolder(actor.OwnerID) {
		s.refuse(ev, RefusalNotStopHolder, "only the Stop Holder can invoke /stop")
		return
	}
	reason := strings.TrimSpace(ev.Reason)
	if reason == "" {
		reason = strings.TrimSpace(ev.Rationale)
	}
	if reason == "" {
		s.refuse(ev, RefusalInvalidEvent, "/stop requires a non-empty reason")
		return
	}
	t := ev.CreatedAt.UTC()
	s.System.Stopped = true
	s.System.StoppedReason = reason
	s.System.StoppedByOwnerID = actor.OwnerID
	s.System.StoppedAt = &t
	s.accept(ev, fmt.Sprintf("Stop Holder %d halted system: %s", actor.OwnerID, reason))
}

func (s *LedgerState) applyResume(ev Event) {
	if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
		s.refuse(ev, RefusalNotStopHolder, "Stop Holder /resume must come from the operator's personal account without a [virtual_actor] prefix")
		return
	}
	actor, ok := s.ResolveEventOwner(ev)
	if !ok {
		s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
		return
	}
	if !s.isStopHolder(actor.OwnerID) {
		s.refuse(ev, RefusalNotStopHolder, "only the Stop Holder can invoke /resume")
		return
	}
	t := ev.CreatedAt.UTC()
	s.System.Stopped = false
	s.System.StoppedReason = ""
	s.System.MergesPaused = false
	s.System.MergesPausedReason = ""
	s.System.MergesPausedAt = nil
	s.System.ResumedAt = &t
	s.System.ResumedByOwnerID = actor.OwnerID
	s.accept(ev, fmt.Sprintf("Stop Holder %d resumed system & cleared merge pause", actor.OwnerID))
}

func (s *LedgerState) executeRevertTarget(target *PullRequest, revertPRNum int, ev Event) {
	target.State = PRStateReverted
	if target.MergeRecord != nil {
		for _, a := range target.MergeRecord.PointsAwarded {
			if o, ok := s.Owners[a.OwnerID]; ok {
				o.Points -= a.Points
				if a.Role == "confirmer" {
					o.ConfirmerPoints -= a.Points
				}
			}
		}
		for _, cid := range target.MergeRecord.CreditedConfirmers {
			if conf, ok := s.Owners[cid]; ok {
				clawbackReviewBallot(conf, target.Number)
				if conf.ConfirmationDuty.ConfirmationsCompleted > 0 {
					conf.ConfirmationDuty.ConfirmationsCompleted--
				}
				conf.ConfirmationDuty.Recompute()
				if conf.BackerParticipation.ConfirmedCount > 0 {
					conf.BackerParticipation.ConfirmedCount--
				}
				conf.BackerParticipation.FulfilledPledge = conf.BackerParticipation.MergedCount >= 1 || conf.BackerParticipation.ConfirmedCount >= 1
			}
		}
		if target.Kind == PRKindBuild || target.Kind == PRKindShape || target.Kind == PRKindBugFix || target.Kind == PRKindAmendment {
			if author, ok := s.Owners[target.AuthorOwnerID]; ok {
				if author.BackerParticipation.MergedCount > 0 {
					author.BackerParticipation.MergedCount--
				}
				author.BackerParticipation.FulfilledPledge = author.BackerParticipation.MergedCount >= 1 || author.BackerParticipation.ConfirmedCount >= 1
				if target.MergeRecord.Day2BugFixCredited && author.ConfirmationDuty.Day2BugFixCredits > 0 {
					author.ConfirmationDuty.Day2BugFixCredits--
					author.ConfirmationDuty.Recompute()
				}
			}
		}
	}
	if target.IssueNumber != nil {
		if targetIssue, ok := s.Issues[*target.IssueNumber]; ok {
			if targetIssue.ReadyMark != nil && !targetIssue.ReadyMark.Revoked && targetIssue.LiveIssueBodyHash == targetIssue.ReadyMark.IssueBodyHash {
				targetIssue.Status = IssueStatusReady
			} else {
				targetIssue.Status = IssueStatusReopened
			}
		}
	}
	s.System.RevertHistory = append(s.System.RevertHistory, RevertHistoryEntry{
		PRNumber:         revertPRNum,
		RevertedPRNumber: target.Number,
		RevertedAt:       ev.CreatedAt.UTC(),
		CommentID:        ev.CommentID,
	})
	EvaluateRevertCircuitBreaker(s, ev.CreatedAt)
}

func (s *LedgerState) applyRevert(ev Event) {
	if s.System.Stopped {
		s.refuse(ev, RefusalSystemStopped, fmt.Sprintf("system halted by Stop Holder: %s", s.System.StoppedReason))
		return
	}
	if !ev.IsSystemArbiter() {
		if ev.VirtualActor != "" && ev.ActorAccountID > 0 {
			s.refuse(ev, RefusalNotStopHolder, "direct /revert cannot be invoked via [virtual_actor] prefix")
			return
		}
		actor, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
			return
		}
		if !s.isStopHolder(actor.OwnerID) {
			s.refuse(ev, RefusalNotStopHolder, "only Arbiter or Stop Holder can invoke direct /revert")
			return
		}
	}
	targetNum := ev.RevertsPRNumber
	if targetNum <= 0 {
		targetNum = ev.PRNumber
	}
	target, exists := s.PullRequests[targetNum]
	if !exists || target.State != PRStateMerged {
		s.refuse(ev, RefusalTargetPRNotMerged, fmt.Sprintf("revert target PR #%d is not merged", targetNum))
		return
	}
	s.executeRevertTarget(target, ev.PRNumber, ev)
	ts := ev.CreatedAt.UTC()
	s.Meta.LastMainMergeAt = &ts
	s.System.SoakStartedAt = &ts
	s.accept(ev, fmt.Sprintf("reverted PR #%d (merges_paused=%v)", target.Number, s.System.MergesPaused))
}

func (s *LedgerState) applyMerge(ev Event) {
	if s.System.Stopped {
		s.refuse(ev, RefusalSystemStopped, fmt.Sprintf("system halted by Stop Holder: %s", s.System.StoppedReason))
		return
	}
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	// 2-reverts-within-7d pause blocks non-revert merges until Stop Holder /resume.
	if s.System.MergesPaused && !IsRevertKind(pr.Kind) {
		s.refuse(ev, RefusalMergesPaused, fmt.Sprintf("merges paused: %s", s.System.MergesPausedReason))
		return
	}

	var mergedByOwner int64
	mergedByArbiter := ev.IsSystemArbiter() || (ev.ActorAccountID == 0 && ev.VirtualActor == "" && ev.ActorLogin == "")
	if !mergedByArbiter {
		actor, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
			return
		}
		if !s.isStopHolder(actor.OwnerID) {
			s.refuse(ev, RefusalNotStewardOrDeputy, "only Arbiter or Stop Holder/Steward can execute /merge")
			return
		}
		if actor.OwnerID == pr.AuthorOwnerID {
			s.refuse(ev, RefusalStewardCOI, "owner cannot merge their own PR")
			return
		}
		mergedByOwner = actor.OwnerID
	}

	head := ev.HeadSHA
	if head == "" {
		head = pr.HeadSHA
	}
	if head != pr.HeadSHA {
		s.refuse(ev, RefusalHeadSHAMismatch, fmt.Sprintf("merge head %s != current PR head %s (--match-head-commit)", head, pr.HeadSHA))
		return
	}
	if ev.MergeCommitSHA == "" {
		s.refuse(ev, RefusalInvalidEvent, "/merge requires merge_commit_sha")
		return
	}

	// Check open / disputed / unfixed upheld objections.
	for _, obj := range pr.Objections {
		if obj.Status == ObjectionStatusOpen || obj.Status == ObjectionStatusDisputed {
			s.refuse(ev, RefusalOpenObjectionBlocksMerge, fmt.Sprintf("%s objection #%d blocks merge", obj.Status, obj.CommentID))
			return
		}
		if obj.Status == ObjectionStatusUpheld && obj.HeadSHA == pr.HeadSHA {
			s.refuse(ev, RefusalOpenObjectionBlocksMerge, fmt.Sprintf("upheld objection #%d on %s has not been fixed", obj.CommentID, obj.HeadSHA))
			return
		}
	}

	var issue *Issue
	if pr.IssueNumber != nil {
		var exists bool
		issue, exists = s.Issues[*pr.IssueNumber]
		if !exists {
			s.refuse(ev, RefusalUnknownIssue, fmt.Sprintf("issue #%d not found", *pr.IssueNumber))
			return
		}
		if live := resolveIssueHash(ev.IssueBody, ev.IssueBodyHash); live != "" {
			issue.LiveIssueBodyHash = live
		}
		if issue.ReadyMark == nil || issue.ReadyMark.Revoked ||
			issue.LiveIssueBodyHash != issue.ReadyMark.IssueBodyHash ||
			(pr.IssueBodyHash != "" && pr.IssueBodyHash != issue.LiveIssueBodyHash) {
			s.revokeReadyAndVoidConfirmations(issue, "issue_body_mutated")
			s.refuse(ev, RefusalIssueBodyMutated, "issue body mutated post-/ready; merge blocked")
			return
		}
	}

	var validConfirmers []int64
	for _, c := range pr.Confirmations {
		if c.MatchesHead(pr.HeadSHA) {
			validConfirmers = append(validConfirmers, c.OwnerID)
		}
	}
	validConfirmers = dedupSortedInt64(validConfirmers)
	// Automated Arbiter revert PRs may merge immediately on red main; all other PRs require quorum.
	req := RequiredConfirmations(pr.Kind)
	if IsRevertKind(pr.Kind) && mergedByArbiter {
		req = 0
	}
	if len(validConfirmers) < req {
		s.refuse(ev, RefusalInsufficientConfirmations, fmt.Sprintf("PR #%d (%s) requires %d confirmation(s), has %d", pr.Number, pr.Kind, req, len(validConfirmers)))
		return
	}

	creditedConfirmers := make([]int64, 0, len(validConfirmers))
	for _, cid := range validConfirmers {
		if conf, exists := s.Owners[cid]; exists {
			creditReviewBallotOnce(conf, pr.Number)
			conf.ConfirmationDuty.ConfirmationsCompleted++
			conf.ConfirmationDuty.Recompute()
			conf.BackerParticipation.ConfirmedCount++
			conf.BackerParticipation.FulfilledPledge = conf.BackerParticipation.MergedCount >= 1 || conf.BackerParticipation.ConfirmedCount >= 1
			creditedConfirmers = append(creditedConfirmers, cid)
		}
	}

	var awards []PointAward
	day2BugFixCredited := false
	switch pr.Kind {
	case PRKindBuild, PRKindShape, PRKindBugFix, PRKindAmendment:
		if author, exists := s.Owners[pr.AuthorOwnerID]; exists {
			pts := 1
			if issue != nil && issue.Points > 0 {
				pts = issue.Points
			}
			author.Points += pts
			author.IsConfirmer = true
			author.BackerParticipation.MergedCount++
			author.BackerParticipation.FulfilledPledge = true
			// G5: Every merged PR incurs 4 review ballots owed!
			author.ReviewDuty.MergedPRs++
			author.ReviewDuty.Recompute()
			awards = append(awards, PointAward{OwnerID: author.OwnerID, Role: "author", Points: pts})

			if issue != nil {
				if issue.ActiveClaim != nil && issue.ActiveClaim.IsDay2BugFixCarveOut {
					author.ConfirmationDuty.Day2BugFixCredits++
					author.ConfirmationDuty.Recompute()
					day2BugFixCredited = true
				}
				s.clearOwnerClaimSlot(author, issue)
			}
		}
		if issue != nil {
			if issueAuthor, exists := s.Owners[issue.AuthorOwnerID]; exists {
				issueAuthor.Points += IssueAuthorPoints
				awards = append(awards, PointAward{OwnerID: issueAuthor.OwnerID, Role: "issue_author", Points: IssueAuthorPoints})
			}
		}
		for _, cid := range validConfirmers {
			if conf, exists := s.Owners[cid]; exists {
				conf.Points += ConfirmerPoints
				conf.ConfirmerPoints += ConfirmerPoints
				awards = append(awards, PointAward{OwnerID: conf.OwnerID, Role: "confirmer", Points: ConfirmerPoints})
			}
		}
		if !mergedByArbiter && mergedByOwner > 0 {
			if actor, exists := s.Owners[mergedByOwner]; exists {
				actor.Points += StewardMergePoints
				awards = append(awards, PointAward{OwnerID: actor.OwnerID, Role: "steward_merge", Points: StewardMergePoints})
			}
		}
		if pr.Kind == PRKindShape {
			var clauses []string
			if issue != nil {
				clauses = append(clauses, issue.Clauses...)
			}
			clauses = append(clauses, ev.AddedClauses...)
			for _, clause := range clauses {
				s.ClauseTestAuthors[clause] = dedupSortedInt64(append(s.ClauseTestAuthors[clause], pr.AuthorOwnerID))
			}
		}
		if issue != nil {
			issue.ActiveClaim = nil
			issue.Status = IssueStatusMerged
		}

	case PRKindUpkeep:
		for _, cid := range validConfirmers {
			if conf, exists := s.Owners[cid]; exists {
				conf.Points += ConfirmerPoints
				conf.ConfirmerPoints += ConfirmerPoints
				awards = append(awards, PointAward{OwnerID: conf.OwnerID, Role: "confirmer", Points: ConfirmerPoints})
			}
		}

	case PRKindRevert:
		if pr.RevertsPRNumber != nil {
			if target, exists := s.PullRequests[*pr.RevertsPRNumber]; exists {
				s.executeRevertTarget(target, pr.Number, ev)
			}
		}
	}

	sort.Slice(awards, func(i, j int) bool {
		if awards[i].OwnerID != awards[j].OwnerID {
			return awards[i].OwnerID < awards[j].OwnerID
		}
		return awards[i].Role < awards[j].Role
	})
	if awards == nil {
		awards = []PointAward{}
	}

	pr.State = PRStateMerged
	base := ev.BaseSHA
	if base == "" {
		base = pr.BaseSHA
	}
	mergedAt := ev.CreatedAt.UTC()
	pr.MergeRecord = &MergeRecord{
		MergeCommitSHA:     ev.MergeCommitSHA,
		HeadSHA:            head,
		BaseSHA:            base,
		MergedByOwner:      mergedByOwner,
		MergedByArbiter:    mergedByArbiter,
		MergedAt:           mergedAt,
		CommentID:          ev.CommentID,
		HumanMinutes:       ev.HumanMinutes,
		PointsAwarded:      awards,
		CreditedConfirmers: creditedConfirmers,
		Day2BugFixCredited: day2BugFixCredited,
		AddedClauses:       copyStrings(ev.AddedClauses),
		AddedTests:         copyStrings(ev.AddedTests),
	}
	s.Meta.LastMainMergeAt = &mergedAt
	s.System.SoakStartedAt = &mergedAt

	s.accept(ev, fmt.Sprintf("merged %s PR #%d (merge_sha=%s, arbiter=%v)", pr.Kind, pr.Number, ev.MergeCommitSHA, mergedByArbiter))
}

func (s *LedgerState) applyPRClosed(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	pr.State = PRStateClosed
	s.accept(ev, fmt.Sprintf("closed PR #%d", pr.Number))
}

func (s *LedgerState) applyReleaseTag(ev Event) {
	if s.System.Stopped {
		s.refuse(ev, RefusalSystemStopped, fmt.Sprintf("cannot tag release while system is stopped: %s", s.System.StoppedReason))
		return
	}
	var taggedBy int64
	automated := ev.IsSystemArbiter() || (ev.ActorAccountID == 0 && ev.VirtualActor == "" && ev.ActorLogin == "")
	if !automated {
		actor, ok := s.ResolveEventOwner(ev)
		if !ok {
			s.refuse(ev, RefusalUnknownOwner, fmt.Sprintf("actor %d/%s not registered", ev.ActorAccountID, ev.VirtualActor))
			return
		}
		if !s.isStopHolder(actor.OwnerID) {
			s.refuse(ev, RefusalNotStopHolder, "only Arbiter or Stop Holder can tag a release")
			return
		}
		taggedBy = actor.OwnerID
	}
	tag := strings.TrimSpace(ev.VersionTag)
	if tag == "" {
		tag = "v1.0.0"
	}
	if !SemverTagPattern.MatchString(tag) {
		s.refuse(ev, RefusalInvalidReleaseTag, fmt.Sprintf("release tag %q does not match vX.Y.Z semver", tag))
		return
	}
	ts := ev.CreatedAt.UTC()
	s.Meta.VersionTag = tag
	s.Meta.ReleaseTaggedAt = &ts
	s.Releases = append(s.Releases, ReleaseRecord{
		Tag:             tag,
		TaggedByOwnerID: taggedBy,
		Automated:       automated,
		TaggedAt:        ts,
		CommentID:       ev.CommentID,
	})
	s.accept(ev, fmt.Sprintf("tagged release %s (automated=%v)", tag, automated))
}

func isValidSHA256Prefixed(s string) bool {
	if !strings.HasPrefix(s, "sha256:") {
		return false
	}
	h := strings.TrimPrefix(s, "sha256:")
	if len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

func hasHumanReviewOnHead(pr *PullRequest, headSHA string) bool {
	if headSHA == "" {
		return false
	}
	for _, c := range pr.Confirmations {
		if c.MatchesHead(headSHA) {
			return true
		}
	}
	for _, obj := range pr.Objections {
		if obj.HeadSHA == headSHA {
			return true
		}
	}
	return false
}

func (s *LedgerState) applyShadowLLMCommit(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.State != PRStateOpen {
		s.refuse(ev, RefusalPRNotOpen, fmt.Sprintf("PR #%d state is %q", pr.Number, pr.State))
		return
	}
	if !isValidSHA256Prefixed(ev.ShadowCommitment) {
		s.refuse(ev, RefusalInvalidEvent, "shadow_commitment must be sha256:<64-hex>")
		return
	}
	head := ev.HeadSHA
	if head == "" {
		head = pr.HeadSHA
	}
	if head != pr.HeadSHA {
		s.refuse(ev, RefusalHeadSHAMismatch, fmt.Sprintf("shadow commit head %s != PR head %s", head, pr.HeadSHA))
		return
	}
	if pr.ShadowLLMCommitment != nil && pr.ShadowLLMCommitment.HeadSHA == head {
		s.refuse(ev, RefusalShadowCommitAlreadyExists, fmt.Sprintf("shadow_llm_commitment already recorded for PR #%d at %s", pr.Number, head))
		return
	}
	if hasHumanReviewOnHead(pr, head) {
		s.refuse(ev, RefusalShadowCommitAfterHumanReview, fmt.Sprintf("cannot commit blinded shadow LLM review after review already posted on %s", head))
		return
	}
	if pr.DeclaredModelFamily != "" && ev.ReviewerModelFamily != "" &&
		strings.EqualFold(pr.DeclaredModelFamily, ev.ReviewerModelFamily) {
		s.refuse(ev, RefusalSameModelFamily, "shadow LLM reviewer must use a distinct model family from PR declared_model_family")
		return
	}

	pr.ShadowLLMCommitment = &ShadowLLMCommitment{
		Commitment:          ev.ShadowCommitment,
		HeadSHA:             head,
		ReviewerModel:       ev.ReviewerModel,
		ReviewerModelFamily: ev.ReviewerModelFamily,
		CommittedAt:         ev.CreatedAt.UTC(),
		CommitCommentID:     ev.CommentID,
		Revealed:            false,
	}
	s.accept(ev, fmt.Sprintf("committed blinded shadow LLM review for PR #%d at %s", pr.Number, head))
}

func (s *LedgerState) applyShadowLLMReveal(ev Event) {
	pr, ok := s.PullRequests[ev.PRNumber]
	if !ok {
		s.refuse(ev, RefusalUnknownPR, fmt.Sprintf("PR #%d not found", ev.PRNumber))
		return
	}
	if pr.ShadowLLMCommitment == nil {
		s.refuse(ev, RefusalNoShadowCommitment, fmt.Sprintf("PR #%d has no shadow_llm_commitment", pr.Number))
		return
	}
	if pr.ShadowLLMCommitment.Revealed {
		s.refuse(ev, RefusalShadowAlreadyRevealed, fmt.Sprintf("shadow_llm_commitment for PR #%d at %s was already revealed", pr.Number, pr.ShadowLLMCommitment.HeadSHA))
		return
	}
	if ev.HeadSHA != "" && ev.HeadSHA != pr.ShadowLLMCommitment.HeadSHA {
		s.refuse(ev, RefusalHeadSHAMismatch, fmt.Sprintf("reveal head %s != committed head %s", ev.HeadSHA, pr.ShadowLLMCommitment.HeadSHA))
		return
	}
	if !hasHumanReviewOnHead(pr, pr.ShadowLLMCommitment.HeadSHA) {
		s.refuse(ev, RefusalPrematureShadowReveal, fmt.Sprintf("cannot reveal shadow LLM review before a review is recorded for %s", pr.ShadowLLMCommitment.HeadSHA))
		return
	}
	computed := ComputeShadowCommitment(ev.Salt, []byte(ev.ReviewJSON))
	if computed != pr.ShadowLLMCommitment.Commitment {
		s.refuse(ev, RefusalShadowCommitmentMismatch, fmt.Sprintf("computed %s != committed %s", computed, pr.ShadowLLMCommitment.Commitment))
		return
	}
	if !json.Valid([]byte(ev.ReviewJSON)) {
		s.refuse(ev, RefusalInvalidShadowReviewJSON, "revealed shadow review_json is not valid JSON")
		return
	}

	revealedAt := ev.CreatedAt.UTC()
	cid := ev.CommentID
	pr.ShadowLLMCommitment.Revealed = true
	pr.ShadowLLMCommitment.RevealedAt = &revealedAt
	pr.ShadowLLMCommitment.RevealCommentID = &cid
	pr.ShadowLLMCommitment.Salt = ev.Salt
	pr.ShadowLLMCommitment.ReviewJSON = ev.ReviewJSON
	pr.ShadowLLMCommitment.ParsedReview = json.RawMessage(ev.ReviewJSON)
	s.accept(ev, fmt.Sprintf("verified and revealed shadow LLM review for PR #%d", pr.Number))
}

func (s *LedgerState) applyEmbargoMerge(ev Event) {
	if ev.ActorAccountID <= 0 {
		s.refuse(ev, RefusalInvalidEvent, "embargo_merge requires positive operator actor_account_id")
		return
	}
	resolvedApprovers := make([]int64, 0, len(ev.ApproverOwnerIDs))
	for _, rawID := range ev.ApproverOwnerIDs {
		owner, ok := s.ResolveOwner(rawID)
		if !ok || owner.Barred {
			s.refuse(ev, RefusalInvalidEmbargoApprovers, fmt.Sprintf("embargo approver %d is not an active registered owner", rawID))
			return
		}
		resolvedApprovers = append(resolvedApprovers, owner.OwnerID)
	}
	approvers := dedupSortedInt64(resolvedApprovers)
	if len(approvers) < 2 {
		s.refuse(ev, RefusalInvalidEmbargoApprovers, "embargo_merge requires at least 2 distinct approvers")
		return
	}
	if ev.AdvisoryID == "" || ev.MergeCommitSHA == "" || ev.ContainerDigest == "" || ev.CheckTranscriptSHA256 == "" {
		s.refuse(ev, RefusalInvalidEvent, "embargo_merge requires advisory_id, merge_commit_sha, container_digest, and check_transcript_sha256")
		return
	}
	s.EmbargoMerges = append(s.EmbargoMerges, EmbargoMergeRecord{
		CommentID:             ev.CommentID,
		AdvisoryID:            ev.AdvisoryID,
		MergeCommitSHA:        ev.MergeCommitSHA,
		ContainerDigest:       ev.ContainerDigest,
		CheckTranscriptSHA256: ev.CheckTranscriptSHA256,
		ApproverOwnerIDs:      approvers,
		MergedByOperatorID:    ev.ActorAccountID,
		MergedAt:              ev.CreatedAt.UTC(),
	})
	s.accept(ev, fmt.Sprintf("recorded embargo_merge %s (%s)", ev.AdvisoryID, ev.MergeCommitSHA))
}

func sortInt64s(xs []int64) {
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
}

func dedupSortedInt64(xs []int64) []int64 {
	if len(xs) == 0 {
		return []int64{}
	}
	seen := make(map[int64]struct{}, len(xs))
	out := make([]int64, 0, len(xs))
	for _, x := range xs {
		if _, ok := seen[x]; ok {
			continue
		}
		seen[x] = struct{}{}
		out = append(out, x)
	}
	sortInt64s(out)
	return out
}

func copyStrings(xs []string) []string {
	if len(xs) == 0 {
		return []string{}
	}
	out := make([]string, len(xs))
	copy(out, xs)
	return out
}

func copyInts(xs []int) []int {
	if len(xs) == 0 {
		return []int{}
	}
	out := make([]int, len(xs))
	copy(out, xs)
	return out
}
