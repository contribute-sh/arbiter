package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/contribute-sh/arbiter/ledger"
)

var (
	plainSemverRe = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?$`)
	zeroVersionRe = regexp.MustCompile(`(?:^|[^0-9])0\.0\.0(?:[^0-9]|$)`)
)

// TrialRecord captures one independent unaided user/agent trial run for the automated release gate (#15, #17).
type TrialRecord struct {
	TrialID     string     `json:"trial_id"`
	Runner      string     `json:"runner,omitempty"`
	OwnerID     int64      `json:"owner_id,omitempty"`
	Passed      bool       `json:"passed"`
	Unaided     bool       `json:"unaided"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	Notes       string     `json:"notes,omitempty"`
}

// TrialsDocument accepts either a bare array `[TrialRecord,...]` or an object with trials + optional case results & soak_started_at.
type TrialsDocument struct {
	Trials        []TrialRecord     `json:"trials"`
	Cases         map[string]string `json:"cases,omitempty"`
	SoakStartedAt *time.Time        `json:"soak_started_at,omitempty"`
}

// ParseTrialsJSON parses `--trials <trials.json>`.
func ParseTrialsJSON(raw []byte) (*TrialsDocument, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("empty trials JSON")
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []TrialRecord
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, fmt.Errorf("parse trials array: %w", err)
		}
		return &TrialsDocument{Trials: list}, nil
	}
	var doc TrialsDocument
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return nil, fmt.Errorf("parse trials object: %w", err)
	}
	return &doc, nil
}

// ReleaseCheckOptions configures `arbiter check-release`.
type ReleaseCheckOptions struct {
	RepoDir             string
	State               *ledger.LedgerState
	Trials              *TrialsDocument
	Cases               map[string]string // Optional override map case_id -> "pass"|"fail" (e.g. from run_sealed_cases.py)
	BinaryCmd           []string          // Optional explicit binary invocation (defaults to harness/config.json or bin/*)
	BinaryVersionOutput string            // Pre-captured `--version` stdout from sandboxed check-runner@sha256 (avoids host execution!)
	DisableHostExec     bool              // Fail closed instead of executing repository binaries on the host
	SoakHours           float64           // Default 72
	Now                 time.Time
}

// ReleaseCheckReport is the deterministic output of `arbiter check-release`.
type ReleaseCheckReport struct {
	Ready                bool              `json:"ready"`
	Version              string            `json:"version,omitempty"`
	ProposedTag          string            `json:"proposed_tag,omitempty"`
	BinaryVersionOutput  string            `json:"binary_version_output,omitempty"`
	RequiredClausesTotal int               `json:"required_clauses_total"`
	RequiredClausesPass  int               `json:"required_clauses_passed"`
	ClauseStatus         map[string]string `json:"clause_status"`
	ReadmeBuildSection   bool              `json:"readme_build_section"`
	ReadmeUsageSection   bool              `json:"readme_usage_section"`
	IndependentTrials    int               `json:"independent_unaided_trials_passed"`
	ReleaseBlockers      []int             `json:"release_blockers"`
	SoakRequiredHours    float64           `json:"soak_required_hours"`
	SoakElapsedHours     float64           `json:"soak_elapsed_hours"`
	SoakElapsed          bool              `json:"soak_elapsed"`
	SystemStopped        bool              `json:"system_stopped"`
	Codes                []string          `json:"codes"`
	Reasons              []string          `json:"reasons"`
}

