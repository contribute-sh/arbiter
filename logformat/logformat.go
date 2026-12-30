package logformat

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Supported input formats for G8 failure-first structured log extraction.
const (
	FormatAuto   = "auto"
	FormatGoJSON = "go-json"
	FormatPytest = "pytest"
	FormatCargo  = "cargo"
	FormatSealed = "sealed"

	DefaultMaxLines = 120
	DefaultMaxChars = 6000
)

// Options controls bounded failure-first summary rendering.
type Options struct {
	Format   string // "auto" | "go-json" | "pytest" | "cargo" | "sealed"
	MaxLines int    // Default 120 if <= 0
	MaxChars int    // Default 6000 if <= 0
}

// FailedTest captures one failing test case with its package and diagnostic lines.
type FailedTest struct {
	Package     string   `json:"package,omitempty"`
	Name        string   `json:"name"`
	ElapsedSec  float64  `json:"elapsed_sec,omitempty"`
	DiffLines   []string `json:"diff_lines,omitempty"`
	OutputLines []string `json:"output_lines"`
}

// BuildFailure captures package-level compilation or test-binary build errors.
type BuildFailure struct {
	Package string   `json:"package,omitempty"`
	Lines   []string `json:"lines"`
}

// Summary is the structured G8 failure-first extraction result.
type Summary struct {
	Format        string         `json:"format"`
	Status        string         `json:"status"` // "pass" | "fail"
	TotalFailed   int            `json:"total_failed"`
	TotalPassed   int            `json:"total_passed"`
	TotalSkipped  int            `json:"total_skipped"`
	BuildFailures []BuildFailure `json:"build_failures,omitempty"`
	Failures      []FailedTest   `json:"failures"`
	Rendered      string         `json:"rendered"`
}

// FormatFailures parses structured test output (go test -json, pytest, cargo test, or sealed-cases JSON)
// and emits EVERY failing test name, package, and `got != want` diagnostic output FIRST
// into a bounded concise summary so later passing tests can never truncate failure diffs.
func FormatFailures(r io.Reader, opts Options) (*Summary, error) {
	rawBytes, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read test output: %w", err)
	}
	raw := string(rawBytes)
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" || format == FormatAuto {
		format = detectFormat(raw)
	}

	var sum *Summary
	switch format {
	case FormatGoJSON:
		sum = parseGoTestJSON(raw)
	case FormatPytest:
		sum = parsePytest(raw)
	case FormatCargo:
		sum = parseCargo(raw)
	case FormatSealed:
		sum = parseSealedJSON(raw)
	default:
		return nil, fmt.Errorf("unsupported log format %q (expected auto|go-json|pytest|cargo|sealed)", format)
	}

	if sum.TotalFailed > 0 || len(sum.BuildFailures) > 0 || len(sum.Failures) > 0 {
		sum.Status = "fail"
	} else {
		sum.Status = "pass"
	}
	sum.Rendered = renderFailureFirst(sum, opts)
	return sum, nil
}

func detectFormat(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var doc map[string]any
		if err := json.Unmarshal([]byte(trimmed), &doc); err == nil {
			if _, hasFailing := doc["failing_cases"]; hasFailing {
				return FormatSealed
			}
			if _, hasTests := doc["tests"]; hasTests {
				return FormatPytest
			}
		}
	}

	lines := strings.Split(raw, "\n")
	goJSONHits := 0
	cargoJSONHits := 0
	pytestJSON := false
	for _, ln := range lines {
		s := strings.TrimSpace(ln)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			var probe map[string]any
			if err := json.Unmarshal([]byte(s), &probe); err == nil {
				if _, hasAction := probe["Action"]; hasAction {
					goJSONHits++
				} else if probe["type"] == "test" || probe["type"] == "suite" {
					cargoJSONHits++
				} else if _, hasTests := probe["tests"]; hasTests {
					pytestJSON = true
				}
			}
		}
	}
	if goJSONHits > 0 {
		return FormatGoJSON
	}
	if cargoJSONHits > 0 {
		return FormatCargo
	}
	if pytestJSON {
		return FormatPytest
	}
	if strings.Contains(raw, "=== FAILURES ===") ||
		strings.Contains(raw, "short test summary info") ||
		regexp.MustCompile(`(?m)^FAILED\s+\S+::\S+`).MatchString(raw) {
		return FormatPytest
	}
	if strings.Contains(raw, "test result:") ||
		strings.Contains(raw, "stdout ----") ||
		regexp.MustCompile(`(?m)^test\s+\S+\s+\.\.\.\s+(ok|FAILED|ignored)`).MatchString(raw) {
		return FormatCargo
	}
	return FormatGoJSON
}

