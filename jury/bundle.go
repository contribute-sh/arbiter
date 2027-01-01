package jury

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/contribute-sh/arbiter/checks"
	"github.com/contribute-sh/arbiter/gitproof"
)

// BundleOptions configures G1 mandatory prose-stripped review bundle generation.
type BundleOptions struct {
	RepoDir      string
	BaseSHA      string
	HeadSHA      string
	GateJSONPath string
	GateData     map[string]any
}

// TestsRubricAnchor codifies the mandatory Tests=2 coverage & mutation threshold.
type TestsRubricAnchor struct {
	Score                       int    `json:"score"`
	MinDiffCoveragePct          int    `json:"min_diff_coverage_pct"`
	MaxCriticalSurvivingMutants int    `json:"max_critical_surviving_mutants"`
	Rule                        string `json:"rule"`
}

// PassingThresholds codifies the Median-of-3 jury rubric thresholds.
type PassingThresholds struct {
	MinCriterionMedian float64  `json:"min_criterion_median"`
	MinOverallAverage  float64  `json:"min_overall_average"`
	Criteria           []string `json:"criteria"`
}

// RubricAnchors embeds scoring anchors inside every prose-stripped review bundle.
type RubricAnchors struct {
	TestsScore2       TestsRubricAnchor `json:"tests_score_2"`
	PassingThresholds PassingThresholds `json:"passing_thresholds"`
}

// ReviewBundle is the G1 prose-stripped review artifact (`strip_prose=true`).
// Contains ONLY unified code diff + structured Stage 0-2 gate JSON + rubric anchors.
// Explicitly strips PR bodies, commit messages, CLAUDE.md/AGENTS.md, and changelog.d/ prose.
type ReviewBundle struct {
	StripProse        bool                      `json:"strip_prose"`
	BaseSHA           string                    `json:"base_sha"`
	HeadSHA           string                    `json:"head_sha"`
	IncludedFiles     []string                  `json:"included_files"`
	StrippedFiles     []string                  `json:"stripped_files"`
	StrippedChannels  []string                  `json:"stripped_channels"`
	UnifiedDiff       string                    `json:"unified_diff"`
	DiffSHA256        string                    `json:"diff_sha256"`
	HasThreatFindings bool                      `json:"has_threat_findings,omitempty"`
	ThreatFindings    []checks.SanitizerFinding `json:"threat_findings,omitempty"`
	GateResults       map[string]any            `json:"gate_results"`
	RubricAnchors     RubricAnchors             `json:"rubric_anchors"`
}

// CanonicalCriteria lists the 6 quality criteria evaluated by the 3-juror panel.
var CanonicalCriteria = []string{
	"design",
	"simplicity",
	"readability",
	"tests",
	"robustness",
	"consistency",
}

// DefaultRubricAnchors returns the G1/rubric anchors including Tests=2 (>= 90% diff coverage, 0 critical surviving mutants).
func DefaultRubricAnchors() RubricAnchors {
	return RubricAnchors{
		TestsScore2: TestsRubricAnchor{
			Score:                       2,
			MinDiffCoveragePct:          90,
			MaxCriticalSurvivingMutants: 0,
			Rule:                        "Tests=2 requires >= 90% diff coverage AND 0 critical surviving mutants.",
		},
		PassingThresholds: PassingThresholds{
			MinCriterionMedian: 2.0,
			MinOverallAverage:  2.5,
			Criteria:           append([]string(nil), CanonicalCriteria...),
		},
	}
}

