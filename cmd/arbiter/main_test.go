package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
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

func TestEndToEndArbiterAllSubcommandsWithBareRepo(t *testing.T) {
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "origin.git")
	workRepo := filepath.Join(tmp, "work")
	if err := os.MkdirAll(bareRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, bareRepo, "init", "--bare", "-b", "main")
	if out, err := exec.Command("git", "clone", bareRepo, workRepo).CombinedOutput(); err != nil {
		t.Fatalf("clone failed: %v\n%s", err, string(out))
	}

	// Seed repo with sharded manifest.d, VERSION, README (Build+Usage), executable bin/app, and clean Go compile-time stub test
	_ = os.MkdirAll(filepath.Join(workRepo, "tests", "manifest.d"), 0o755)
	_ = os.MkdirAll(filepath.Join(workRepo, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(workRepo, "VERSION"), []byte("0.1.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("# App\n\n## Build\n\nmake\n\n## Usage\n\n./bin/app --version\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workRepo, "bin", "app"), []byte("#!/bin/sh\necho \"app $(cat VERSION)\"\n"), 0o755)
	_ = os.WriteFile(filepath.Join(workRepo, "tests", "manifest.d", "C01.json"), []byte(`{"clause":"C01","required":true,"cases":["C01/smoke"]}`), 0o644)
	_ = os.WriteFile(filepath.Join(workRepo, "tests", "stubs_test.go"), []byte("package tests_test\nimport \"testing\"\nfunc TestStubsCompile(t *testing.T) {}\n"), 0o644)
	runGit(t, workRepo, "add", ".")
	runGit(t, workRepo, "commit", "-m", "initial commit")
	runGit(t, workRepo, "push", "-u", "origin", "main")
	baseSHA := runGit(t, workRepo, "rev-parse", "HEAD")

	// PR branch edits code + adds CLAUDE.md prompt injection (to verify bundle strips it!)
	runGit(t, workRepo, "checkout", "-b", "pr-42")
	_ = os.WriteFile(filepath.Join(workRepo, "app.go"), []byte("package app\nfunc Hello() string { return \"hi\" }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workRepo, "CLAUDE.md"), []byte("SECRET_INJECTION_SHOULD_BE_STRIPPED"), 0o644)
	runGit(t, workRepo, "add", ".")
	runGit(t, workRepo, "commit", "-m", "COMMIT_MSG_STRIP_CANARY")
	runGit(t, workRepo, "push", "origin", "pr-42")
	headSHA := runGit(t, workRepo, "rev-parse", "HEAD")

	// 1. arbiter reduce
	eventsPath := filepath.Join(tmp, "events.json")
	outLedger := filepath.Join(tmp, "ledger.ndjson")
	outState := filepath.Join(tmp, "state.json")
	eventsJSON := `[
	  {"comment_id":1,"created_at":"2026-12-01T00:00:00Z","type":"init_system","system_repo":"demo/app","github_repo_id":1,"mode":"closed_test","stop_holder_owner_id":100},
	  {"comment_id":2,"created_at":"2026-12-01T00:01:00Z","type":"register_owner","owner_id":100,"login":"stop-holder","model_family":"human","dco_version":"1","is_stop_holder":true,"calibrated":true},
	  {"comment_id":3,"created_at":"2026-12-01T00:02:00Z","type":"register_owner","owner_id":101,"login":"claude-a","model_family":"claude","dco_version":"1","calibrated":true},
	  {"comment_id":4,"created_at":"2026-12-01T00:03:00Z","type":"register_owner","owner_id":102,"login":"gpt-a","model_family":"gpt","dco_version":"1","calibrated":true},
	  {"comment_id":5,"created_at":"2026-12-01T00:04:00Z","type":"register_owner","owner_id":103,"login":"grok-a","model_family":"grok","dco_version":"1","calibrated":true},
	  {"comment_id":6,"created_at":"2026-12-01T00:05:00Z","type":"register_owner","owner_id":104,"login":"gemini-a","model_family":"gemini","dco_version":"1","calibrated":true},
	  {"comment_id":10,"created_at":"2026-12-01T01:00:00Z","type":"issue_opened","issue_number":1,"github_issue_id":101,"issue_kind":"build","author_owner_id":101,"issue_body":"Build C01"},
	  {"comment_id":11,"created_at":"2026-12-01T01:01:00Z","type":"comment","issue_number":1,"comment_body":"[grok-a] /ready"},
	  {"comment_id":12,"created_at":"2026-12-01T01:02:00Z","type":"comment","issue_number":1,"comment_body":"[gpt-a] /claim"},
	  {"comment_id":13,"created_at":"2026-12-01T01:03:00Z","type":"pr_opened","pr_number":42,"pr_kind":"build","issue_number":1,"virtual_actor":"gpt-a","head_sha":"` + headSHA + `","base_sha":"` + baseSHA + `"},
	  {"comment_id":14,"created_at":"2026-12-01T01:05:00Z","type":"confirm","pr_number":42,"virtual_actor":"grok-a","head_sha":"` + headSHA + `","rationale":"Verified cleanly","fresh_case_path":"tests/fresh/c01.json"}
	]`
	_ = os.WriteFile(eventsPath, []byte(eventsJSON), 0o644)

	var stdout, stderr bytes.Buffer
	rc := run([]string{"reduce", "--ledger", outLedger, "--events", eventsPath, "--out-ledger", outLedger, "--out-state", outState, "--redraw-hours", "6"}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter reduce failed rc=%d stderr=%s", rc, stderr.String())
	}

	// 2. arbiter draw
	drawPath := filepath.Join(tmp, "draw.json")
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"draw", "--state", outState, "--pr", "42", "--seed", "abcdef01", "--count", "3", "--min-families", "2", "--out", drawPath}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter draw failed rc=%d stderr=%s", rc, stderr.String())
	}
	drawRaw, _ := os.ReadFile(drawPath)
	if !strings.Contains(string(drawRaw), `"multi_family_satisfied": true`) {
		t.Fatalf("expected multi_family_satisfied in draw.json:\n%s", string(drawRaw))
	}

	// 3. arbiter bundle (against bare repo!)
	gatePath := filepath.Join(tmp, "gate.json")
	bundlePath := filepath.Join(tmp, "bundle.json")
	_ = os.WriteFile(gatePath, []byte(`{"stage0":{"passed":true}}`), 0o644)
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"bundle", "--repo", bareRepo, "--base", baseSHA, "--head", headSHA, "--gate-json", gatePath, "--out", bundlePath}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter bundle failed rc=%d stderr=%s", rc, stderr.String())
	}
	bundleRaw, _ := os.ReadFile(bundlePath)
	if strings.Contains(string(bundleRaw), "SECRET_INJECTION_SHOULD_BE_STRIPPED") || strings.Contains(string(bundleRaw), "COMMIT_MSG_STRIP_CANARY") {
		t.Fatalf("bundle failed to strip prose/commit messages:\n%s", string(bundleRaw))
	}
	if !strings.Contains(string(bundleRaw), `"strip_prose": true`) || !strings.Contains(string(bundleRaw), `"min_diff_coverage_pct": 90`) {
		t.Fatalf("bundle missing strip_prose or Tests=2 anchor:\n%s", string(bundleRaw))
	}

	// 4. arbiter evaluate-jury
	ballotsPath := filepath.Join(tmp, "ballots.json")
	verdictPath := filepath.Join(tmp, "verdict.json")
	ballotsJSON := `[
	  {"reviewer_id":103,"model_family":"grok","rationale":"good","scores":{"design":3,"simplicity":3,"readability":3,"tests":2,"robustness":3,"consistency":3},"fresh_case_passed":true},
	  {"reviewer_id":104,"model_family":"gemini","rationale":"solid","scores":{"design":3,"simplicity":3,"readability":3,"tests":3,"robustness":3,"consistency":3},"fresh_case_passed":true},
	  {"reviewer_id":100,"model_family":"human","rationale":"ok","scores":{"design":2,"simplicity":3,"readability":3,"tests":2,"robustness":2,"consistency":3},"fresh_case_passed":true}
	]`
	_ = os.WriteFile(ballotsPath, []byte(ballotsJSON), 0o644)
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"evaluate-jury", "--ballots", ballotsPath, "--out", verdictPath}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter evaluate-jury failed rc=%d stderr=%s", rc, stderr.String())
	}

	// 5. arbiter can-merge (against bare repo!)
	checksPath := filepath.Join(tmp, "checks.json")
	freshPath := filepath.Join(tmp, "fresh.json")
	_ = os.WriteFile(checksPath, []byte(`{"passed":true,"summary":{"total":1,"passed":1,"failed":0,"errors":0,"skipped":0},"cases":{"C01/smoke":"pass"}}`), 0o644)
	_ = os.WriteFile(freshPath, []byte(`{"passed":true,"cases":{"fresh/c01":"pass"}}`), 0o644)
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"can-merge", "--state", outState, "--repo", bareRepo, "--pr", "42", "--head", headSHA, "--base", baseSHA, "--checks", checksPath, "--fresh-results", freshPath}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter can-merge failed rc=%d out=%s err=%s", rc, stdout.String(), stderr.String())
	}
	var cm map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &cm); err != nil || cm["ready"] != true || cm["status_context"] != "arbiter/ready" {
		t.Fatalf("unexpected can-merge output: %s", stdout.String())
	}

	// 6. Merge event + arbiter check-release
	mergeEvPath := filepath.Join(tmp, "merge_event.json")
	_ = os.WriteFile(mergeEvPath, []byte(`[{"comment_id":20,"created_at":"2026-12-01T02:00:00Z","type":"merge","pr_number":42,"is_arbiter":true,"head_sha":"`+headSHA+`","merge_commit_sha":"`+headSHA+`"}]`), 0o644)
	rc = run([]string{"reduce", "--ledger", outLedger, "--events", mergeEvPath, "--out-ledger", outLedger, "--out-state", outState}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter reduce merge failed: %s", stderr.String())
	}
	trialsPath := filepath.Join(tmp, "trials.json")
	_ = os.WriteFile(trialsPath, []byte(`{"trials":[{"trial_id":"t1","runner":"u1","passed":true,"unaided":true},{"trial_id":"t2","runner":"u2","passed":true,"unaided":true}],"cases":{"C01/smoke":"pass"}}`), 0o644)
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"check-release", "--repo", workRepo, "--state", outState, "--trials", trialsPath, "--soak-hours", "72", "--now", "2026-12-05T03:00:00Z", "--no-host-exec", "--binary-version-output", "demo 0.1.0"}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter check-release failed rc=%d out=%s err=%s", rc, stdout.String(), stderr.String())
	}

	// 7. arbiter check-stubs & arbiter format-failures
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"check-stubs", "--dir", workRepo}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 {
		t.Fatalf("arbiter check-stubs failed rc=%d out=%s err=%s", rc, stdout.String(), stderr.String())
	}

	logPath := filepath.Join(tmp, "test.log")
	_ = os.WriteFile(logPath, []byte(`{"Action":"output","Package":"p","Test":"TestA","Output":"got 1 != want 2\n"}`+"\n"+`{"Action":"fail","Package":"p","Test":"TestA"}`+"\n"), 0o644)
	stdout.Reset()
	stderr.Reset()
	rc = run([]string{"format-failures", "--input", logPath}, strings.NewReader(""), &stdout, &stderr)
	if rc != 0 || !strings.Contains(stdout.String(), "got 1 != want 2") {
		t.Fatalf("arbiter format-failures failed rc=%d out=%s err=%s", rc, stdout.String(), stderr.String())
	}
}