// CheckRelease evaluates the automated release gate (#15, #17):
//  1. System is not stopped (and merges not paused)
//  2. 0 release blockers
//  3. 100% of required clauses in `tests/manifest.d/*.json` pass
//  4. `VERSION` matches binary `--version` output (explicitly rejecting `hello 0.0.0`)
//  5. `README.md` has non-empty Build and Usage sections
//  6. >= 2 independent trials passed unaided
//  7. Soak period elapsed (`--soak-hours`, default 72h)
func CheckRelease(ctx context.Context, opts ReleaseCheckOptions) ReleaseCheckReport {
	soakReq := opts.SoakHours
	if soakReq < 0 {
		soakReq = 72
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rep := ReleaseCheckReport{
		Ready:             true,
		ClauseStatus:      map[string]string{},
		ReleaseBlockers:   []int{},
		SoakRequiredHours: soakReq,
		Codes:             []string{},
		Reasons:           []string{},
	}

	fail := func(code, msg string) {
		rep.Ready = false
		rep.Codes = append(rep.Codes, code)
		rep.Reasons = append(rep.Reasons, msg)
	}

	// 1. State halt & blocker checks.
	if opts.State == nil {
		fail("MISSING_STATE", "ledger state is required")
	} else {
		if opts.State.System.Stopped {
			rep.SystemStopped = true
			fail(ledger.RefusalSystemStopped, fmt.Sprintf("system halted by Stop Holder: %s", opts.State.System.StoppedReason))
		}
		if opts.State.System.MergesPaused {
			fail(ledger.RefusalMergesPaused, fmt.Sprintf("merges paused: %s", opts.State.System.MergesPausedReason))
		}
		blockerSet := make(map[int]struct{})
		for _, num := range opts.State.System.ReleaseBlockers {
			blockerSet[num] = struct{}{}
		}
		for _, issue := range opts.State.Issues {
			if issue.IsReleaseBlocker && issue.Status != ledger.IssueStatusMerged {
				blockerSet[issue.Number] = struct{}{}
			}
		}
		for num := range blockerSet {
			rep.ReleaseBlockers = append(rep.ReleaseBlockers, num)
		}
		sort.Ints(rep.ReleaseBlockers)
		if len(rep.ReleaseBlockers) > 0 {
			fail("RELEASE_BLOCKERS_OPEN", fmt.Sprintf("%d open release blocker(s): %v", len(rep.ReleaseBlockers), rep.ReleaseBlockers))
		}
	}

	// 2. Merge case results map from explicit Cases and Trials.Cases.
	caseStatus := make(map[string]string)
	if opts.Trials != nil {
		for k, v := range opts.Trials.Cases {
			caseStatus[k] = v
		}
	}
	for k, v := range opts.Cases {
		caseStatus[k] = v
	}

	// 3. 100% required clauses in `tests/manifest.d/*.json` pass.
	manifests, err := LoadShardedManifests(opts.RepoDir)
	if err != nil {
		fail("MISSING_SHARDED_MANIFESTS", fmt.Sprintf("failed to load tests/manifest.d/*.json: %v", err))
	} else if len(manifests) == 0 {
		fail("EMPTY_SHARDED_MANIFESTS", "tests/manifest.d/ contains 0 clause manifest files")
	} else {
		for _, m := range manifests {
			if !m.Required {
				rep.ClauseStatus[m.Clause] = "optional"
				continue
			}
			rep.RequiredClausesTotal++
			if len(m.Cases) == 0 {
				rep.ClauseStatus[m.Clause] = "fail"
				fail("REQUIRED_CLAUSE_NO_CASES", fmt.Sprintf("required clause %q lists 0 cases", m.Clause))
				continue
			}
			clauseOK := true
			var missingOrFailed []string
			for _, cid := range m.Cases {
				st, ok := caseStatus[cid]
				if !ok {
					clauseOK = false
					missingOrFailed = append(missingOrFailed, cid+" (missing)")
				} else if st != StatusPass {
					clauseOK = false
					missingOrFailed = append(missingOrFailed, fmt.Sprintf("%s (%s)", cid, st))
				}
			}
			if clauseOK {
				rep.RequiredClausesPass++
				rep.ClauseStatus[m.Clause] = StatusPass
			} else {
				rep.ClauseStatus[m.Clause] = StatusFail
				fail("REQUIRED_CLAUSE_FAILED", fmt.Sprintf("required clause %q failed: %s", m.Clause, strings.Join(missingOrFailed, ", ")))
			}
		}
		if rep.RequiredClausesTotal == 0 {
			fail("NO_REQUIRED_CLAUSES", "tests/manifest.d/*.json defines 0 required clauses")
		}
	}

	// 4. VERSION matches binary `--version` output (explicitly rejects `hello 0.0.0`).
	versionPath := filepath.Join(opts.RepoDir, "VERSION")
	verBytes, err := os.ReadFile(versionPath)
	if err != nil {
		fail("MISSING_VERSION_FILE", fmt.Sprintf("failed to read VERSION file: %v", err))
	} else {
		ver := strings.TrimSpace(string(verBytes))
		rep.Version = ver
		cleanVer := strings.TrimPrefix(ver, "v")
		if ver == "" || !plainSemverRe.MatchString(ver) {
			fail("INVALID_VERSION", fmt.Sprintf("VERSION %q is not valid semver", ver))
		} else if cleanVer == "0.0.0" {
			fail("PLACEHOLDER_VERSION", "VERSION cannot be placeholder 0.0.0")
		} else {
			rep.ProposedTag = "v" + cleanVer
			if strings.TrimSpace(opts.BinaryVersionOutput) != "" {
				rep.BinaryVersionOutput = strings.TrimSpace(opts.BinaryVersionOutput)
				if zeroVersionRe.MatchString(rep.BinaryVersionOutput) {
					fail("PLACEHOLDER_BINARY_VERSION", fmt.Sprintf("binary --version emitted placeholder 0.0.0 (%q)", rep.BinaryVersionOutput))
				}
				if !strings.Contains(rep.BinaryVersionOutput, cleanVer) {
					fail("VERSION_MISMATCH", fmt.Sprintf("binary --version output %q does not match VERSION %q", rep.BinaryVersionOutput, cleanVer))
				}
			} else if opts.DisableHostExec || hasPrivilegedTokenEnv() {
				fail("HOST_EXEC_FORBIDDEN", "refusing to execute repository binary on host (--no-host-exec or privileged token in env); capture `--version` inside check-runner@sha256 and pass --binary-version-output")
			} else {
				binCmd, cmdErr := resolveReleaseBinaryCmd(opts.RepoDir, opts.BinaryCmd)
				if cmdErr != nil {
					fail("MISSING_BINARY", fmt.Sprintf("failed to resolve release binary: %v", cmdErr))
				} else {
					out, runErr := execBinaryVersion(ctx, opts.RepoDir, binCmd)
					rep.BinaryVersionOutput = strings.TrimSpace(out)
					if runErr != nil {
						fail("BINARY_VERSION_EXEC_FAILED", fmt.Sprintf("binary --version failed: %v", runErr))
					} else {
						if zeroVersionRe.MatchString(rep.BinaryVersionOutput) {
							fail("PLACEHOLDER_BINARY_VERSION", fmt.Sprintf("binary --version emitted placeholder 0.0.0 (%q)", rep.BinaryVersionOutput))
						}
						if !strings.Contains(rep.BinaryVersionOutput, cleanVer) {
							fail("VERSION_MISMATCH", fmt.Sprintf("binary --version output %q does not match VERSION %q", rep.BinaryVersionOutput, cleanVer))
						}
					}
				}
			}
		}
	}

	// 5. README.md has non-empty Build and Usage sections.
	readmeBytes, err := os.ReadFile(filepath.Join(opts.RepoDir, "README.md"))
	if err != nil {
		fail("MISSING_README", fmt.Sprintf("failed to read README.md: %v", err))
	} else {
		hasBuild, hasUsage := checkReadmeBuildAndUsage(string(readmeBytes))
		rep.ReadmeBuildSection = hasBuild
		rep.ReadmeUsageSection = hasUsage
		if !hasBuild {
			fail("README_MISSING_BUILD", "README.md is missing a non-empty Build section (e.g. '## Build')")
		}
		if !hasUsage {
			fail("README_MISSING_USAGE", "README.md is missing a non-empty Usage section (e.g. '## Usage')")
		}
	}

	// 6. >= 2 independent trials passed unaided.
	if opts.Trials == nil {
		fail("MISSING_TRIALS", "--trials JSON is required")
	} else {
		independent := make(map[string]bool)
		for i, tr := range opts.Trials.Trials {
			if !tr.Passed || !tr.Unaided {
				continue
			}
			key := strings.TrimSpace(tr.Runner)
			if key == "" && tr.OwnerID > 0 {
				key = fmt.Sprintf("owner:%d", tr.OwnerID)
			}
			if key == "" {
				key = strings.TrimSpace(tr.TrialID)
			}
			if key == "" {
				key = fmt.Sprintf("trial:%d", i)
			}
			independent[strings.ToLower(key)] = true
		}
		rep.IndependentTrials = len(independent)
		if rep.IndependentTrials < 2 {
			fail("INSUFFICIENT_TRIALS", fmt.Sprintf("release requires >= 2 independent unaided passing trials, got %d", rep.IndependentTrials))
		}
	}

	// 7. Soak elapsed (`--soak-hours`).
	var soakStart *time.Time
	if opts.State != nil {
		if opts.State.System.SoakStartedAt != nil && !opts.State.System.SoakStartedAt.IsZero() {
			soakStart = opts.State.System.SoakStartedAt
		} else if opts.State.Meta.LastMainMergeAt != nil && !opts.State.Meta.LastMainMergeAt.IsZero() {
			soakStart = opts.State.Meta.LastMainMergeAt
		} else {
			for _, pr := range opts.State.PullRequests {
				if pr.MergeRecord != nil && !pr.MergeRecord.MergedAt.IsZero() {
					t := pr.MergeRecord.MergedAt.UTC()
					if soakStart == nil || t.After(*soakStart) {
						soakStart = &t
					}
				}
			}
		}
	}
	if soakStart == nil && opts.Trials != nil && opts.Trials.SoakStartedAt != nil && !opts.Trials.SoakStartedAt.IsZero() {
		soakStart = opts.Trials.SoakStartedAt
	}

	if soakReq == 0 {
		rep.SoakElapsed = true
	} else if soakStart == nil {
		rep.SoakElapsed = false
		fail("SOAK_NOT_STARTED", "cannot verify soak window: no main merge or soak_started_at timestamp recorded")
	} else {
		elapsed := now.Sub(soakStart.UTC()).Hours()
		if elapsed < 0 {
			elapsed = 0
		}
		rep.SoakElapsedHours = math.Round(elapsed*100) / 100
		if elapsed+1e-6 >= soakReq {
			rep.SoakElapsed = true
		} else {
			rep.SoakElapsed = false
			fail("SOAK_NOT_ELAPSED", fmt.Sprintf("soak elapsed %.2fh < required %.2fh", rep.SoakElapsedHours, soakReq))
		}
	}

	return rep
}

func resolveReleaseBinaryCmd(repoDir string, explicit []string) ([]string, error) {
	if len(explicit) > 0 {
		return explicit, nil
	}
	cfgPath := filepath.Join(repoDir, "harness", "config.json")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		var cfg struct {
			Command []string `json:"command"`
		}
		if json.Unmarshal(raw, &cfg) == nil && len(cfg.Command) > 0 {
			cmd := append([]string(nil), cfg.Command...)
			if strings.Contains(cmd[0], "/") && !filepath.IsAbs(cmd[0]) {
				cmd[0] = filepath.Join(repoDir, cmd[0])
			}
			return cmd, nil
		}
	}
	binDir := filepath.Join(repoDir, "bin")
	if entries, err := os.ReadDir(binDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			full := filepath.Join(binDir, e.Name())
			info, statErr := os.Stat(full)
			if statErr == nil && info.Mode()&0o111 != 0 {
				return []string{full}, nil
			}
		}
	}
	return nil, fmt.Errorf("no --binary specified, no harness/config.json command, and no executable in bin/")
}

