package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	SchemaVersion = "2.0.0"

	ModeClosedTest    = "closed_test"
	ModePublicMinimal = "public_minimal"

	// Issue kinds.
	IssueKindShape  = "shape"
	IssueKindBuild  = "build"
	IssueKindBugFix = "bug_fix"

	// PR kinds.
	PRKindBuild     = "build"
	PRKindShape     = "shape"
	PRKindUpkeep    = "upkeep"
	PRKindRevert    = "revert"
	PRKindReverts   = "reverts" // Legacy alias normalized cleanly
	PRKindBugFix    = "bug_fix"
	PRKindAmendment = "amendment"

	// Issue statuses.
	IssueStatusDraft    = "draft"
	IssueStatusReady    = "ready"
	IssueStatusClaimed  = "claimed"
	IssueStatusMerged   = "merged"
	IssueStatusReopened = "reopened"

	// PR states.
	PRStateOpen     = "open"
	PRStateMerged   = "merged"
	PRStateClosed   = "closed"
	PRStateReverted = "reverted"

	// Objection statuses.
	ObjectionStatusOpen              = "open"
	ObjectionStatusResolvedByBuilder = "resolved_by_builder"
	ObjectionStatusDisputed          = "disputed"
	ObjectionStatusUpheld            = "upheld"
	ObjectionStatusDismissed         = "dismissed"

	// Typed amendment categories (G4).
	AmendCodeInterface = "code_interface"
	AmendTestDefect    = "test_defect"
	AmendScope         = "scope"

	// Circuit breaker & anti-gaming constants (G4, G5, redraws).
	MaxAmendmentsPerIssue          = 2
	ReviewBallotsPerMergedPR       = 4
	MinCalibrationItems            = 10
	MinCalibrationPassRate         = 0.80
	ProbationAuditWindow           = 10
	ProbationMinRecall             = 0.50
	ProbationEarlyTriggerMinAudits = 5
	ProbationEarlyTriggerMinBadPRs = 3
	DefaultRedrawHours             = 6.0
	RevertPauseThreshold           = 2
	RevertPauseWindow              = 7 * 24 * time.Hour
	ThrottleWaitThresholdHours     = 12.0

	// Confirmation voided reasons.
	VoidReasonAuthorPush      = "author_push"
	VoidReasonIssueEdited     = "issue_edited"
	VoidReasonObjectionUpheld = "objection_upheld"

	// Event processing statuses.
	EventStatusAccepted = "accepted"
	EventStatusRefused  = "refused"

	// Minimum personal account age for public_minimal onboarding (90 days).
	MinAccountAgeDays = 90

	// Point awards.
	IssueAuthorPoints     = 1
	ConfirmerPoints       = 1
	StewardMergePoints    = 1
	UpheldObjectionPoints = 1
)