// --- 0. Sealed Check-Runner JSON Parser ---

func parseSealedJSON(raw string) *Summary {
	sum := &Summary{
		Format:   FormatSealed,
		Failures: []FailedTest{},
	}
	var doc struct {
		Passed       bool   `json:"passed"`
		Stage        string `json:"stage"`
		FailingCases []struct {
			ID     string `json:"id"`
			Source string `json:"source"`
			Clause string `json:"clause"`
			Reason string `json:"reason"`
			Diff   string `json:"diff"`
		} `json:"failing_cases"`
		Summary struct {
			Passed  int `json:"passed"`
			Failed  int `json:"failed"`
			Errors  int `json:"errors"`
			Skipped int `json:"skipped"`
		} `json:"summary"`
		Stage0 *struct {
			Passed     bool `json:"passed"`
			Violations []struct {
				File   string `json:"file"`
				Rule   string `json:"rule"`
				Detail string `json:"detail"`
			} `json:"violations"`
		} `json:"stage0"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &doc); err != nil {
		sum.BuildFailures = append(sum.BuildFailures, BuildFailure{
			Package: "(sealed)",
			Lines:   []string{"failed to parse sealed JSON: " + err.Error()},
		})
		return sum
	}
	sum.TotalPassed = doc.Summary.Passed
	sum.TotalSkipped = doc.Summary.Skipped
	if doc.Stage0 != nil && !doc.Stage0.Passed {
		var lines []string
		for _, v := range doc.Stage0.Violations {
			lines = append(lines, fmt.Sprintf("[%s] %s: %s", v.Rule, v.File, v.Detail))
		}
		sum.BuildFailures = append(sum.BuildFailures, BuildFailure{
			Package: "stage0",
			Lines:   lines,
		})
	}
	for _, fc := range doc.FailingCases {
		var out []string
		if fc.Diff != "" {
			out = append(out, fc.Diff)
		}
		if fc.Reason != "" {
			out = append(out, fc.Reason)
		}
		pkg := fc.Source
		if fc.Clause != "" {
			if pkg != "" {
				pkg += "/" + fc.Clause
			} else {
				pkg = fc.Clause
			}
		}
		sum.Failures = append(sum.Failures, FailedTest{
			Package:     pkg,
			Name:        fc.ID,
			DiffLines:   extractDiffLines(out),
			OutputLines: out,
		})
	}
	sum.TotalFailed = len(sum.Failures)
	if sum.TotalFailed == 0 && (doc.Summary.Failed+doc.Summary.Errors) > 0 {
		sum.TotalFailed = doc.Summary.Failed + doc.Summary.Errors
	}
	return sum
}

// --- 1. Go (`go test -json`) Parser ---

type goTestEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Elapsed float64 `json:"Elapsed"`
	Output  string  `json:"Output"`
}

func parseGoTestJSON(raw string) *Summary {
	sum := &Summary{
		Format:   FormatGoJSON,
		Failures: []FailedTest{},
	}

	type testKey struct {
		pkg  string
		name string
	}
	type testRec struct {
		pkg     string
		name    string
		status  string
		elapsed float64
		outputs []string
		order   int
	}

	tests := make(map[testKey]*testRec)
	pkgOutputs := make(map[string][]string)
	pkgFailed := make(map[string]bool)
	pkgBuildFail := make(map[string]bool)
	var pkgOrder []string
	pkgSeen := make(map[string]bool)
	seq := 0

	trackPkg := func(p string) {
		if !pkgSeen[p] {
			pkgSeen[p] = true
			pkgOrder = append(pkgOrder, p)
		}
	}

	scanner := bufio.NewScanner(strings.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			trackPkg("(build)")
			pkgBuildFail["(build)"] = true
			pkgOutputs["(build)"] = append(pkgOutputs["(build)"], line)
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		trackPkg(ev.Package)

		if ev.Test == "" {
			switch ev.Action {
			case "build-output", "output":
				if clean := cleanOutputLine(ev.Output); clean != "" {
					pkgOutputs[ev.Package] = append(pkgOutputs[ev.Package], clean)
				}
			case "build-fail":
				pkgBuildFail[ev.Package] = true
			case "fail":
				pkgFailed[ev.Package] = true
			}
			continue
		}

		k := testKey{pkg: ev.Package, name: ev.Test}
		rec, ok := tests[k]
		if !ok {
			seq++
			rec = &testRec{pkg: ev.Package, name: ev.Test, order: seq}
			tests[k] = rec
		}
		switch ev.Action {
		case "output":
			if clean := cleanOutputLine(ev.Output); clean != "" {
				rec.outputs = append(rec.outputs, clean)
			}
		case "pass", "fail", "skip":
			rec.status = ev.Action
			rec.elapsed = ev.Elapsed
		}
	}

	failedByPkg := make(map[string]int)
	var failedRecs []*testRec
	for _, rec := range tests {
		switch rec.status {
		case "pass":
			sum.TotalPassed++
		case "skip":
			sum.TotalSkipped++
		case "fail":
			failedRecs = append(failedRecs, rec)
			failedByPkg[rec.pkg]++
		}
	}

	for _, p := range pkgOrder {
		if pkgBuildFail[p] || (pkgFailed[p] && failedByPkg[p] == 0) {
			lines := filterDiagnosticLines(pkgOutputs[p])
			if len(lines) == 0 {
				lines = []string{"package build/execution failed with no additional output"}
			}
			sum.BuildFailures = append(sum.BuildFailures, BuildFailure{
				Package: p,
				Lines:   lines,
			})
		}
	}

	sort.Slice(failedRecs, func(i, j int) bool {
		return failedRecs[i].order < failedRecs[j].order
	})

	hasFailedChild := make(map[testKey]bool)
	for _, rec := range failedRecs {
		parts := strings.Split(rec.name, "/")
		for depth := 1; depth < len(parts); depth++ {
			parent := strings.Join(parts[:depth], "/")
			hasFailedChild[testKey{pkg: rec.pkg, name: parent}] = true
		}
	}

	for _, rec := range failedRecs {
		k := testKey{pkg: rec.pkg, name: rec.name}
		cleaned := stripGoBoilerplate(rec.outputs)
		if hasFailedChild[k] && len(cleaned) == 0 {
			continue
		}
		if len(cleaned) == 0 {
			cleaned = rec.outputs
		}
		diffs := extractDiffLines(cleaned)
		sum.Failures = append(sum.Failures, FailedTest{
			Package:     rec.pkg,
			Name:        rec.name,
			ElapsedSec:  rec.elapsed,
			DiffLines:   diffs,
			OutputLines: cleaned,
		})
	}
	sum.TotalFailed = len(sum.Failures)
	return sum
}

func cleanOutputLine(s string) string {
	return strings.TrimRight(s, "\r\n")
}

func stripGoBoilerplate(lines []string) []string {
	var out []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "=== RUN ") ||
			strings.HasPrefix(t, "=== PAUSE ") ||
			strings.HasPrefix(t, "=== CONT ") ||
			strings.HasPrefix(t, "--- FAIL: ") ||
			strings.HasPrefix(t, "--- PASS: ") ||
			strings.HasPrefix(t, "--- SKIP: ") {
			continue
		}
		out = append(out, strings.TrimLeft(ln, " \t"))
	}
	return out
}

func filterDiagnosticLines(lines []string) []string {
	var out []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || t == "FAIL" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// --- 2. Pytest Parser ---

var (
	pytestFailedSummaryRe = regexp.MustCompile(`^FAILED\s+([^\s]+)(?:\s+-\s+(.*))?$`)
	pytestPassedLineRe    = regexp.MustCompile(`(?m)\bPASSED\b`)
	pytestSkippedLineRe   = regexp.MustCompile(`(?m)\bSKIPPED\b`)
	pytestHeaderRe        = regexp.MustCompile(`^_{3,}\s+(.+?)\s+_{3,}$`)
)

func parsePytest(raw string) *Summary {
	sum := &Summary{
		Format:   FormatPytest,
		Failures: []FailedTest{},
	}

	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var doc struct {
			Tests []struct {
				NodeID  string `json:"nodeid"`
				Outcome string `json:"outcome"`
				Call    struct {
					Longrepr string `json:"longrepr"`
					Crash    struct {
						Message string `json:"message"`
					} `json:"crash"`
				} `json:"call"`
			} `json:"tests"`
		}
		if err := json.Unmarshal([]byte(trimmed), &doc); err == nil && len(doc.Tests) > 0 {
			for _, t := range doc.Tests {
				switch t.Outcome {
				case "passed":
					sum.TotalPassed++
				case "skipped", "xfailed":
					sum.TotalSkipped++
				case "failed", "error":
					var lines []string
					if t.Call.Crash.Message != "" {
						lines = append(lines, strings.Split(strings.TrimSpace(t.Call.Crash.Message), "\n")...)
					}
					if t.Call.Longrepr != "" {
						for _, ln := range strings.Split(t.Call.Longrepr, "\n") {
							if s := strings.TrimSpace(ln); s != "" {
								lines = append(lines, s)
							}
						}
					}
					pkg, name := splitPytestNodeID(t.NodeID)
					sum.Failures = append(sum.Failures, FailedTest{
						Package:     pkg,
						Name:        name,
						DiffLines:   extractDiffLines(lines),
						OutputLines: dedupLines(lines),
					})
				}
			}
			sum.TotalFailed = len(sum.Failures)
			return sum
		}
	}

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	byName := make(map[string]*FailedTest)
	var order []string

	ensureFail := func(nodeID string) *FailedTest {
		if ft, ok := byName[nodeID]; ok {
			return ft
		}
		pkg, name := splitPytestNodeID(nodeID)
		ft := &FailedTest{Package: pkg, Name: name}
		byName[nodeID] = ft
		order = append(order, nodeID)
		return ft
	}

	inFailuresSection := false
	var currentFail *FailedTest

	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.Contains(t, "=== FAILURES ===") || strings.Contains(t, "=== ERRORS ===") {
			inFailuresSection = true
			currentFail = nil
			continue
		}
		if strings.Contains(t, "=== short test summary info ===") ||
			(inFailuresSection && strings.HasPrefix(t, "===") && strings.HasSuffix(t, "===")) {
			inFailuresSection = false
			currentFail = nil
		}

		if inFailuresSection {
			if m := pytestHeaderRe.FindStringSubmatch(t); m != nil {
				currentFail = ensureFail(strings.TrimSpace(m[1]))
				continue
			}
			if currentFail != nil && t != "" {
				currentFail.OutputLines = append(currentFail.OutputLines, t)
			}
			continue
		}

		if m := pytestFailedSummaryRe.FindStringSubmatch(t); m != nil {
			nodeID := m[1]
			_, shortName := splitPytestNodeID(nodeID)
			var ft *FailedTest
			if existing, ok := byName[shortName]; ok && nodeID != shortName {
				pkg, name := splitPytestNodeID(nodeID)
				existing.Package = pkg
				existing.Name = name
				byName[nodeID] = existing
				delete(byName, shortName)
				for idx, k := range order {
					if k == shortName {
						order[idx] = nodeID
					}
				}
				ft = existing
			} else {
				ft = ensureFail(nodeID)
			}
			if msg := strings.TrimSpace(m[2]); msg != "" {
				ft.OutputLines = append(ft.OutputLines, msg)
			}
			continue
		}

		if strings.Contains(t, "::") && pytestPassedLineRe.MatchString(t) {
			sum.TotalPassed++
		} else if strings.Contains(t, "::") && pytestSkippedLineRe.MatchString(t) {
			sum.TotalSkipped++
		}
	}

	for _, key := range order {
		ft := byName[key]
		ft.OutputLines = dedupLines(ft.OutputLines)
		ft.DiffLines = extractDiffLines(ft.OutputLines)
		sum.Failures = append(sum.Failures, *ft)
	}
	sum.TotalFailed = len(sum.Failures)
	return sum
}

func splitPytestNodeID(nodeID string) (string, string) {
	if idx := strings.Index(nodeID, "::"); idx >= 0 {
		return nodeID[:idx], nodeID[idx+2:]
	}
	return "", nodeID
}

// --- 3. Cargo Parser ---

var (
	cargoTestLineRe   = regexp.MustCompile(`^test\s+([^\s]+)\s+\.\.\.\s+(ok|FAILED|ignored)`)
	cargoStdoutHeadRe = regexp.MustCompile(`^----\s+([^\s]+)\s+stdout\s+----$`)
)

func parseCargo(raw string) *Summary {
	sum := &Summary{
		Format:   FormatCargo,
		Failures: []FailedTest{},
	}

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	byName := make(map[string]*FailedTest)
	var order []string
	ensureFail := func(name string) *FailedTest {
		if ft, ok := byName[name]; ok {
			return ft
		}
		ft := &FailedTest{Name: name}
		byName[name] = ft
		order = append(order, name)
		return ft
	}

	var currentBlock *FailedTest
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
			var ev struct {
				Type   string `json:"type"`
				Event  string `json:"event"`
				Name   string `json:"name"`
				Stdout string `json:"stdout"`
			}
			if err := json.Unmarshal([]byte(t), &ev); err == nil && ev.Type == "test" {
				switch ev.Event {
				case "ok":
					sum.TotalPassed++
				case "ignored":
					sum.TotalSkipped++
				case "failed":
					ft := ensureFail(ev.Name)
					for _, ol := range strings.Split(ev.Stdout, "\n") {
						if s := strings.TrimSpace(ol); s != "" {
							ft.OutputLines = append(ft.OutputLines, s)
						}
					}
				}
				continue
			}
		}

		if m := cargoStdoutHeadRe.FindStringSubmatch(t); m != nil {
			currentBlock = ensureFail(m[1])
			continue
		}
		if t == "failures:" || strings.HasPrefix(t, "test result:") {
			currentBlock = nil
			continue
		}
		if currentBlock != nil {
			currentBlock.OutputLines = append(currentBlock.OutputLines, t)
			continue
		}

		if m := cargoTestLineRe.FindStringSubmatch(t); m != nil {
			switch m[2] {
			case "ok":
				sum.TotalPassed++
			case "ignored":
				sum.TotalSkipped++
			case "FAILED":
				ensureFail(m[1])
			}
		}
	}

	for _, name := range order {
		ft := byName[name]
		ft.OutputLines = dedupLines(ft.OutputLines)
		ft.DiffLines = extractDiffLines(ft.OutputLines)
		sum.Failures = append(sum.Failures, *ft)
	}
	sum.TotalFailed = len(sum.Failures)
	return sum
}

// --- Shared Failure-First Bounded Renderer ---

func extractDiffLines(lines []string) []string {
	var diffs []string
	for _, ln := range lines {
		low := strings.ToLower(ln)
		if strings.Contains(low, "got") ||
			strings.Contains(low, "want") ||
			strings.Contains(low, "expected") ||
			strings.Contains(low, "actual") ||
			strings.Contains(low, "left:") ||
			strings.Contains(low, "right:") ||
			strings.Contains(low, "assert") ||
			strings.Contains(low, "panic") ||
			strings.HasPrefix(strings.TrimSpace(ln), "E ") ||
			strings.HasPrefix(strings.TrimSpace(ln), "E\t") ||
			strings.Contains(ln, "!=") ||
			strings.Contains(ln, "==") {
			diffs = append(diffs, ln)
		}
	}
	return diffs
}

func dedupLines(lines []string) []string {
	seen := make(map[string]struct{}, len(lines))
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if _, ok := seen[ln]; ok {
			continue
		}
		seen[ln] = struct{}{}
		out = append(out, ln)
	}
	return out
}

func renderFailureFirst(sum *Summary, opts Options) string {
	maxLines := opts.MaxLines
	if maxLines <= 0 {
		maxLines = DefaultMaxLines
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}

	var outLines []string
	charCount := 0
	truncated := false

	appendLine := func(line string) bool {
		if len(outLines) >= maxLines {
			truncated = true
			return false
		}
		addedLen := len(line) + 1
		if charCount+addedLen > maxChars {
			rem := maxChars - charCount - 4
			if rem >= 32 && len(outLines) < maxLines {
				outLines = append(outLines, line[:rem]+"...")
				charCount = maxChars
			}
			truncated = true
			return false
		}
		outLines = append(outLines, line)
		charCount += addedLen
		return true
	}

	header := fmt.Sprintf(
		"STATUS: %s (format=%s, failed=%d, build_failures=%d, passed=%d, skipped=%d)",
		strings.ToUpper(sum.Status), sum.Format, sum.TotalFailed, len(sum.BuildFailures), sum.TotalPassed, sum.TotalSkipped,
	)
	appendLine(header)

	if sum.Status == "pass" {
		appendLine(fmt.Sprintf("All %d executed tests passed (%d skipped).", sum.TotalPassed, sum.TotalSkipped))
		return strings.Join(outLines, "\n") + "\n"
	}

	for _, bf := range sum.BuildFailures {
		if !appendLine(fmt.Sprintf("=== BUILD FAILURE %s ===", bf.Package)) {
			break
		}
		for _, ln := range bf.Lines {
			if !appendLine("  " + ln) {
				break
			}
		}
	}

	if len(sum.Failures) > 0 {
		remainingLines := maxLines - len(outLines) - 2
		if remainingLines < len(sum.Failures)*2 {
			remainingLines = len(sum.Failures) * 2
		}
		perTestBudget := remainingLines / len(sum.Failures)
		if perTestBudget < 3 {
			perTestBudget = 3
		}

		for _, ft := range sum.Failures {
			label := ft.Name
			if ft.Package != "" {
				label = ft.Package + " :: " + ft.Name
			}
			title := fmt.Sprintf("=== FAIL %s ===", label)
			if ft.ElapsedSec > 0 {
				title = fmt.Sprintf("=== FAIL %s (%.2fs) ===", label, ft.ElapsedSec)
			}
			if !appendLine(title) {
				break
			}

			emitted := make(map[string]bool)
			used := 1
			emitDiagnostic := func(ln string) bool {
				if used >= perTestBudget {
					return false
				}
				if emitted[ln] {
					return true
				}
				emitted[ln] = true
				used++
				return appendLine("  " + ln)
			}

			for _, dl := range ft.DiffLines {
				if !emitDiagnostic(dl) {
					break
				}
			}
			for _, ol := range ft.OutputLines {
				if !emitDiagnostic(ol) {
					break
				}
			}
			if len(ft.OutputLines) > len(emitted) && len(outLines) < maxLines {
				_ = appendLine(fmt.Sprintf("  ... (%d additional lines for %s omitted)", len(ft.OutputLines)-len(emitted), ft.Name))
			}
		}
	}

	if truncated {
		outLines = append(outLines, fmt.Sprintf("... [failure-first summary bounded at max_lines=%d max_chars=%d; %d passing tests omitted]", maxLines, maxChars, sum.TotalPassed))
	} else if sum.TotalPassed > 0 {
		outLines = append(outLines, fmt.Sprintf("Passing tests (%d) omitted so failure diagnostics stay at the top.", sum.TotalPassed))
	}

	return strings.Join(outLines, "\n") + "\n"
}
