package gitproof

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRun(t *testing.T, dir string, args ...string) string {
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

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyCleanUpdateMergeRebaseSneakyEditAndShallow(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, "a.txt"), "base-a\n")
	writeFile(t, filepath.Join(repo, "b.txt"), "base-b\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-m", "base")

	// PR branch edits a.txt
	gitRun(t, repo, "checkout", "-b", "pr")
	writeFile(t, filepath.Join(repo, "a.txt"), "pr-a\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-m", "pr change")
	confirmedSHA := gitRun(t, repo, "rev-parse", "HEAD")

	// Main advances on disjoint file b.txt
	gitRun(t, repo, "checkout", "main")
	writeFile(t, filepath.Join(repo, "b.txt"), "main-b\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-m", "main advance")
	mainSHA := gitRun(t, repo, "rev-parse", "HEAD")

	// 1. Clean 2-parent merge -> preserved!
	gitRun(t, repo, "checkout", "-b", "pr-merge", confirmedSHA)
	gitRun(t, repo, "merge", "--no-ff", "-m", "merge main", "main")
	mergeHead := gitRun(t, repo, "rev-parse", "HEAD")
	resMerge, err := VerifyCleanUpdate(ctx, VerifyOptions{
		RepoDir: repo, ConfirmedHeadSHA: confirmedSHA, NewHeadSHA: mergeHead, NewBaseSHA: mainSHA, MainRef: "refs/heads/main",
	})
	if err != nil || !resMerge.Preserved || resMerge.UpdateKind != "merge" {
		t.Fatalf("expected clean merge preserved, got res=%+v err=%v", resMerge, err)
	}

	// 2. Clean 1-parent linear rebase -> preserved!
	gitRun(t, repo, "checkout", "-b", "pr-rebase", confirmedSHA)
	gitRun(t, repo, "rebase", "main")
	rebaseHead := gitRun(t, repo, "rev-parse", "HEAD")
	resRebase, err := VerifyCleanUpdate(ctx, VerifyOptions{
		RepoDir: repo, ConfirmedHeadSHA: confirmedSHA, NewHeadSHA: rebaseHead, NewBaseSHA: mainSHA, MainRef: "refs/heads/main",
	})
	if err != nil || !resRebase.Preserved || resRebase.UpdateKind != "rebase" {
		t.Fatalf("expected clean rebase preserved, got res=%+v err=%v", resRebase, err)
	}

	// 3. Sneaky 1-line edit smuggled into merge -> REJECTED (tree_mismatch)!
	gitRun(t, repo, "checkout", "-b", "pr-sneaky", confirmedSHA)
	gitRun(t, repo, "merge", "--no-commit", "--no-ff", "main")
	writeFile(t, filepath.Join(repo, "a.txt"), "pr-a\nbackdoor();\n")
	gitRun(t, repo, "add", "a.txt")
	gitRun(t, repo, "commit", "-m", "sneaky merge")
	sneakyHead := gitRun(t, repo, "rev-parse", "HEAD")
	resSneaky, err := VerifyCleanUpdate(ctx, VerifyOptions{
		RepoDir: repo, ConfirmedHeadSHA: confirmedSHA, NewHeadSHA: sneakyHead, NewBaseSHA: mainSHA,
	})
	if err != nil || resSneaky.Preserved || resSneaky.Reason != "tree_mismatch" {
		t.Fatalf("expected sneaky merge rejected with tree_mismatch, got res=%+v err=%v", resSneaky, err)
	}

	// 4. Strict revert verification
	gitRun(t, repo, "checkout", "main")
	gitRun(t, repo, "merge", "--no-ff", "-m", "merge pr", confirmedSHA)
	mergeM := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "-b", "revert-pr", mergeM)
	gitRun(t, repo, "revert", "-m", "1", "--no-edit", mergeM)
	revertHead := gitRun(t, repo, "rev-parse", "HEAD")
	strictOK, reason, err := VerifyStrictRevert(ctx, repo, mergeM, mergeM, revertHead)
	if err != nil || !strictOK || reason != "strict_revert_tree_match" {
		t.Fatalf("expected strict revert match, got ok=%v reason=%s err=%v", strictOK, reason, err)
	}

	// 5. Shallow clone rejected with ErrShallowRepository
	shallowDir := filepath.Join(t.TempDir(), "shallow")
	cmd := exec.Command("git", "clone", "--depth=1", "file://"+repo, shallowDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shallow clone failed: %v\n%s", err, string(out))
	}
	_, err = VerifyCleanUpdate(ctx, VerifyOptions{
		RepoDir: shallowDir, ConfirmedHeadSHA: mergeM, NewHeadSHA: mergeM, NewBaseSHA: mergeM,
	})
	if !errors.Is(err, ErrShallowRepository) {
		t.Fatalf("expected ErrShallowRepository, got %v", err)
	}
}