// SemverTagPattern validates release tags of form vX.Y.Z (with optional prerelease).
var SemverTagPattern = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?$`)

// HandbackReason is the exact 6-value enum aligned between v1.0 and v2.0 Arbiter.
type HandbackReason string

const (
	HandbackTooBig          HandbackReason = "too_big"
	HandbackBlocked         HandbackReason = "blocked"
	HandbackCriteriaWrong   HandbackReason = "criteria_wrong"
	HandbackInterfaceDefect HandbackReason = "interface_defect"
	HandbackTooHard         HandbackReason = "too_hard"
	HandbackOutOfTime       HandbackReason = "out_of_time"
)

// IsValidHandbackReason validates against the exact 6-value enum.
func IsValidHandbackReason(r HandbackReason) bool {
	switch r {
	case HandbackTooBig,
		HandbackBlocked,
		HandbackCriteriaWrong,
		HandbackInterfaceDefect,
		HandbackTooHard,
		HandbackOutOfTime:
		return true
	default:
		return false
	}
}

// IsValidAmendmentType validates typed amendment categories (G4).
func IsValidAmendmentType(t string) bool {
	switch strings.TrimSpace(strings.ToLower(t)) {
	case AmendCodeInterface, AmendTestDefect, AmendScope:
		return true
	default:
		return false
	}
}

// NormalizePRKind maps legacy "reverts" to canonical "revert" while preserving other kinds.
func NormalizePRKind(kind string) string {
	k := strings.TrimSpace(strings.ToLower(kind))
	if k == PRKindReverts {
		return PRKindRevert
	}
	return k
}

// IsRevertKind returns true for either "revert" or legacy "reverts".
func IsRevertKind(kind string) bool {
	return NormalizePRKind(kind) == PRKindRevert
}

// Refusal codes recorded deterministically in ledger state event_log.
const (
	RefusalUnknownOwner                 = "UNKNOWN_OWNER"
	RefusalOwnerBarred                  = "OWNER_BARRED"
	RefusalOwnerUncalibrated            = "OWNER_UNCALIBRATED"
	RefusalOwnerLockedOut               = "OWNER_LOCKED_OUT"
	RefusalDCONotAccepted               = "DCO_NOT_ACCEPTED"
	RefusalAccountTooNew                = "ACCOUNT_TOO_NEW"
	RefusalMachineAlreadyBound          = "MACHINE_ALREADY_BOUND"
	RefusalInvalidLinkProof             = "INVALID_LINK_PROOF"
	RefusalUnknownIssue                 = "UNKNOWN_ISSUE"
	RefusalUnknownPR                    = "UNKNOWN_PR"
	RefusalNotAConfirmer                = "NOT_A_CONFIRMER"
	RefusalNotStopHolder                = "NOT_STOP_HOLDER"
	RefusalNotStewardOrDeputy           = "NOT_STEWARD_OR_DEPUTY"
	RefusalStewardCOI                   = "STEWARD_CONFLICT_OF_INTEREST"
	RefusalSystemStopped                = "SYSTEM_STOPPED"
	RefusalMergesPaused                 = "MERGES_PAUSED"
	RefusalSelfReadyForbidden           = "SELF_READY_FORBIDDEN"
	RefusalIssueNotDraftOrReopened      = "ISSUE_NOT_DRAFT_OR_REOPENED"
	RefusalIssueNotReady                = "ISSUE_NOT_READY"
	RefusalIssueBodyMutated             = "ISSUE_BODY_MUTATED"
	RefusalAlreadyClaimed               = "ALREADY_CLAIMED"
	RefusalActiveClaimLimit             = "ACTIVE_CLAIM_LIMIT"
	RefusalUnmetDependencies            = "UNMET_DEPENDENCIES"
	RefusalIssueAuthorCannotBuild       = "ISSUE_AUTHOR_CANNOT_BUILD"
	RefusalTestAuthorCannotBuild        = "TEST_AUTHOR_CANNOT_BUILD"
	RefusalReviewDutyOwed               = "REVIEW_DUTY_OWED"
	RefusalConfirmationDutyOwed         = "CONFIRMATION_DUTY_OWED"
	RefusalBugFixRequiresRelease        = "BUG_FIX_REQUIRES_V1_RELEASE"
	RefusalNotClaimant                  = "NOT_CLAIMANT"
	RefusalNoActiveClaim                = "NO_ACTIVE_CLAIM"
	RefusalInvalidHandbackReason        = "INVALID_HANDBACK_REASON"
	RefusalClaimNotExpired              = "CLAIM_NOT_EXPIRED"
	RefusalSelfConfirmForbidden         = "SELF_CONFIRM_FORBIDDEN"
	RefusalIssueAuthorCannotConfirm     = "ISSUE_AUTHOR_CANNOT_CONFIRM"
	RefusalMissingRationale             = "MISSING_RATIONALE"
	RefusalMissingFreshCase             = "MISSING_FRESH_CASE"
	RefusalHeadSHAMismatch              = "HEAD_SHA_MISMATCH"
	RefusalAlreadyConfirmed             = "ALREADY_CONFIRMED"
	RefusalReviewerNotAssigned          = "REVIEWER_NOT_ASSIGNED"
	RefusalPRNotOpen                    = "PR_NOT_OPEN"
	RefusalTargetPRNotMerged            = "TARGET_PR_NOT_MERGED"
	RefusalInsufficientConfirmations    = "INSUFFICIENT_CONFIRMATIONS"
	RefusalOpenObjectionBlocksMerge     = "OPEN_OBJECTION_BLOCKS_MERGE"
	RefusalUnknownObjection             = "UNKNOWN_OBJECTION"
	RefusalObjectionAlreadyRuled        = "OBJECTION_ALREADY_RULED"
	RefusalInvalidAmendmentType         = "INVALID_AMENDMENT_TYPE"
	RefusalAmendmentLimitExceeded       = "AMENDMENT_LIMIT_EXCEEDED"
	RefusalInvalidRulingOutcome         = "INVALID_RULING_OUTCOME"
	RefusalInsufficientJuryBallots      = "INSUFFICIENT_JURY_BALLOTS"
	RefusalInsufficientJuryFamilies     = "INSUFFICIENT_JURY_FAMILIES"
	RefusalInvalidReleaseTag            = "INVALID_RELEASE_TAG"
	RefusalPrematureShadowReveal        = "PREMATURE_REVEAL_BEFORE_HUMAN_REVIEW"
	RefusalNoShadowCommitment           = "NO_SHADOW_COMMITMENT"
	RefusalShadowCommitmentMismatch     = "SHADOW_COMMITMENT_MISMATCH"
	RefusalShadowCommitAlreadyExists    = "SHADOW_COMMITMENT_ALREADY_EXISTS"
	RefusalShadowCommitAfterHumanReview = "SHADOW_COMMIT_AFTER_HUMAN_REVIEW"
	RefusalShadowAlreadyRevealed        = "SHADOW_ALREADY_REVEALED"
	RefusalInvalidShadowReviewJSON      = "INVALID_SHADOW_REVIEW_JSON"
	RefusalSameModelFamily              = "SAME_MODEL_FAMILY"
	RefusalPRKindIssueKindMismatch      = "PR_KIND_ISSUE_KIND_MISMATCH"
	RefusalInvalidEvent                 = "INVALID_EVENT"
	RefusalInvalidEmbargoApprovers      = "INVALID_EMBARGO_APPROVERS"
)

// NormalizeIssueBody normalizes line endings and trailing whitespace so
// formatting differences across platforms never cause spurious hash mismatches.
func NormalizeIssueBody(body string) string {
	s := strings.ReplaceAll(body, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// HashIssueBody returns "sha256:<hex>" of the normalized issue body.
func HashIssueBody(body string) string {
	norm := NormalizeIssueBody(body)
	sum := sha256.Sum256([]byte(norm))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ComputeShadowCommitment computes sha256(salt || review_json) formatted as "sha256:<hex>".
func ComputeShadowCommitment(salt string, reviewJSON []byte) string {
	h := sha256.New()
	h.Write([]byte(salt))
	h.Write(reviewJSON)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Meta holds top-level repository metadata.
type Meta struct {
	SchemaVersion          string     `json:"schema_version"`
	SystemRepo             string     `json:"system_repo"`
	GitHubRepoID           int64      `json:"github_repo_id"`
	Mode                       string     `json:"mode"`
	ClosedTestMachineAccountID int64      `json:"closed_test_machine_account_id,omitempty"`
	StopHolderOwnerID          int64      `json:"stop_holder_owner_id,omitempty"`
	StewardOwnerID         int64      `json:"steward_owner_id"`
	DeputyOwnerID          int64      `json:"deputy_owner_id"`
	TeamOwnerIDs           []int64    `json:"team_owner_ids"`
	RedrawHours            float64    `json:"redraw_hours"`
	VersionTag             string     `json:"version_tag,omitempty"`
	ReleaseTaggedAt        *time.Time `json:"release_tagged_at,omitempty"`
	LastMainMergeAt        *time.Time `json:"last_main_merge_at,omitempty"`
	LastReconciledAt       time.Time  `json:"last_reconciled_at"`
	LastProcessedCommentID int64      `json:"last_processed_comment_id"`
	NDJSONSHA256           string     `json:"ndjson_sha256"`
	DuplicateEventsIgnored int        `json:"duplicate_events_ignored"`
}

// RevertHistoryEntry records a revert merge timestamp for the 2-reverts-within-7d circuit breaker.
type RevertHistoryEntry struct {
	PRNumber         int       `json:"pr_number"`
	RevertedPRNumber int       `json:"reverted_pr_number"`
	RevertedAt       time.Time `json:"reverted_at"`
	CommentID        int64     `json:"comment_id"`
}

// PendingRedraw records a silent reviewer whose assignment exceeded the redraw window (default 6h).
type PendingRedraw struct {
	PRNumber      int       `json:"pr_number"`
	SilentOwnerID int64     `json:"silent_owner_id"`
	SilentLogin   string    `json:"silent_login,omitempty"`
	ModelFamily   string    `json:"model_family,omitempty"`
	AssignedAt    time.Time `json:"assigned_at"`
	ElapsedHours  float64   `json:"elapsed_hours"`
}

// SystemStatus tracks Stop Holder halt, 2-revert merge pause, >12h wait throttle, and redraws.
type SystemStatus struct {
	Stopped            bool                 `json:"stopped"`
	StoppedReason      string               `json:"stopped_reason,omitempty"`
	StoppedByOwnerID   int64                `json:"stopped_by_owner_id,omitempty"`
	StoppedAt          *time.Time           `json:"stopped_at,omitempty"`
	ResumedAt          *time.Time           `json:"resumed_at,omitempty"`
	ResumedByOwnerID   int64                `json:"resumed_by_owner_id,omitempty"`
	MergesPaused       bool                 `json:"merges_paused"`
	MergesPausedReason string               `json:"merges_paused_reason,omitempty"`
	MergesPausedAt     *time.Time           `json:"merges_paused_at,omitempty"`
	Throttled          bool                 `json:"throttled"`
	ThrottledReason    string               `json:"throttled_reason,omitempty"`
	MaxReviewWaitHours float64              `json:"max_review_wait_hours"`
	RevertHistory      []RevertHistoryEntry `json:"revert_history"`
	PendingRedraws     []PendingRedraw      `json:"pending_redraws"`
	ReleaseBlockers    []int                `json:"release_blockers"`
	SoakStartedAt      *time.Time           `json:"soak_started_at,omitempty"`
}

// AccountLinkProof records the 2-way personal <-> machine account OAuth challenge proof.
type AccountLinkProof struct {
	NonceSHA256      string    `json:"nonce_sha256"`
	PersonalOwnerID  int64     `json:"personal_owner_id"`
	MachineAccountID int64     `json:"machine_account_id"`
	VerifiedAt       time.Time `json:"verified_at"`
}

// ReviewDuty tracks the G5 obligation of 4 review ballots owed per merged PR.
type ReviewDuty struct {
	MergedPRs        int   `json:"merged_prs"`
	BallotsOwed      int   `json:"ballots_owed"`
	BallotsCompleted int   `json:"ballots_completed"`
	Balance          int   `json:"balance"`
	CreditedPRs      []int `json:"credited_prs,omitempty"`
}

// Recompute updates BallotsOwed = MergedPRs * 4 and Balance = max(0, BallotsOwed - BallotsCompleted).
func (d *ReviewDuty) Recompute() {
	d.BallotsOwed = d.MergedPRs * ReviewBallotsPerMergedPR
	bal := d.BallotsOwed - d.BallotsCompleted
	if bal < 0 {
		bal = 0
	}
	d.Balance = bal
}

// ConfirmationDuty retains legacy 1:1 confirmation obligation compatibility alongside ReviewDuty.
type ConfirmationDuty struct {
	BuildClaimsTaken       int `json:"build_claims_taken"`
	ConfirmationsCompleted int `json:"confirmations_completed"`
	Day2BugFixCredits      int `json:"day2_bug_fix_credits"`
	DutyOwed               int `json:"duty_owed"`
}

// Recompute updates legacy DutyOwed.
func (d *ConfirmationDuty) Recompute() {
	owed := d.BuildClaimsTaken - 1 - d.ConfirmationsCompleted - d.Day2BugFixCredits
	if owed < 0 {
		owed = 0
	}
	d.DutyOwed = owed
}

// AuditRecord records one private reviewer audit result for G5 probation & recidivism tracking.
type AuditRecord struct {
	CommentID int64     `json:"comment_id"`
	PRNumber  int       `json:"pr_number,omitempty"`
	IsBadPR   bool      `json:"is_bad_pr"`
	Caught    bool      `json:"caught"`
	Passed    bool      `json:"passed"`
	AuditedAt time.Time `json:"audited_at"`
}

// ProbationState tracks G5 rolling onboarding / re-entry probation (50% over first 10 audits,
// early trigger at min 5 audits / 3 bad PRs with < 50% recall).
type ProbationState struct {
	Active          bool          `json:"active"`
	Reason          string        `json:"reason,omitempty"` // "onboarding" | "reentry"
	WindowSize      int           `json:"window_size"`      // 10
	Audits          []AuditRecord `json:"audits"`
	CompletedAudits int           `json:"completed_audits"`
	BadPRAudits     int           `json:"bad_pr_audits"`
	BadPRCaught     int           `json:"bad_pr_caught"`
	BadPRRecall     float64       `json:"bad_pr_recall"`
	GraduatedAt     *time.Time    `json:"graduated_at,omitempty"`
	FailedAt        *time.Time    `json:"failed_at,omitempty"`
}

// BackerParticipation tracks backer pledge fulfillment.
type BackerParticipation struct {
	PledgedAsBacker bool `json:"pledged_as_backer"`
	MergedCount     int  `json:"merged_count"`
	ConfirmedCount  int  `json:"confirmed_count"`
	FulfilledPledge bool `json:"fulfilled_pledge"`
}

// Owner is always keyed on immutable personal GitHub REST user ID (owner_id).
type Owner struct {
	OwnerID                int64               `json:"owner_id"`
	Login                  string              `json:"login"`
	ModelFamily            string              `json:"model_family,omitempty"`
	AccountCreatedAt       time.Time           `json:"account_created_at"`
	MachineAccountID       *int64              `json:"machine_account_id,omitempty"`
	AccountLinkProof       *AccountLinkProof   `json:"account_link_proof,omitempty"`
	DCOAcceptedAt          *time.Time          `json:"dco_accepted_at,omitempty"`
	DCOVersion             string              `json:"dco_version,omitempty"`
	IsTeamMember           bool                `json:"is_team_member"`
	IsConfirmer            bool                `json:"is_confirmer"`
	IsStopHolder           bool                `json:"is_stop_holder,omitempty"`
	Calibrated             bool                `json:"calibrated"`
	CalibrationScore       float64             `json:"calibration_score"`
	CalibrationItems       int                 `json:"calibration_items"`
	CalibratedAt           *time.Time          `json:"calibrated_at,omitempty"`
	Probation              ProbationState      `json:"probation"`
	RecidivismCount        int                 `json:"recidivism_count"`
	LockedUntil            *time.Time          `json:"locked_until,omitempty"`
	LockoutReason          string              `json:"lockout_reason,omitempty"`
	Points                 int                 `json:"points"`
	ConfirmerPoints        int                 `json:"confirmer_points"`
	ActiveClaimIssue       *int                `json:"active_claim_issue,omitempty"`
	ActiveBugFixClaimIssue *int                `json:"active_bug_fix_claim_issue,omitempty"`
	ReviewDuty             ReviewDuty          `json:"review_duty"`
	ConfirmationDuty       ConfirmationDuty    `json:"confirmation_duty"`
	BackerParticipation    BackerParticipation `json:"backer_participation"`
	Barred                 bool                `json:"barred"`
	BarredReason           string              `json:"barred_reason,omitempty"`
}

// IsLockedOutAt reports whether the owner is currently under a recidivism lockout at time t.
func (o *Owner) IsLockedOutAt(t time.Time) bool {
	return o.LockedUntil != nil && o.LockedUntil.After(t)
}

// ReadyMark records an independent confirmer's /ready gate and pinned issue_body_hash.
type ReadyMark struct {
	MarkedByOwnerID int64     `json:"marked_by_owner_id"`
	CommentID       int64     `json:"comment_id"`
	IssueRevision   int       `json:"issue_revision"`
	IssueBodyHash   string    `json:"issue_body_hash"`
	MarkedAt        time.Time `json:"marked_at"`
	Revoked         bool      `json:"revoked,omitempty"`
	RevokedReason   string    `json:"revoked_reason,omitempty"`
}

// ActiveClaim tracks the active owner claim and pause-aware 48h/7d clocks.
type ActiveClaim struct {
	Attempt              int        `json:"attempt"`
	OwnerID              int64      `json:"owner_id"`
	ActorAccountID       int64      `json:"actor_account_id"`
	CommentID            int64      `json:"comment_id"`
	ClaimedIssueBodyHash string     `json:"claimed_issue_body_hash"`
	IsDay2BugFixCarveOut bool       `json:"is_day2_bug_fix_carve_out,omitempty"`
	PRNumber             *int       `json:"pr_number,omitempty"`
	ClaimedAt            time.Time  `json:"claimed_at"`
	LastActivityAt       time.Time  `json:"last_activity_at"`
	PausedSince          *time.Time `json:"paused_since,omitempty"`
	ActiveElapsedSec     int64      `json:"active_elapsed_sec"`
	InactivityElapsedSec int64      `json:"inactivity_elapsed_sec"`
}

// Handback records a /release or /lapse event using the exact 6-value enum.
type Handback struct {
	Attempt              int            `json:"attempt"`
	OwnerID              int64          `json:"owner_id"`
	Reason               HandbackReason `json:"reason"`
	Note                 string         `json:"note,omitempty"`
	ReleasedAt           time.Time      `json:"released_at"`
	CommentID            int64          `json:"comment_id"`
	ReportedTokens       int64          `json:"reported_tokens,omitempty"`
	ReportedCostUSD      float64        `json:"reported_cost_usd,omitempty"`
	ReportedHumanMinutes int            `json:"reported_human_minutes,omitempty"`
}

// Amendment records a typed /amend event (G4 2-amendment per-issue circuit breaker).
type Amendment struct {
	CommentID   int64     `json:"comment_id"`
	IssueNumber int       `json:"issue_number"`
	PRNumber    int       `json:"pr_number,omitempty"`
	Type        string    `json:"type"` // "code_interface" | "test_defect" | "scope"
	Reason      string    `json:"reason"`
	OwnerID     int64     `json:"owner_id"`
	CreatedAt   time.Time `json:"created_at"`
}

// Issue represents a shape, build, or post-v1.0 bug_fix issue.
type Issue struct {
	Number                  int          `json:"number"`
	GitHubIssueID           int64        `json:"github_issue_id"`
	Kind                    string       `json:"kind"`
	Clauses                 []string     `json:"clauses"`
	AuthorOwnerID           int64        `json:"author_owner_id"`
	TestAuthorOwnerIDs      []int64      `json:"test_author_owner_ids"`
	AllowedFiles            []string     `json:"allowed_files"`
	RequiredTests           []string     `json:"required_tests"`
	DependsOn               []int        `json:"depends_on"`
	Points                  int          `json:"points"`
	Status                  string       `json:"status"`
	LiveIssueBodyHash       string       `json:"live_issue_body_hash"`
	AttemptCount            int          `json:"attempt_count"`
	ReadyMark               *ReadyMark   `json:"ready_mark,omitempty"`
	ActiveClaim             *ActiveClaim `json:"active_claim,omitempty"`
	Handbacks               []Handback   `json:"handbacks"`
	Amendments              []Amendment  `json:"amendments"`
	AmendmentBreakerTripped bool         `json:"amendment_breaker_tripped,omitempty"`
	IsReleaseBlocker        bool         `json:"is_release_blocker,omitempty"`
}

// FreshCase represents a reviewer-authored unseen black-box test case (#5, #8).
type FreshCase struct {
	ID     string   `json:"id,omitempty"`
	Path   string   `json:"path,omitempty"`
	Args   []string `json:"args,omitempty"`
	Stdin  string   `json:"stdin,omitempty"`
	Stdout string   `json:"stdout,omitempty"`
	Stderr *string  `json:"stderr,omitempty"`
	Exit   int      `json:"exit,omitempty"`
}

// Confirmation records a reviewer's approval pinned to confirmed_head_sha.
type Confirmation struct {
	OwnerID             int64              `json:"owner_id"`
	ModelFamily         string             `json:"model_family,omitempty"`
	ConfirmedHeadSHA    string             `json:"confirmed_head_sha"`
	CleanUpdateHeadSHAs []string           `json:"clean_update_head_shas"`
	IssueRevision       int                `json:"issue_revision"`
	CommentID           int64              `json:"comment_id"`
	ConfirmedAt         time.Time          `json:"confirmed_at"`
	Rationale           string             `json:"rationale,omitempty"`
	FreshCasePath       string             `json:"fresh_case_path,omitempty"`
	FreshCase           *FreshCase         `json:"fresh_case,omitempty"`
	Scores              map[string]float64 `json:"scores,omitempty"`
	HumanMinutes        int                `json:"human_minutes,omitempty"`
	VoidedReason        string             `json:"voided_reason,omitempty"`
}

// MatchesHead returns true if this non-voided confirmation covers headSHA.
func (c Confirmation) MatchesHead(headSHA string) bool {
	if c.VoidedReason != "" {
		return false
	}
	if c.ConfirmedHeadSHA == headSHA {
		return true
	}
	for _, sha := range c.CleanUpdateHeadSHAs {
		if sha == headSHA {
			return true
		}
	}
	return false
}

// HasFreshCase returns true if the confirmation carries a fresh_case payload or fresh_case_path.
func (c Confirmation) HasFreshCase() bool {
	return strings.TrimSpace(c.FreshCasePath) != "" || c.FreshCase != nil
}

// JuryRulingSummary records multi-family 3-agent jury metadata attached to a disputed ruling.
type JuryRulingSummary struct {
	BallotCount      int      `json:"ballot_count"`
	DistinctFamilies []string `json:"distinct_families"`
	JurorOwnerIDs    []int64  `json:"juror_owner_ids,omitempty"`
	Outcome          string   `json:"outcome"` // "uphold" | "dismiss"
}

// Objection records a reviewer's objection, self-fix resolution (#9), dispute escalation, or ruling.
type Objection struct {
	CommentID         int64              `json:"comment_id"`
	OwnerID           int64              `json:"owner_id"`
	HeadSHA           string             `json:"head_sha"`
	Reason            string             `json:"reason"`
	FreshCasePath     string             `json:"fresh_case_path,omitempty"`
	FreshCase         *FreshCase         `json:"fresh_case,omitempty"`
	CreatedAt         time.Time          `json:"created_at"`
	HumanMinutes      int                `json:"human_minutes,omitempty"`
	Status            string             `json:"status"` // "open" | "resolved_by_builder" | "disputed" | "upheld" | "dismissed"
	ResolvedAt        *time.Time         `json:"resolved_at,omitempty"`
	ResolvedHeadSHA   string             `json:"resolved_head_sha,omitempty"`
	Disputed          bool               `json:"disputed,omitempty"`
	DisputeReason     string             `json:"dispute_reason,omitempty"`
	DisputedByOwnerID *int64             `json:"disputed_by_owner_id,omitempty"`
	DisputedAt        *time.Time         `json:"disputed_at,omitempty"`
	DisputeCommentID  *int64             `json:"dispute_comment_id,omitempty"`
	JuryRuling        *JuryRulingSummary `json:"jury_ruling,omitempty"`
	RuledByOwnerID    *int64             `json:"ruled_by_owner_id,omitempty"`
	RuledAt           *time.Time         `json:"ruled_at,omitempty"`
	RulingReason      string             `json:"ruling_reason,omitempty"`
	RulingCommentID   *int64             `json:"ruling_comment_id,omitempty"`
	RulingMinutes     int                `json:"ruling_minutes,omitempty"`
}

// ReviewAssignment tracks one drawn reviewer assigned to a PR for 6h silent-reviewer redraw.
type ReviewAssignment struct {
	OwnerID     int64      `json:"owner_id"`
	Login       string     `json:"login,omitempty"`
	ModelFamily string     `json:"model_family,omitempty"`
	AssignedAt  time.Time  `json:"assigned_at"`
	RespondedAt *time.Time `json:"responded_at,omitempty"`
	Redrawn     bool       `json:"redrawn,omitempty"`
	RedrawnAt   *time.Time `json:"redrawn_at,omitempty"`
}

// PointAward records an individual point credit so reverts claw back exact amounts.
type PointAward struct {
	OwnerID int64  `json:"owner_id"`
	Role    string `json:"role"`
	Points  int    `json:"points"`
}

// MergeRecord captures immutable merge provenance for audit & revert clawbacks.
type MergeRecord struct {
	MergeCommitSHA     string       `json:"merge_commit_sha"`
	HeadSHA            string       `json:"head_sha"`
	BaseSHA            string       `json:"base_sha"`
	MergedByOwner      int64        `json:"merged_by_owner_id"`
	MergedByArbiter    bool         `json:"merged_by_arbiter,omitempty"`
	MergedAt           time.Time    `json:"merged_at"`
	CommentID          int64        `json:"comment_id"`
	HumanMinutes       int          `json:"human_minutes,omitempty"`
	PointsAwarded      []PointAward `json:"points_awarded"`
	CreditedConfirmers []int64      `json:"credited_confirmers,omitempty"`
	Day2BugFixCredited bool         `json:"day2_bug_fix_credited,omitempty"`
	AddedClauses       []string     `json:"added_clauses,omitempty"`
	AddedTests         []string     `json:"added_tests,omitempty"`
}

// ShadowLLMCommitment stores optional blinded shadow commitment & verified reveal.
type ShadowLLMCommitment struct {
	Commitment          string          `json:"commitment"`
	HeadSHA             string          `json:"head_sha"`
	ReviewerModel       string          `json:"reviewer_model"`
	ReviewerModelFamily string          `json:"reviewer_model_family,omitempty"`
	CommittedAt         time.Time       `json:"committed_at"`
	CommitCommentID     int64           `json:"commit_comment_id"`
	Revealed            bool            `json:"revealed"`
	RevealedAt          *time.Time      `json:"revealed_at,omitempty"`
	RevealCommentID     *int64          `json:"reveal_comment_id,omitempty"`
	Salt                string          `json:"salt,omitempty"`
	ReviewJSON          string          `json:"review_json,omitempty"`
	ParsedReview        json.RawMessage `json:"parsed_review,omitempty"`
}

// PullRequest tracks PR metadata, telemetry, review assignments, confirmations, objections, and merge record.
type PullRequest struct {
	Number                   int                  `json:"number"`
	GitHubPRID               int64                `json:"github_pr_id"`
	Kind                     string               `json:"kind"`
	IssueNumber              *int                 `json:"issue_number,omitempty"`
	RevertsPRNumber          *int                 `json:"reverts_pr_number,omitempty"`
	RevertsMergeCommitSHA    string               `json:"reverts_merge_commit_sha,omitempty"`
	AuthorOwnerID            int64                `json:"author_owner_id"`
	ActorAccountID           int64                `json:"actor_account_id"`
	ClaimAttempt             int                  `json:"claim_attempt,omitempty"`
	IssueBodyHash            string               `json:"issue_body_hash,omitempty"`
	Reason                   string               `json:"reason,omitempty"`
	AmendmentType            string               `json:"amendment_type,omitempty"`
	DeclaredAgent            string               `json:"declared_agent,omitempty"`
	DeclaredModel            string               `json:"declared_model,omitempty"`
	DeclaredModelFamily      string               `json:"declared_model_family,omitempty"`
	ReportedTokens           int64                `json:"reported_tokens,omitempty"`
	ReportedCostUSD          float64              `json:"reported_cost_usd,omitempty"`
	ReportedHumanMinutes     int                  `json:"reported_human_minutes,omitempty"`
	ChangedFiles             []string             `json:"changed_files,omitempty"`
	HeadSHA                  string               `json:"head_sha"`
	BaseSHA                  string               `json:"base_sha"`
	State                    string               `json:"state"`
	OpenedAt                 time.Time            `json:"opened_at"`
	ReviewRequestedAt        *time.Time           `json:"review_requested_at,omitempty"`
	ReviewAssignments        []ReviewAssignment   `json:"review_assignments"`
	RedrawCount              int                  `json:"redraw_count,omitempty"`
	ChecksGreen              bool                 `json:"checks_green"`
	ChecksHeadSHA                 string               `json:"checks_head_sha,omitempty"`
	RegressionHeadSHA             string               `json:"regression_head_sha,omitempty"`
	RegressionCasesCommitted      []string             `json:"regression_cases_committed,omitempty"`
	ObjectionFreshVerifiedHeadSHA string               `json:"objection_fresh_verified_head_sha,omitempty"`
	Confirmations                 []Confirmation       `json:"confirmations"`
	Objections                    []Objection          `json:"objections"`
	MergeRecord                   *MergeRecord         `json:"merge_record,omitempty"`
	ShadowLLMCommitment           *ShadowLLMCommitment `json:"shadow_llm_commitment,omitempty"`
}

// HasRegressionCaseForHead returns true if a regression case was committed on headSHA.
func (pr *PullRequest) HasRegressionCaseForHead(headSHA string) bool {
	if headSHA == "" {
		return false
	}
	return pr.RegressionHeadSHA == headSHA && len(pr.RegressionCasesCommitted) > 0
}

// IsAssignedReviewer returns true when no reviewers are assigned yet, or ownerID is an active
// (non-redrawn) member of pr.ReviewAssignments.
func (pr *PullRequest) IsAssignedReviewer(ownerID int64) bool {
	if len(pr.ReviewAssignments) == 0 {
		return true
	}
	for _, a := range pr.ReviewAssignments {
		if a.OwnerID == ownerID && !a.Redrawn {
			return true
		}
	}
	return false
}

// ReleaseRecord records an audited release tag event.
type ReleaseRecord struct {
	Tag             string    `json:"tag"`
	TaggedByOwnerID int64     `json:"tagged_by_owner_id,omitempty"`
	Automated       bool      `json:"automated,omitempty"`
	TaggedAt        time.Time `json:"tagged_at"`
	CommentID       int64     `json:"comment_id"`
}

// EmbargoMergeRecord records an audited embargoed security merge.
type EmbargoMergeRecord struct {
	CommentID             int64     `json:"comment_id"`
	AdvisoryID            string    `json:"advisory_id"`
	MergeCommitSHA        string    `json:"merge_commit_sha"`
	ContainerDigest       string    `json:"container_digest"`
	CheckTranscriptSHA256 string    `json:"check_transcript_sha256"`
	ApproverOwnerIDs      []int64   `json:"approver_owner_ids"`
	MergedByOperatorID    int64     `json:"merged_by_operator_id"`
	MergedAt              time.Time `json:"merged_at"`
}

// ProcessedEvent records the deterministic accepted/refused outcome for each comment_id.
type ProcessedEvent struct {
	CommentID   int64     `json:"comment_id"`
	CreatedAt   time.Time `json:"created_at"`
	Type        string    `json:"type"`
	Status      string    `json:"status"` // "accepted" | "refused"
	RefusalCode string    `json:"refusal_code,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