// IsStrippedProsePath returns true for files whose prose MUST be stripped from review bundles (G1):
// CLAUDE.md, AGENTS.md, GEMINI.md, COPILOT.md, .cursorrules, .claude/**, .agents/**, changelog.d/**, CHANGELOG.md.
func IsStrippedProsePath(relPath string) bool {
	norm := strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "./")
	low := strings.ToLower(norm)
	base := strings.ToLower(path.Base(norm))

	switch base {
	case "claude.md", "agents.md", "gemini.md", "copilot.md", ".cursorrules", ".clinerules", "changelog.md":
		return true
	}
	if strings.HasPrefix(low, "changelog.d/") ||
		strings.Contains(low, "/changelog.d/") ||
		strings.HasPrefix(low, ".claude/") ||
		strings.HasPrefix(low, ".agents/") ||
		strings.HasPrefix(low, ".cursor/") {
		return true
	}
	return false
}

// sanitizeGateMap strips any prose/PR-body/commit-message keys from gate JSON so
// no untrusted prose channel can leak through gate metadata into the review bundle.
func sanitizeGateMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	forbiddenKeys := map[string]bool{
		"pr_body":         true,
		"pr_title":        true,
		"commit_messages": true,
		"commit_message":  true,
		"commits":         true,
		"issue_body":      true,
		"claude_md":       true,
		"agents_md":       true,
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if forbiddenKeys[strings.ToLower(strings.TrimSpace(k))] {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			out[k] = sanitizeGateMap(sub)
		} else {
			out[k] = v
		}
	}
	return out
}

// BuildReviewBundle constructs the G1 prose-stripped review bundle (`strip_prose=true`).
func BuildReviewBundle(ctx context.Context, opts BundleOptions) (*ReviewBundle, error) {
	if opts.RepoDir == "" || opts.BaseSHA == "" || opts.HeadSHA == "" {
		return nil, fmt.Errorf("repo, base, and head are required")
	}

	baseOID, err := gitproof.ResolveCommit(ctx, opts.RepoDir, opts.BaseSHA)
	if err != nil {
		return nil, err
	}
	headOID, err := gitproof.ResolveCommit(ctx, opts.RepoDir, opts.HeadSHA)
	if err != nil {
		return nil, err
	}

	changes, err := gitproof.DiffFiles(ctx, opts.RepoDir, baseOID, headOID)
	if err != nil {
		return nil, err
	}

	included := []string{}
	stripped := []string{}
	for _, fc := range changes {
		if IsStrippedProsePath(fc.Path) {
			stripped = append(stripped, fc.Path)
		} else {
			included = append(included, fc.Path)
		}
	}
	sort.Strings(included)
	sort.Strings(stripped)

	unifiedDiff := ""
	if len(included) > 0 {
		unifiedDiff, err = gitproof.DiffText(ctx, opts.RepoDir, baseOID, headOID, included...)
		if err != nil {
			return nil, err
		}
	}
	threatFindings := checks.ScanTextForThreats("unified_diff", unifiedDiff)
	sanitizedDiff := checks.StripDangerousRunes(unifiedDiff)
	diffSum := sha256.Sum256([]byte(sanitizedDiff))

	gateMap := opts.GateData
	if gateMap == nil && strings.TrimSpace(opts.GateJSONPath) != "" {
		raw, err := os.ReadFile(opts.GateJSONPath)
		if err != nil {
			return nil, fmt.Errorf("read gate json: %w", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse gate json: %w", err)
		}
		gateMap = parsed
	}
	cleanGate := sanitizeGateMap(gateMap)

	return &ReviewBundle{
		StripProse:    true,
		BaseSHA:       baseOID,
		HeadSHA:       headOID,
		IncludedFiles: included,
		StrippedFiles: stripped,
		StrippedChannels: []string{
			"pr_body",
			"pr_title",
			"commit_messages",
			"CLAUDE.md",
			"AGENTS.md",
			"changelog.d/",
		},
		UnifiedDiff:       sanitizedDiff,
		DiffSHA256:        "sha256:" + hex.EncodeToString(diffSum[:]),
		HasThreatFindings: len(threatFindings) > 0,
		ThreatFindings:    threatFindings,
		GateResults:       cleanGate,
		RubricAnchors:     DefaultRubricAnchors(),
	}, nil
}
