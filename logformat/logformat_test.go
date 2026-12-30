package logformat

import (
	"fmt"
	"strings"
	"testing"
)

func TestFormatFailuresGoJSONSurfacesEarlyFailAbove125Passing(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"Action":"run","Package":"example/p","Test":"TestEarlyFail"}` + "\n")
	b.WriteString(`{"Action":"output","Package":"example/p","Test":"TestEarlyFail","Output":"    early_test.go:12: got 403 != want 200\n"}` + "\n")
	b.WriteString(`{"Action":"fail","Package":"example/p","Test":"TestEarlyFail","Elapsed":0.01}` + "\n")
	for i := 1; i <= 125; i++ {
		b.WriteString(fmt.Sprintf(`{"Action":"run","Package":"example/p","Test":"TestPass%03d"}`+"\n", i))
		b.WriteString(fmt.Sprintf(`{"Action":"output","Package":"example/p","Test":"TestPass%03d","Output":"PASS_NOISE_%03d\n"}`+"\n", i, i))
		b.WriteString(fmt.Sprintf(`{"Action":"pass","Package":"example/p","Test":"TestPass%03d","Elapsed":0.01}`+"\n", i))
	}

	sum, err := FormatFailures(strings.NewReader(b.String()), Options{Format: FormatAuto})
	if err != nil {
		t.Fatalf("FormatFailures failed: %v", err)
	}
	if sum.Status != "fail" || sum.TotalFailed != 1 || sum.TotalPassed != 125 {
		t.Fatalf("unexpected counts: %+v", sum)
	}
	lines := strings.Split(strings.TrimSpace(sum.Rendered), "\n")
	topN := min(len(lines), 6)
	topLines := strings.Join(lines[:topN], "\n")
	if !strings.Contains(topLines, "TestEarlyFail") || !strings.Contains(topLines, "got 403 != want 200") {
		t.Fatalf("early failure not surfaced at top:\n%s", sum.Rendered)
	}
	if strings.Contains(sum.Rendered, "PASS_NOISE_125") {
		t.Fatalf("passing log noise leaked into failure-first summary")
	}
}

func TestFormatFailuresPytestAndCargo(t *testing.T) {
	pyRaw := "=== FAILURES ===\n___ test_early ___\nE   AssertionError: got 'a' != want 'b'\n=== short test summary info ===\nFAILED tests/test_x.py::test_early - AssertionError: got 'a' != want 'b'\n"
	sumPy, err := FormatFailures(strings.NewReader(pyRaw), Options{Format: FormatAuto})
	if err != nil || sumPy.Format != FormatPytest || sumPy.TotalFailed != 1 || !strings.Contains(sumPy.Rendered, "got 'a' != want 'b'") {
		t.Fatalf("unexpected pytest summary: %+v err=%v", sumPy, err)
	}

	cargoRaw := "test early_fail ... FAILED\ntest pass_one ... ok\n---- early_fail stdout ----\nleft: 1, right: 2\nfailures:\ntest result: FAILED. 1 passed; 1 failed;\n"
	sumRs, err := FormatFailures(strings.NewReader(cargoRaw), Options{Format: FormatAuto})
	if err != nil || sumRs.Format != FormatCargo || sumRs.TotalFailed != 1 || sumRs.TotalPassed != 1 || !strings.Contains(sumRs.Rendered, "left: 1, right: 2") {
		t.Fatalf("unexpected cargo summary: %+v err=%v", sumRs, err)
	}
}

func TestFormatFailuresSealedJSON(t *testing.T) {
	raw := `{
  "passed": false,
  "stage": "exec",
  "failing_cases": [
    {"id": "fresh/c03-double-open", "source": "fresh", "clause": "C03", "reason": "stdout mismatch", "diff": "got '{x}' != want 'error'"}
  ],
  "summary": {"total": 101, "passed": 100, "failed": 1, "errors": 0, "skipped": 0}
}`
	sum, err := FormatFailures(strings.NewReader(raw), Options{Format: FormatAuto})
	if err != nil {
		t.Fatalf("FormatFailures sealed failed: %v", err)
	}
	if sum.Format != FormatSealed || sum.Status != "fail" || sum.TotalFailed != 1 || sum.TotalPassed != 100 {
		t.Fatalf("unexpected sealed summary: %+v", sum)
	}
	if !strings.Contains(sum.Rendered, "fresh/c03-double-open") || !strings.Contains(sum.Rendered, "got '{x}' != want 'error'") {
		t.Fatalf("missing failing case in rendered output:\n%s", sum.Rendered)
	}
}