// CleanUpdateProofInput carries the gitproof verification result into a pr_synchronize event.
type CleanUpdateProofInput struct {
	Verified         bool   `json:"verified"`
	UpdateKind       string `json:"update_kind"` // "merge" | "rebase"
	ConfirmedHeadSHA string `json:"confirmed_head_sha"`
	MainSHA          string `json:"main_sha"`
	TreeOID          string `json:"tree_oid"`
}

// JuryRulingBallot captures a single juror's vote in a disputed objection /ruling.
type JuryRulingBallot struct {
	OwnerID     int64  `json:"owner_id"`
	ModelFamily string `json:"model_family"`
	Outcome     string `json:"outcome"` // "uphold" | "dismiss"
	Rationale   string `json:"rationale,omitempty"`
}

// Event represents a single canonical ledger event in ledger.ndjson or events.json.
type Event struct {
	CommentID      int64     `json:"comment_id"`
	CreatedAt      time.Time `json:"created_at"`
	Type           string    `json:"type"`
	GitHubRepoID   int64     `json:"github_repo_id,omitempty"`
	ActorAccountID int64     `json:"actor_account_id,omitempty"`
	ActorLogin     string    `json:"actor_login,omitempty"`
	VirtualActor   string    `json:"virtual_actor,omitempty"`
	IsArbiter      bool      `json:"is_arbiter,omitempty"`
	LegacyIsClerk  bool      `json:"is_clerk,omitempty"`
	CommentBody    string    `json:"comment_body,omitempty"`

	// init_system fields
	SystemRepo                 string  `json:"system_repo,omitempty"`
	Mode                       string  `json:"mode,omitempty"`
	ClosedTestMachineAccountID int64   `json:"closed_test_machine_account_id,omitempty"`
	StopHolderOwnerID          int64   `json:"stop_holder_owner_id,omitempty"`
	StewardOwnerID             int64   `json:"steward_owner_id,omitempty"`
	DeputyOwnerID              int64   `json:"deputy_owner_id,omitempty"`
	TeamOwnerIDs               []int64 `json:"team_owner_ids,omitempty"`
	RedrawHours                float64 `json:"redraw_hours,omitempty"`

	// register_owner / link_machine / bar_owner / calibration / audit fields
	OwnerID          int64             `json:"owner_id,omitempty"`
	Login            string            `json:"login,omitempty"`
	ModelFamily      string            `json:"model_family,omitempty"`
	AccountCreatedAt *time.Time        `json:"account_created_at,omitempty"`
	DCOAcceptedAt    *time.Time        `json:"dco_accepted_at,omitempty"`
	DCOVersion       string            `json:"dco_version,omitempty"`
	IsTeamMember     bool              `json:"is_team_member,omitempty"`
	IsStopHolder     bool              `json:"is_stop_holder,omitempty"`
	PledgedAsBacker  bool              `json:"pledged_as_backer,omitempty"`
	MachineAccountID int64             `json:"machine_account_id,omitempty"`
	AccountLinkProof *AccountLinkProof `json:"account_link_proof,omitempty"`
	Barred           bool              `json:"barred,omitempty"`
	Calibrated       *bool             `json:"calibrated,omitempty"`
	CalibrationItems int               `json:"calibration_items,omitempty"`
	CalibrationPass  int               `json:"calibration_passed,omitempty"`
	CalibrationScore float64           `json:"calibration_score,omitempty"`
	IsBadPR          bool              `json:"is_bad_pr,omitempty"`
	AuditCaught      bool              `json:"caught,omitempty"`
	AuditPassed      *bool             `json:"audit_passed,omitempty"`

	// issue fields
	IssueNumber        int      `json:"issue_number,omitempty"`
	GitHubIssueID      int64    `json:"github_issue_id,omitempty"`
	IssueKind          string   `json:"issue_kind,omitempty"`
	Clauses            []string `json:"clauses,omitempty"`
	AuthorOwnerID      int64    `json:"author_owner_id,omitempty"`
	TestAuthorOwnerIDs []int64  `json:"test_author_owner_ids,omitempty"`
	AllowedFiles       []string `json:"allowed_files,omitempty"`
	RequiredTests      []string `json:"required_tests,omitempty"`
	DependsOn          []int    `json:"depends_on,omitempty"`
	Points             int      `json:"points,omitempty"`
	IssueBody          string   `json:"issue_body,omitempty"`
	IssueBodyHash      string   `json:"issue_body_hash,omitempty"`
	IsReleaseBlocker   bool     `json:"is_release_blocker,omitempty"`

	// handback / release / claim pause / amend fields
	HandbackReason       HandbackReason `json:"handback_reason,omitempty"`
	AmendmentType        string         `json:"amendment_type,omitempty"`
	Note                 string         `json:"note,omitempty"`
	PauseClaim           bool           `json:"pause_claim,omitempty"`
	ReportedTokens       int64          `json:"reported_tokens,omitempty"`
	ReportedCostUSD      float64        `json:"reported_cost_usd,omitempty"`
	ReportedHumanMinutes int            `json:"reported_human_minutes,omitempty"`

	// PR / confirm / object / dispute / ruling / merge / revert fields
	PRNumber                int                    `json:"pr_number,omitempty"`
	GitHubPRID              int64                  `json:"github_pr_id,omitempty"`
	PRKind                  string                 `json:"pr_kind,omitempty"`
	RevertsPRNumber         int                    `json:"reverts_pr_number,omitempty"`
	HeadSHA                 string                 `json:"head_sha,omitempty"`
	BaseSHA                 string                 `json:"base_sha,omitempty"`
	MergeCommitSHA          string                 `json:"merge_commit_sha,omitempty"`
	DeclaredAgent           string                 `json:"declared_agent,omitempty"`
	DeclaredModel           string                 `json:"declared_model,omitempty"`
	DeclaredModelFamily     string                 `json:"declared_model_family,omitempty"`
	ChangedFiles            []string               `json:"changed_files,omitempty"`
	HumanMinutes            int                    `json:"human_minutes,omitempty"`
	Reason                  string                 `json:"reason,omitempty"`
	Rationale               string                 `json:"rationale,omitempty"`
	FreshCasePath           string                 `json:"fresh_case_path,omitempty"`
	FreshCase               *FreshCase             `json:"fresh_case,omitempty"`
	Scores                  map[string]float64     `json:"scores,omitempty"`
	ChecksGreen                 bool                   `json:"checks_green,omitempty"`
	RegressionCaseCommitted     bool                   `json:"regression_case_committed,omitempty"`
	RegressionCasePath          string                 `json:"regression_case_path,omitempty"`
	ObjectionFreshCasesVerified bool                   `json:"objection_fresh_cases_verified,omitempty"`
	ObjectionCommentID      int64                  `json:"objection_comment_id,omitempty"`
	RulingOutcome           string                 `json:"ruling_outcome,omitempty"` // "uphold" | "dismiss"
	JuryBallots             []JuryRulingBallot     `json:"jury_ballots,omitempty"`
	JuryFamilies            []string               `json:"jury_families,omitempty"`
	ReviewerOwnerIDs        []int64                `json:"reviewer_owner_ids,omitempty"`
	CleanUpdateProof        *CleanUpdateProofInput `json:"clean_update_proof,omitempty"`
	AddedClauses            []string               `json:"added_clauses,omitempty"`
	AddedTests              []string               `json:"added_tests,omitempty"`

	// shadow LLM commit-reveal fields
	ShadowCommitment    string `json:"shadow_commitment,omitempty"`
	ReviewerModel       string `json:"reviewer_model,omitempty"`
	ReviewerModelFamily string `json:"reviewer_model_family,omitempty"`
	Salt                string `json:"salt,omitempty"`
	ReviewJSON          string `json:"review_json,omitempty"`

	// release_tag & embargo_merge fields
	VersionTag            string  `json:"version_tag,omitempty"`
	AdvisoryID            string  `json:"advisory_id,omitempty"`
	ContainerDigest       string  `json:"container_digest,omitempty"`
	CheckTranscriptSHA256 string  `json:"check_transcript_sha256,omitempty"`
	ApproverOwnerIDs      []int64 `json:"approver_owner_ids,omitempty"`
}

