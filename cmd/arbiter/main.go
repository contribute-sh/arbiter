package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/contribute-sh/arbiter/checks"
	"github.com/contribute-sh/arbiter/gitproof"
	"github.com/contribute-sh/arbiter/jury"
	"github.com/contribute-sh/arbiter/ledger"
	"github.com/contribute-sh/arbiter/logformat"
)

const cliVersion = "2.0.0-simplified"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "reduce":
		return runReduce(args[1:], stdin, stdout, stderr)
	case "draw":
		return runDraw(args[1:], stdout, stderr)
	case "bundle":
		return runBundle(args[1:], stdout, stderr)
	case "evaluate-jury":
		return runEvaluateJury(args[1:], stdin, stdout, stderr)
	case "can-merge":
		return runCanMerge(args[1:], stdout, stderr)
	case "check-release":
		return runCheckRelease(args[1:], stdout, stderr)
	case "check-stubs":
		return runCheckStubs(args[1:], stdout, stderr)
	case "format-failures":
		return runFormatFailures(args[1:], stdin, stdout, stderr)
	case "verify-clean-update":
		return runVerifyCleanUpdate(args[1:], stdout, stderr)
	case "eval-checks":
		return runEvalChecks(args[1:], stdin, stdout, stderr)
	case "hash-issue":
		return runHashIssue(args[1:], stdin, stdout, stderr)
	case "version", "--version":
		fmt.Fprintf(stdout, "arbiter %s (schema %s)\n", cliVersion, ledger.SchemaVersion)
		return 0
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: arbiter <command> [flags]

Core 6-Primitive Commands:
  reduce               Deterministically reduce ledger.ndjson + events.json -> out.ndjson + state.json
  draw                 Deterministic SHA-256 multi-family reviewer draw (G2 & G5 exclusions)
  bundle               Build mandatory prose-stripped review bundle (strip_prose=true, G1 + Tests=2 anchor)
  evaluate-jury        Evaluate Median-of-3 multi-family ballots + fresh-case verification
  can-merge            Emit arbiter/ready decision (checks, revert delta, git merge-tree, objections, fresh cases)
  check-release        Automated release gate (manifest.d 100%, VERSION vs --version, README, >=2 trials, soak)