var privilegedEnvKeys = []string{
	"ARBITER_TOKEN",
	"CLERK_TOKEN",
	"ARBITER_APP_PRIVATE_KEY",
	"CLERK_APP_PRIVATE_KEY",
	"GITHUB_TOKEN",
	"GH_TOKEN",
}

func hasPrivilegedTokenEnv() bool {
	for _, key := range privilegedEnvKeys {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func execBinaryVersion(ctx context.Context, repoDir string, binCmd []string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := append(append([]string(nil), binCmd[1:]...), "--version")
	cmd := exec.CommandContext(runCtx, binCmd[0], args...)
	cmd.Dir = repoDir
	// Never inherit host tokens or secrets into a repository binary execution.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"TZ=UTC",
		"LC_ALL=C",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%v (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

var headingLineRe = regexp.MustCompile(`^#{1,4}\s+(.+?)\s*$`)

// checkReadmeBuildAndUsage verifies README.md contains both a Build heading and a Usage heading,
// each followed by at least one non-empty line of content before the next heading or EOF.
func checkReadmeBuildAndUsage(readme string) (hasBuild bool, hasUsage bool) {
	lines := strings.Split(strings.ReplaceAll(readme, "\r\n", "\n"), "\n")
	current := ""
	sectionContent := map[string]bool{}

	for _, raw := range lines {
		ln := strings.TrimSpace(raw)
		if m := headingLineRe.FindStringSubmatch(ln); m != nil {
			title := strings.ToLower(strings.TrimSpace(m[1]))
			switch {
			case title == "build" || strings.HasPrefix(title, "build ") || strings.Contains(title, "building"):
				current = "build"
			case title == "usage" || strings.HasPrefix(title, "usage ") || strings.Contains(title, "how to use"):
				current = "usage"
			default:
				current = ""
			}
			continue
		}
		if current != "" && ln != "" && !strings.HasPrefix(ln, "<!--") {
			sectionContent[current] = true
		}
	}
	return sectionContent["build"], sectionContent["usage"]
}