// LedgerState is the deterministic materialized projection (state.json).
type LedgerState struct {
	Meta              Meta                 `json:"meta"`
	System            SystemStatus         `json:"system"`
	Owners            map[int64]*Owner     `json:"owners"`
	MachineToOwner    map[int64]int64      `json:"machine_to_owner"`
	ClauseTestAuthors map[string][]int64   `json:"clause_test_authors"`
	Issues            map[int]*Issue       `json:"issues"`
	PullRequests      map[int]*PullRequest `json:"pull_requests"`
	Releases          []ReleaseRecord      `json:"releases"`
	EmbargoMerges     []EmbargoMergeRecord `json:"embargo_merges"`
	EventLog          []ProcessedEvent     `json:"event_log"`
}

// NewLedgerState initializes an empty deterministic LedgerState.
func NewLedgerState() *LedgerState {
	return &LedgerState{
		Meta: Meta{
			SchemaVersion: SchemaVersion,
			TeamOwnerIDs:  []int64{},
			RedrawHours:   DefaultRedrawHours,
		},
		System: SystemStatus{
			RevertHistory:   []RevertHistoryEntry{},
			PendingRedraws:  []PendingRedraw{},
			ReleaseBlockers: []int{},
		},
		Owners:            make(map[int64]*Owner),
		MachineToOwner:    make(map[int64]int64),
		ClauseTestAuthors: make(map[string][]int64),
		Issues:            make(map[int]*Issue),
		PullRequests:      make(map[int]*PullRequest),
		Releases:          []ReleaseRecord{},
		EmbargoMerges:     []EmbargoMergeRecord{},
		EventLog:          []ProcessedEvent{},
	}
}