Static & Diagnostic Gates:
  check-stubs          G3 AST ban on runtime ErrNotImplemented in stub smoke tests (+ Go AST safety)
  format-failures      G8 failure-first structured log formatter (go-json, pytest, cargo, sealed)
  verify-clean-update  Verify git merge-tree clean-update proof (merge or linear rebase)
  eval-checks          Run 0-skip 5-check PR evaluator (--stage all|scope|build|issue-tests|no-regressions|size-and-format)
  hash-issue           Normalize issue body and emit sha256:... hash
  version              Print CLI and schema versions`)
}

func writeJSONOutput(outPath string, stdout io.Writer, v any, alsoPrintStdout bool) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if outPath != "" && outPath != "-" {
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		if err := os.WriteFile(outPath, b, 0o644); err != nil {
			return err
		}
		if !alsoPrintStdout {
			return nil
		}
	}
	_, err = stdout.Write(b)
	return err
}

func loadStateFile(path string) (*ledger.LedgerState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	var st ledger.LedgerState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	if st.Owners == nil {
		st.Owners = map[int64]*ledger.Owner{}
	}
	if st.Issues == nil {
		st.Issues = map[int]*ledger.Issue{}
	}
	if st.PullRequests == nil {
		st.PullRequests = map[int]*ledger.PullRequest{}
	}
	return &st, nil
}

func parseOptionalRFC3339(raw string) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("parse RFC3339 timestamp %q: %w", s, err)
	}
	utc := t.UTC()
	return &utc, nil
}

func runReduce(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reduce", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ledgerPath := fs.String("ledger", "", "input ledger NDJSON path (or '-' for stdin)")
	inAlias := fs.String("in", "", "alias for --ledger")
	eventsPath := fs.String("events", "", "new events file (JSON array, {events:[...]}, or NDJSON)")
	outLedger := fs.String("out-ledger", "", "canonical deduplicated sorted NDJSON output path")
	canonAlias := fs.String("canonical-out", "", "alias for --out-ledger")
	outState := fs.String("out-state", "", "materialized state JSON output path (default: stdout)")
	outAlias := fs.String("out", "", "alias for --out-state")
	redrawHours := fs.Float64("redraw-hours", ledger.DefaultRedrawHours, "silent-reviewer redraw window in hours")
	nowStr := fs.String("now", "", "optional RFC3339 UTC evaluation timestamp")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	inFile := *ledgerPath
	if inFile == "" {
		inFile = *inAlias
	}
	canonFile := *outLedger
	if canonFile == "" {
		canonFile = *canonAlias
	}
	stateFile := *outState
	if stateFile == "" {
		stateFile = *outAlias
	}

	nowPtr, err := parseOptionalRFC3339(*nowStr)
	if err != nil {
		fmt.Fprintf(stderr, "reduce: %v\n", err)
		return 2
	}

	var combined []ledger.Event
	if inFile == "-" {
		evs, err := ledger.ParseEventsFlexible(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "parse stdin ledger: %v\n", err)
			return 1
		}
		combined = append(combined, evs...)
	} else if inFile != "" {
		f, err := os.Open(inFile)
		if err != nil {
			// Allow non-existent initial ledger when --events is supplied.
			if !(errors.Is(err, os.ErrNotExist) && *eventsPath != "") {
				fmt.Fprintf(stderr, "open ledger %s: %v\n", inFile, err)
				return 1
			}
		} else {
			evs, pErr := ledger.ParseEventsFlexible(f)
			_ = f.Close()
			if pErr != nil {
				fmt.Fprintf(stderr, "parse ledger %s: %v\n", inFile, pErr)
				return 1
			}
			combined = append(combined, evs...)
		}
	}

	if *eventsPath != "" {
		var r io.Reader = stdin
		if *eventsPath != "-" {
			f, err := os.Open(*eventsPath)
			if err != nil {
				fmt.Fprintf(stderr, "open events %s: %v\n", *eventsPath, err)
				return 1
			}
			defer f.Close()
			r = f
		}
		evs, err := ledger.ParseEventsFlexible(r)
		if err != nil {
			fmt.Fprintf(stderr, "parse events %s: %v\n", *eventsPath, err)
			return 1
		}
		combined = append(combined, evs...)
	}

	if inFile == "" && *eventsPath == "" {
		evs, err := ledger.ParseEventsFlexible(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "parse stdin events: %v\n", err)
			return 1
		}
		combined = append(combined, evs...)
	}

	state, canonBytes, err := ledger.ReduceEventsWithOptions(combined, ledger.ReduceOptions{
		RedrawHours: *redrawHours,
		Now:         nowPtr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "reduce failed: %v\n", err)
		return 1
	}

	if canonFile != "" {
		if dir := filepath.Dir(canonFile); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintf(stderr, "mkdir %s: %v\n", dir, err)
				return 1
			}
		}
		if err := os.WriteFile(canonFile, canonBytes, 0o644); err != nil {
			fmt.Fprintf(stderr, "write out-ledger: %v\n", err)
			return 1
		}
	}

	outBytes, err := state.MarshalDeterministicJSON()
	if err != nil {
		fmt.Fprintf(stderr, "marshal state: %v\n", err)
		return 1
	}
	if stateFile == "" || stateFile == "-" {
		_, _ = stdout.Write(outBytes)
		return 0
	}
	if dir := filepath.Dir(stateFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(stderr, "mkdir %s: %v\n", dir, err)
			return 1
		}
	}
	if err := os.WriteFile(stateFile, outBytes, 0o644); err != nil {
		fmt.Fprintf(stderr, "write out-state: %v\n", err)
		return 1
	}
	return 0
}

func runDraw(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("draw", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", "", "path to state.json from arbiter reduce")
	prNum := fs.Int("pr", 0, "PR number to draw reviewers for")
	seed := fs.String("seed", "", "deterministic hex seed")
	count := fs.Int("count", 3, "number of reviewers to draw")
	minFamilies := fs.Int("min-families", 2, "minimum distinct model families when available (G2)")
	excludeCSV := fs.String("exclude", "", "optional comma-separated owner IDs or logins to exclude")
	nowStr := fs.String("now", "", "optional RFC3339 UTC evaluation timestamp")
	outPath := fs.String("out", "", "output draw JSON path (default: stdout)")
	strict := fs.Bool("strict", false, "exit 1 if fewer than --count eligible reviewers exist")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *statePath == "" || *prNum <= 0 || strings.TrimSpace(*seed) == "" {
		fmt.Fprintln(stderr, "draw requires --state, --pr, and --seed")
		return 2
	}

	st, err := loadStateFile(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "draw: %v\n", err)
		return 1
	}
	nowPtr, err := parseOptionalRFC3339(*nowStr)
	if err != nil {
		fmt.Fprintf(stderr, "draw: %v\n", err)
		return 2
	}
	var evalNow time.Time
	if nowPtr != nil {
		evalNow = *nowPtr
	}

	var extras []string
	for _, s := range strings.Split(*excludeCSV, ",") {
		if t := strings.TrimSpace(s); t != "" {
			extras = append(extras, t)
		}
	}

	res, err := jury.DrawReviewers(jury.DrawOptions{
		State:        st,
		PRNumber:     *prNum,
		Seed:         *seed,
		Count:        *count,
		MinFamilies:  *minFamilies,
		ExtraExclude: extras,
		Now:          evalNow,
	})
	if err != nil {
		fmt.Fprintf(stderr, "draw failed: %v\n", err)
		return 1
	}

	if err := writeJSONOutput(*outPath, stdout, res, false); err != nil {
		fmt.Fprintf(stderr, "write draw output: %v\n", err)
		return 1
	}
	if len(res.Reviewers) == 0 || (*strict && !res.SufficientReviewers) {
		return 1
	}
	return 0
}

func runBundle(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoDir := fs.String("repo", ".", "path to git repository")
	baseSHA := fs.String("base", "", "base commit SHA")
	headSHA := fs.String("head", "", "PR head commit SHA")
	gatePath := fs.String("gate-json", "", "path to structured Stage 0-2 gate JSON")
	outPath := fs.String("out", "", "output review bundle JSON path (default: stdout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *baseSHA == "" || *headSHA == "" {
		fmt.Fprintln(stderr, "bundle requires --base and --head")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	b, err := jury.BuildReviewBundle(ctx, jury.BundleOptions{
		RepoDir:      *repoDir,
		BaseSHA:      *baseSHA,
		HeadSHA:      *headSHA,
		GateJSONPath: *gatePath,
	})
	if err != nil {
		fmt.Fprintf(stderr, "bundle failed: %v\n", err)
		return 1
	}
	if err := writeJSONOutput(*outPath, stdout, b, false); err != nil {
		fmt.Fprintf(stderr, "write bundle output: %v\n", err)
		return 1
	}
	return 0
}

func runEvaluateJury(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("evaluate-jury", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ballotsPath := fs.String("ballots", "-", "path to ballots JSON (or '-' for stdin)")
	minBallots := fs.Int("min-ballots", jury.DefaultMinBallots, "minimum juror ballots")
	minFamilies := fs.Int("min-families", jury.DefaultMinFamilies, "minimum distinct model families")
	requireFresh := fs.Bool("require-fresh-cases", true, "require fresh_case_passed on ballots")
	outPath := fs.String("out", "", "output verdict JSON path (default: stdout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var raw []byte
	var err error
	if *ballotsPath == "" || *ballotsPath == "-" {
		raw, err = io.ReadAll(stdin)
	} else {
		raw, err = os.ReadFile(*ballotsPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "read ballots: %v\n", err)
		return 1
	}

	ballots, fileMinB, fileMinF, err := jury.ParseBallotsJSON(raw)
	if err != nil {
		fmt.Fprintf(stderr, "parse ballots: %v\n", err)
		return 1
	}
	mb := *minBallots
	if fileMinB > 0 {
		mb = fileMinB
	}
	mf := *minFamilies
	if fileMinF > 0 {
		mf = fileMinF
	}

	verdict := jury.EvaluateBallots(ballots, jury.EvalOptions{
		MinBallots:        mb,
		MinFamilies:       mf,
		RequireFreshCases: *requireFresh,
	})
	if err := writeJSONOutput(*outPath, stdout, verdict, false); err != nil {
		fmt.Fprintf(stderr, "write verdict: %v\n", err)
		return 1
	}
	if !verdict.Passed {
		return 1
	}
	return 0
}

func runCanMerge(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("can-merge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", "", "path to state.json")
	repoDir := fs.String("repo", "", "path to local full-history git repository")
	prNum := fs.Int("pr", 0, "PR number")
	headSHA := fs.String("head", "", "PR head commit SHA")
	baseSHA := fs.String("base", "", "base main commit SHA")
	mainRef := fs.String("main-ref", "", "optional main ref (e.g. refs/heads/main)")
	checksPath := fs.String("checks", "", "path to checks JSON report/baselines")
	freshPath := fs.String("fresh-results", "", "path to fresh-case execution results JSON")
	allowAutoRevert := fs.Bool("allow-auto-revert", false, "allow automated Arbiter revert PR with 0 confirmations")
	outPath := fs.String("out", "", "optional path to write JSON decision (always emits JSON to stdout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *statePath == "" || *prNum <= 0 {
		fmt.Fprintln(stderr, "can-merge requires --state and --pr")
		return 2
	}

	st, err := loadStateFile(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "can-merge: %v\n", err)
		return 1
	}

	var checksRaw []byte
	if *checksPath != "" {
		checksRaw, err = os.ReadFile(*checksPath)
		if err != nil {
			fmt.Fprintf(stderr, "read checks %s: %v\n", *checksPath, err)
			return 1
		}
	}
	var freshRaw []byte
	if *freshPath != "" {
		freshRaw, err = os.ReadFile(*freshPath)
		if err != nil {
			fmt.Fprintf(stderr, "read fresh-results %s: %v\n", *freshPath, err)
			return 1
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rep := checks.EvaluateCanMerge(ctx, checks.CanMergeOptions{
		State:           st,
		RepoDir:         *repoDir,
		PRNumber:        *prNum,
		HeadSHA:         *headSHA,
		BaseSHA:         *baseSHA,
		MainRef:         *mainRef,
		ChecksData:      checksRaw,
		FreshData:       freshRaw,
		AllowAutoRevert: *allowAutoRevert,
	})
	if err := writeJSONOutput(*outPath, stdout, rep, true); err != nil {
		fmt.Fprintf(stderr, "write can-merge output: %v\n", err)
		return 1
	}
	if !rep.Ready {
		return 1
	}
	return 0
}

func runCheckRelease(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check-release", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoDir := fs.String("repo", ".", "path to target repository")
	statePath := fs.String("state", "", "path to state.json")
	trialsPath := fs.String("trials", "", "path to independent trials JSON")
	checksPath := fs.String("checks", "", "optional path to test/sealed-case results JSON")
	binaryCmd := fs.String("binary", "", "optional explicit binary command (space-separated) for --version check")
	binaryVersionOut := fs.String("binary-version-output", "", "pre-captured --version output from sandboxed check-runner@sha256 (avoids host execution)")
	noHostExec := fs.Bool("no-host-exec", false, "refuse to execute repository binaries on the host (fail closed unless --binary-version-output is provided)")
	soakHours := fs.Float64("soak-hours", 72, "required soak window in hours")
	nowStr := fs.String("now", "", "optional RFC3339 UTC timestamp for soak calculation")
	outPath := fs.String("out", "", "optional path to write JSON report (always emits JSON to stdout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *statePath == "" || *trialsPath == "" {
		fmt.Fprintln(stderr, "check-release requires --state and --trials")
		return 2
	}

	st, err := loadStateFile(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "check-release: %v\n", err)
		return 1
	}
	trialsRaw, err := os.ReadFile(*trialsPath)
	if err != nil {
		fmt.Fprintf(stderr, "read trials %s: %v\n", *trialsPath, err)
		return 1
	}
	trialsDoc, err := checks.ParseTrialsJSON(trialsRaw)
	if err != nil {
		fmt.Fprintf(stderr, "parse trials: %v\n", err)
		return 1
	}

	var casesMap map[string]string
	if *checksPath != "" {
		raw, err := os.ReadFile(*checksPath)
		if err != nil {
			fmt.Fprintf(stderr, "read checks %s: %v\n", *checksPath, err)
			return 1
		}
		var cp struct {
			Cases map[string]string `json:"cases"`
		}
		if err := json.Unmarshal(raw, &cp); err != nil {
			fmt.Fprintf(stderr, "parse checks %s: %v\n", *checksPath, err)
			return 1
		}
		casesMap = cp.Cases
	}

	nowPtr, err := parseOptionalRFC3339(*nowStr)
	if err != nil {
		fmt.Fprintf(stderr, "check-release: %v\n", err)
		return 2
	}
	var evalNow time.Time
	if nowPtr != nil {
		evalNow = *nowPtr
	}

	var binSlice []string
	if strings.TrimSpace(*binaryCmd) != "" {
		binSlice = strings.Fields(*binaryCmd)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rep := checks.CheckRelease(ctx, checks.ReleaseCheckOptions{
		RepoDir:             *repoDir,
		State:               st,
		Trials:              trialsDoc,
		Cases:               casesMap,
		BinaryCmd:           binSlice,
		BinaryVersionOutput: *binaryVersionOut,
		DisableHostExec:     *noHostExec,
		SoakHours:           *soakHours,
		Now:                 evalNow,
	})
	if err := writeJSONOutput(*outPath, stdout, rep, true); err != nil {
		fmt.Fprintf(stderr, "write check-release output: %v\n", err)
		return 1
	}
	if !rep.Ready {
		return 1
	}
	return 0
}

func runCheckStubs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check-stubs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "repository directory to scan")
	rootAlias := fs.String("root", "", "alias for --dir")
	allowErr := fs.String("allow-err-pkg", "", "comma-separated error-definition packages allowed to reference ErrNotImplemented")
	checkGoSafety := fs.Bool("check-go-safety", true, "also check Stage-0 Go AST safety (init(), //go:linkname, cgo, var IIFE, .s/.c/.h/.syso)")
	allowInit := fs.String("allow-init", "", "comma-separated relative file paths allowed to define func init()")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	scanDir := *dir
	if scanDir == "" {
		scanDir = *rootAlias
	}
	if scanDir == "" {
		scanDir = "."
	}

	opts := checks.StubCheckOptions{
		CheckGoSafety: *checkGoSafety,
	}
	for _, s := range strings.Split(*allowErr, ",") {
		if t := strings.TrimSpace(s); t != "" {
			opts.AllowErrDefPackages = append(opts.AllowErrDefPackages, t)
		}
	}
	for _, s := range strings.Split(*allowInit, ",") {
		if t := strings.TrimSpace(s); t != "" {
			opts.AllowInitFiles = append(opts.AllowInitFiles, t)
		}
	}

	var report checks.StubCheckReport
	if fs.NArg() > 0 {
		sources := make(map[string]string, fs.NArg())
		for _, p := range fs.Args() {
			data, err := os.ReadFile(p)
			if err != nil {
				fmt.Fprintf(stderr, "read %s: %v\n", p, err)
				return 1
			}
			sources[p] = string(data)
		}
		report = checks.CheckStubSmokeTestSources(sources, opts)
	} else {
		var err error
		report, err = checks.CheckStubSmokeTestsDir(scanDir, opts)
		if err != nil {
			fmt.Fprintf(stderr, "check-stubs scan failed: %v\n", err)
			return 1
		}
	}

	if err := writeJSONOutput("", stdout, report, true); err != nil {
		fmt.Fprintf(stderr, "encode check-stubs report: %v\n", err)
		return 1
	}
	if !report.Passed {
		return 1
	}
	return 0
}

func runFormatFailures(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("format-failures", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inputPath := fs.String("input", "", "input test log path (or '-' for stdin)")
	inAlias := fs.String("in", "", "alias for --input")
	format := fs.String("format", logformat.FormatAuto, "input log format: auto|go-json|pytest|cargo|sealed")
	maxLines := fs.Int("max-lines", logformat.DefaultMaxLines, "maximum output lines in bounded summary")
	maxChars := fs.Int("max-chars", logformat.DefaultMaxChars, "maximum output characters in bounded summary")
	asJSON := fs.Bool("json", false, "output structured JSON summary instead of plain text")
	failExit := fs.Bool("fail-on-error", false, "exit 1 when test failures or build failures are detected")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	pathVal := *inputPath
	if pathVal == "" {
		pathVal = *inAlias
	}

	var r io.Reader = stdin
	if pathVal != "" && pathVal != "-" {
		f, err := os.Open(pathVal)
		if err != nil {
			fmt.Fprintf(stderr, "open log input: %v\n", err)
			return 1
		}
		defer f.Close()
		r = f
	}

	sum, err := logformat.FormatFailures(r, logformat.Options{
		Format:   *format,
		MaxLines: *maxLines,
		MaxChars: *maxChars,
	})
	if err != nil {
		fmt.Fprintf(stderr, "format-failures error: %v\n", err)
		return 1
	}

	if *asJSON {
		if err := writeJSONOutput("", stdout, sum, true); err != nil {
			fmt.Fprintf(stderr, "encode summary JSON: %v\n", err)
			return 1
		}
	} else {
		_, _ = io.WriteString(stdout, sum.Rendered)
	}

	if *failExit && sum.Status != "pass" {
		return 1
	}
	return 0
}

func runVerifyCleanUpdate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify-clean-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoDir := fs.String("repo", ".", "path to git repository")
	confirmed := fs.String("confirmed", "", "confirmed head commit SHA")
	extra := fs.String("extra-confirmed", "", "comma-separated previously verified clean-update SHAs")
	head := fs.String("head", "", "new PR head commit SHA")
	base := fs.String("base", "", "new main base commit SHA")
	mainRef := fs.String("main-ref", "", "optional main ref (e.g. refs/heads/main)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var extras []string
	for _, s := range strings.Split(*extra, ",") {
		if t := strings.TrimSpace(s); t != "" {
			extras = append(extras, t)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := gitproof.VerifyCleanUpdate(ctx, gitproof.VerifyOptions{
		RepoDir:             *repoDir,
		ConfirmedHeadSHA:    *confirmed,
		CleanUpdateHeadSHAs: extras,
		NewHeadSHA:          *head,
		NewBaseSHA:          *base,
		MainRef:             *mainRef,
	})
	if res != nil {
		_ = writeJSONOutput("", stdout, res, true)
	}
	if err != nil {
		if errors.Is(err, gitproof.ErrShallowRepository) {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return 3
		}
		fmt.Fprintf(stderr, "verify-clean-update failed: %v\n", err)
		return 1
	}
	if !res.Preserved {
		return 1
	}
	return 0
}

func runEvalChecks(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval-checks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inPath := fs.String("input", "-", "JSON CheckInput path (or '-' for stdin)")
	stage := fs.String("stage", "all", "check stage: all|scope|build|issue-tests|no-regressions|size-and-format")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var data []byte
	var err error
	if *inPath == "-" || *inPath == "" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(*inPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "read check input: %v\n", err)
		return 1
	}
	var ci checks.CheckInput
	if err := json.Unmarshal(data, &ci); err != nil {
		fmt.Fprintf(stderr, "parse CheckInput JSON: %v\n", err)
		return 1
	}
	report := checks.EvaluateStage(ci, *stage)
	if err := writeJSONOutput("", stdout, report, true); err != nil {
		fmt.Fprintf(stderr, "encode report: %v\n", err)
		return 1
	}
	if !report.AllPassed || report.SkippedCount != 0 {
		return 1
	}
	return 0
}

func runHashIssue(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hash-issue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inPath := fs.String("in", "-", "issue body markdown path (or '-' for stdin)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var data []byte
	var err error
	if *inPath == "-" || *inPath == "" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(*inPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "read issue body: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, ledger.HashIssueBody(string(data)))
	return 0
}