// ResolveOwner resolves either a personal owner_id or a linked machine_account_id
// to the canonical personal Owner.
func (s *LedgerState) ResolveOwner(accountID int64) (*Owner, bool) {
	if accountID <= 0 {
		return nil, false
	}
	if ownerID, ok := s.MachineToOwner[accountID]; ok {
		if o, ok2 := s.Owners[ownerID]; ok2 {
			return o, true
		}
	}
	if o, ok := s.Owners[accountID]; ok {
		return o, true
	}
	return nil, false
}

// ResolveOwnerByLogin resolves an owner deterministically by case-insensitive login (used for Closed Test [virtual_name]).
func (s *LedgerState) ResolveOwnerByLogin(login string) (*Owner, bool) {
	want := strings.TrimSpace(strings.ToLower(login))
	if want == "" {
		return nil, false
	}
	var matched *Owner
	for _, o := range s.Owners {
		if strings.TrimSpace(strings.ToLower(o.Login)) == want {
			if matched == nil || o.OwnerID < matched.OwnerID {
				matched = o
			}
		}
	}
	return matched, matched != nil
}

// ResolveEventOwner resolves the acting owner for an event, honoring [virtual_name] closed-test prefixes
// ONLY in closed_test mode and ONLY when posted by the authorized closed_test machine account (or synthetic
// local test events with ActorAccountID == 0), preventing external GitHub users from spoofing owners on public repos.
func (s *LedgerState) ResolveEventOwner(ev Event) (*Owner, bool) {
	if ev.VirtualActor != "" {
		if s.Meta.Mode != ModeClosedTest {
			return nil, false
		}
		if ev.ActorAccountID > 0 {
			authorizedMachine := false
			if s.Meta.ClosedTestMachineAccountID > 0 {
				authorizedMachine = ev.ActorAccountID == s.Meta.ClosedTestMachineAccountID
			} else if _, isLinkedMachine := s.MachineToOwner[ev.ActorAccountID]; isLinkedMachine {
				authorizedMachine = true
			}
			if !authorizedMachine {
				return nil, false
			}
		}
		if o, ok := s.ResolveOwnerByLogin(ev.VirtualActor); ok {
			return o, true
		}
		return nil, false
	}
	if ev.ActorAccountID > 0 {
		if o, ok := s.ResolveOwner(ev.ActorAccountID); ok {
			return o, true
		}
		return nil, false
	}
	if ev.ActorLogin != "" && (s.Meta.Mode == ModeClosedTest || ev.ActorAccountID == 0) {
		if o, ok := s.ResolveOwnerByLogin(ev.ActorLogin); ok {
			return o, true
		}
	}
	return nil, false
}

// EffectiveTestAuthors returns the sorted deduplicated union of explicit
// issue.TestAuthorOwnerIDs and Shape-PR ClauseTestAuthors for all issue clauses.
func (s *LedgerState) EffectiveTestAuthors(issue *Issue) []int64 {
	seen := make(map[int64]struct{})
	for _, id := range issue.TestAuthorOwnerIDs {
		seen[id] = struct{}{}
	}
	for _, clause := range issue.Clauses {
		for _, id := range s.ClauseTestAuthors[clause] {
			seen[id] = struct{}{}
		}
	}
	out := make([]int64, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sortInt64s(out)
	return out
}

// MarshalDeterministicJSON produces canonical, indented, newline-terminated JSON.
func (s *LedgerState) MarshalDeterministicJSON() ([]byte, error) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal ledger state: %w", err)
	}
	return append(b, '\n'), nil
}

// IsSystemArbiter returns true if the event was emitted by Arbiter (accepting legacy is_clerk ledger lines).
func (e Event) IsSystemArbiter() bool {
	return e.IsArbiter || e.LegacyIsClerk
}
