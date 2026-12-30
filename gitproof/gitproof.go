package gitproof

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// ErrShallowRepository is returned when git rev-parse --is-shallow-repository reports true.
// git merge-tree clean-update proofs require full commit history (fetch-depth: 0).
var ErrShallowRepository = errors.New("shallow repository detected: git merge-tree clean-update proof requires full history (fetch-depth: 0)")

var hexOIDPattern = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// VerifyOptions configures a clean-update confirmation preservation proof.
type VerifyOptions struct {
	RepoDir             string   // Path to local git repository (bare or working tree)
	ConfirmedHeadSHA    string   // Original confirmed commit SHA (C_confirmed)
	CleanUpdateHeadSHAs []string // Optional previously verified clean-update SHAs
	NewHeadSHA          string   // New PR head commit SHA (C_new)
	NewBaseSHA          string   // New main commit SHA (B_new)
	MainRef             string   // Optional ref (e.g. "refs/heads/main"); if set, B_new must be an ancestor of MainRef
}

// ProofResult is the deterministic output of VerifyCleanUpdate.
type ProofResult struct {
	Preserved        bool   `json:"preserved"`
	UpdateKind       string `json:"update_kind"` // "identical" | "merge" | "rebase" | "rejected"
	Reason           string `json:"reason"`
	ConfirmedHeadSHA string `json:"confirmed_head_sha"`
	NewHeadSHA       string `json:"new_head_sha"`
	NewBaseSHA       string `json:"new_base_sha"`
	ExpectedTreeOID  string `json:"expected_tree_oid,omitempty"`
	ActualTreeOID    string `json:"actual_tree_oid,omitempty"`
	Detail           string `json:"detail,omitempty"`
}

func runGit(ctx context.Context, repoDir string, args ...string) (string, string, int, error) {
	fullArgs := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return stdout.String(), stderr.String(), -1, fmt.Errorf("exec git %v: %w", args, err)
		}
	}
	return stdout.String(), stderr.String(), exitCode, err
}

// IsShallowRepository returns true if repoDir is a shallow Git clone.
func IsShallowRepository(ctx context.Context, repoDir string) (bool, error) {
	out, stderr, _, err := runGit(ctx, repoDir, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, fmt.Errorf("git rev-parse --is-shallow-repository: %w (%s)", err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out) == "true", nil
}

// ResolveCommit resolves a git ref or SHA to a full commit OID.
func ResolveCommit(ctx context.Context, repoDir, ref string) (string, error) {
	out, stderr, _, err := runGit(ctx, repoDir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve commit %q: %w (%s)", ref, err, strings.TrimSpace(stderr))
	}
	oid := strings.TrimSpace(out)
	if !hexOIDPattern.MatchString(oid) {
		return "", fmt.Errorf("unexpected commit OID %q for %q", oid, ref)
	}
	return oid, nil
}

func resolveTree(ctx context.Context, repoDir, commitSHA string) (string, error) {
	out, stderr, _, err := runGit(ctx, repoDir, "rev-parse", "--verify", commitSHA+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve tree for %q: %w (%s)", commitSHA, err, strings.TrimSpace(stderr))
	}
	oid := strings.TrimSpace(out)
	if !hexOIDPattern.MatchString(oid) {
		return "", fmt.Errorf("unexpected tree OID %q for %q", oid, commitSHA)
	}
	return oid, nil
}

func isAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	_, stderr, code, err := runGit(ctx, repoDir, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil && code == 0 {
		return true, nil
	}
	if code == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w (%s)", ancestor, descendant, err, strings.TrimSpace(stderr))
}

func commitParents(ctx context.Context, repoDir, commitSHA string) ([]string, error) {
	out, stderr, _, err := runGit(ctx, repoDir, "rev-list", "--parents", "-n", "1", commitSHA)
	if err != nil {
		return nil, fmt.Errorf("git rev-list --parents %s: %w (%s)", commitSHA, err, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) == 0 {
		return nil, fmt.Errorf("empty rev-list output for %s", commitSHA)
	}
	return fields[1:], nil
}

// MergeTreeWriteTree invokes `git merge-tree --write-tree <sha1> <sha2>`.
// Returns (treeOID, rejectReason, detail, error).
func MergeTreeWriteTree(ctx context.Context, repoDir, sha1, sha2 string) (string, string, string, error) {
	out, stderr, code, err := runGit(ctx, repoDir, "merge-tree", "--write-tree", sha1, sha2)
	if err != nil {
		if code == 1 {
			detail := strings.TrimSpace(out)
			if s := strings.TrimSpace(stderr); s != "" {
				if detail != "" {
					detail += "; "
				}
				detail += s
			}
			return "", "merge_conflict", detail, nil
		}
		if strings.Contains(strings.ToLower(stderr), "unrelated histories") {
			return "", "unrelated_histories", strings.TrimSpace(stderr), nil
		}
		return "", "", strings.TrimSpace(stderr), fmt.Errorf("git merge-tree --write-tree %s %s (exit %d): %w (%s)", sha1, sha2, code, err, strings.TrimSpace(stderr))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return "", "", "", fmt.Errorf("empty output from git merge-tree --write-tree")
	}
	treeOID := strings.TrimSpace(lines[0])
	if !hexOIDPattern.MatchString(treeOID) {
		return "", "", "", fmt.Errorf("unexpected tree OID from git merge-tree: %q", treeOID)
	}
	return treeOID, "", "", nil
}

// VerifyCleanMergeable verifies via `git merge-tree --write-tree` that base and head merge cleanly without conflicts.
func VerifyCleanMergeable(ctx context.Context, repoDir, baseSHA, headSHA string) (string, string, string, error) {
	shallow, err := IsShallowRepository(ctx, repoDir)
	if err != nil {
		return "", "", "", err
	}
	if shallow {
		return "", "shallow_repository", ErrShallowRepository.Error(), ErrShallowRepository
	}
	base, err := ResolveCommit(ctx, repoDir, baseSHA)
	if err != nil {
		return "", "", "", err
	}
	head, err := ResolveCommit(ctx, repoDir, headSHA)
	if err != nil {
		return "", "", "", err
	}
	return MergeTreeWriteTree(ctx, repoDir, base, head)
}

// VerifyCleanUpdate proves whether a PR head update (C_confirmed -> C_new) across a
// main advance (B_old -> B_new) is a zero-edit clean update using real `git merge-tree --write-tree`.
//
// Supports BOTH:
//   - 2-parent merge commits (normal or swapped parent order)
//   - Clean 1-parent linear rebases onto B_new
//
// Rejects:
//   - Shallow repositories (returns ErrShallowRepository)
//   - Author pushes / sneaky 1-line edits hidden inside merges or rebases (tree_mismatch)
//   - Resolved merge conflicts (merge_conflict)
//   - Non-linear rebases or octopus merges
func VerifyCleanUpdate(ctx context.Context, opts VerifyOptions) (*ProofResult, error) {
	if opts.RepoDir == "" {
		return nil, fmt.Errorf("RepoDir is required")
	}
	if opts.ConfirmedHeadSHA == "" || opts.NewHeadSHA == "" || opts.NewBaseSHA == "" {
		return nil, fmt.Errorf("ConfirmedHeadSHA, NewHeadSHA, and NewBaseSHA are required")
	}

	shallow, err := IsShallowRepository(ctx, opts.RepoDir)
	if err != nil {
		return nil, err
	}
	if shallow {
		return &ProofResult{
			Preserved:        false,
			UpdateKind:       "rejected",
			Reason:           "shallow_repository",
			ConfirmedHeadSHA: opts.ConfirmedHeadSHA,
			NewHeadSHA:       opts.NewHeadSHA,
			NewBaseSHA:       opts.NewBaseSHA,
			Detail:           ErrShallowRepository.Error(),
		}, ErrShallowRepository
	}

	newHead, err := ResolveCommit(ctx, opts.RepoDir, opts.NewHeadSHA)
	if err != nil {
		return nil, err
	}
	newBase, err := ResolveCommit(ctx, opts.RepoDir, opts.NewBaseSHA)
	if err != nil {
		return nil, err
	}

	rawCandidates := append([]string{opts.ConfirmedHeadSHA}, opts.CleanUpdateHeadSHAs...)
	confirmedCandidates := make([]string, 0, len(rawCandidates))
	confirmedSet := make(map[string]struct{}, len(rawCandidates))
	for _, raw := range rawCandidates {
		if raw == "" {
			continue
		}
		resolved, err := ResolveCommit(ctx, opts.RepoDir, raw)
		if err != nil {
			return nil, err
		}
		if _, dup := confirmedSet[resolved]; !dup {
			confirmedSet[resolved] = struct{}{}
			confirmedCandidates = append(confirmedCandidates, resolved)
		}
	}
	primaryConfirmed := confirmedCandidates[0]

	if opts.MainRef != "" {
		mainCommit, err := ResolveCommit(ctx, opts.RepoDir, opts.MainRef)
		if err != nil {
			return nil, err
		}
		ok, err := isAncestor(ctx, opts.RepoDir, newBase, mainCommit)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           "base_not_on_main",
				ConfirmedHeadSHA: primaryConfirmed,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				Detail:           fmt.Sprintf("base %s is not an ancestor of %s (%s)", newBase, opts.MainRef, mainCommit),
			}, nil
		}
	}

	// Trivial identity case: still verify base+head merge cleanly.
	if _, same := confirmedSet[newHead]; same {
		treeOID, rejectReason, detail, err := MergeTreeWriteTree(ctx, opts.RepoDir, newBase, newHead)
		if err != nil {
			return nil, err
		}
		if rejectReason != "" {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           rejectReason,
				ConfirmedHeadSHA: newHead,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				Detail:           detail,
			}, nil
		}
		actualTree, err := resolveTree(ctx, opts.RepoDir, newHead)
		if err != nil {
			return nil, err
		}
		return &ProofResult{
			Preserved:        true,
			UpdateKind:       "identical",
			Reason:           "same_head_sha",
			ConfirmedHeadSHA: newHead,
			NewHeadSHA:       newHead,
			NewBaseSHA:       newBase,
			ExpectedTreeOID:  treeOID,
			ActualTreeOID:    actualTree,
		}, nil
	}

	baseIsAnc, err := isAncestor(ctx, opts.RepoDir, newBase, newHead)
	if err != nil {
		return nil, err
	}
	if !baseIsAnc {
		return &ProofResult{
			Preserved:        false,
			UpdateKind:       "rejected",
			Reason:           "base_not_ancestor_of_new_head",
			ConfirmedHeadSHA: primaryConfirmed,
			NewHeadSHA:       newHead,
			NewBaseSHA:       newBase,
			Detail:           fmt.Sprintf("new base %s is not an ancestor of new head %s", newBase, newHead),
		}, nil
	}

	actualTree, err := resolveTree(ctx, opts.RepoDir, newHead)
	if err != nil {
		return nil, err
	}

	parents, err := commitParents(ctx, opts.RepoDir, newHead)
	if err != nil {
		return nil, err
	}

	switch len(parents) {
	case 2:
		var prevConfirmed string
		if _, ok := confirmedSet[parents[0]]; ok && parents[1] == newBase {
			prevConfirmed = parents[0]
		} else if _, ok := confirmedSet[parents[1]]; ok && parents[0] == newBase {
			prevConfirmed = parents[1]
		} else {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           "unexpected_merge_parents",
				ConfirmedHeadSHA: primaryConfirmed,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				ActualTreeOID:    actualTree,
				Detail:           fmt.Sprintf("merge parents [%s, %s] do not pair a confirmed head with base %s", parents[0], parents[1], newBase),
			}, nil
		}

		expectedTree, rejectReason, detail, err := MergeTreeWriteTree(ctx, opts.RepoDir, prevConfirmed, newBase)
		if err != nil {
			return nil, err
		}
		if rejectReason != "" {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           rejectReason,
				ConfirmedHeadSHA: prevConfirmed,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				ActualTreeOID:    actualTree,
				Detail:           detail,
			}, nil
		}
		if actualTree != expectedTree {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           "tree_mismatch",
				ConfirmedHeadSHA: prevConfirmed,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				ExpectedTreeOID:  expectedTree,
				ActualTreeOID:    actualTree,
				Detail:           "merge commit tree differs from clean git merge-tree output (extra/sneaky edit detected)",
			}, nil
		}
		return &ProofResult{
			Preserved:        true,
			UpdateKind:       "merge",
			Reason:           "clean_merge_tree_match",
			ConfirmedHeadSHA: prevConfirmed,
			NewHeadSHA:       newHead,
			NewBaseSHA:       newBase,
			ExpectedTreeOID:  expectedTree,
			ActualTreeOID:    actualTree,
		}, nil

	case 1:
		mergesOut, stderr, _, err := runGit(ctx, opts.RepoDir, "rev-list", "--merges", newBase+".."+newHead)
		if err != nil {
			return nil, fmt.Errorf("git rev-list --merges %s..%s: %w (%s)", newBase, newHead, err, strings.TrimSpace(stderr))
		}
		if strings.TrimSpace(mergesOut) != "" {
			return &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           "non_linear_rebase",
				ConfirmedHeadSHA: primaryConfirmed,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				ActualTreeOID:    actualTree,
				Detail:           "found merge commits in B_new..C_new range",
			}, nil
		}

		var lastResult *ProofResult
		for i := len(confirmedCandidates) - 1; i >= 0; i-- {
			cand := confirmedCandidates[i]
			expectedTree, rejectReason, detail, err := MergeTreeWriteTree(ctx, opts.RepoDir, cand, newBase)
			if err != nil {
				return nil, err
			}
			if rejectReason != "" {
				lastResult = &ProofResult{
					Preserved:        false,
					UpdateKind:       "rejected",
					Reason:           rejectReason,
					ConfirmedHeadSHA: cand,
					NewHeadSHA:       newHead,
					NewBaseSHA:       newBase,
					ActualTreeOID:    actualTree,
					Detail:           detail,
				}
				continue
			}
			if actualTree == expectedTree {
				return &ProofResult{
					Preserved:        true,
					UpdateKind:       "rebase",
					Reason:           "clean_rebase_tree_match",
					ConfirmedHeadSHA: cand,
					NewHeadSHA:       newHead,
					NewBaseSHA:       newBase,
					ExpectedTreeOID:  expectedTree,
					ActualTreeOID:    actualTree,
				}, nil
			}
			lastResult = &ProofResult{
				Preserved:        false,
				UpdateKind:       "rejected",
				Reason:           "tree_mismatch",
				ConfirmedHeadSHA: cand,
				NewHeadSHA:       newHead,
				NewBaseSHA:       newBase,
				ExpectedTreeOID:  expectedTree,
				ActualTreeOID:    actualTree,
				Detail:           "rebased tree differs from clean git merge-tree output (author push or sneaky edit detected)",
			}
		}
		return lastResult, nil

	default:
		return &ProofResult{
			Preserved:        false,
			UpdateKind:       "rejected",
			Reason:           "unsupported_parent_count",
			ConfirmedHeadSHA: primaryConfirmed,
			NewHeadSHA:       newHead,
			NewBaseSHA:       newBase,
			ActualTreeOID:    actualTree,
			Detail:           fmt.Sprintf("commit %s has %d parents (expected 1 or 2)", newHead, len(parents)),
		}, nil
	}
}

// FileChange captures a file's diff path, status, and line counts from git diff --numstat.
type FileChange struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // "A", "M", "D", etc.
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// DiffFiles computes exact changed files and line additions/deletions introduced by head
// relative to its merge-base with base using 3-dot range (`base...head`) and `--no-renames -z`.
func DiffFiles(ctx context.Context, repoDir, base, head string) ([]FileChange, error) {
	diffRange := base + "..." + head
	statusOut, stderr, _, err := runGit(ctx, repoDir, "diff", "--no-renames", "-z", "--name-status", diffRange)
	if err != nil {
		return nil, fmt.Errorf("git diff --no-renames -z --name-status %s: %w (%s)", diffRange, err, strings.TrimSpace(stderr))
	}
	statusByPath := make(map[string]string)
	tokens := strings.Split(statusOut, "\x00")
	for i := 0; i+1 < len(tokens); i += 2 {
		st := tokens[i]
		p := tokens[i+1]
		if st == "" || p == "" {
			continue
		}
		statusByPath[p] = st[:1]
	}

	numOut, stderr, _, err := runGit(ctx, repoDir, "diff", "--no-renames", "-z", "--numstat", diffRange)
	if err != nil {
		return nil, fmt.Errorf("git diff --no-renames -z --numstat %s: %w (%s)", diffRange, err, strings.TrimSpace(stderr))
	}
	var changes []FileChange
	for _, rec := range strings.Split(numOut, "\x00") {
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		add, _ := strconv.Atoi(parts[0])
		del, _ := strconv.Atoi(parts[1])
		p := parts[2]
		st := statusByPath[p]
		if st == "" {
			st = "M"
		}
		changes = append(changes, FileChange{
			Path:      p,
			Status:    st,
			Additions: add,
			Deletions: del,
		})
	}
	return changes, nil
}

// DiffText returns the unified diff text introduced by head relative to base (`base...head`)
// with `--no-renames`. If paths are provided, restricts the diff strictly to those paths.
func DiffText(ctx context.Context, repoDir, base, head string, paths ...string) (string, error) {
	diffRange := base + "..." + head
	args := []string{"diff", "--no-renames", diffRange}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	out, stderr, _, err := runGit(ctx, repoDir, args...)
	if err != nil {
		return "", fmt.Errorf("git diff --no-renames %s: %w (%s)", diffRange, err, strings.TrimSpace(stderr))
	}
	return out, nil
}

// VerifyStrictRevert checks via `git merge-tree --write-tree --merge-base=M baseSHA M^1`
// whether headSHA's tree strictly equals the clean reverse-patch of targetMergeSHA onto baseSHA.
func VerifyStrictRevert(ctx context.Context, repoDir, targetMergeSHA, baseSHA, headSHA string) (bool, string, error) {
	shallow, err := IsShallowRepository(ctx, repoDir)
	if err != nil {
		return false, "", err
	}
	if shallow {
		return false, "shallow_repository", ErrShallowRepository
	}
	m, err := ResolveCommit(ctx, repoDir, targetMergeSHA)
	if err != nil {
		return false, "", err
	}
	mParent, err := ResolveCommit(ctx, repoDir, m+"^1")
	if err != nil {
		return false, "", err
	}
	base, err := ResolveCommit(ctx, repoDir, baseSHA)
	if err != nil {
		return false, "", err
	}
	head, err := ResolveCommit(ctx, repoDir, headSHA)
	if err != nil {
		return false, "", err
	}
	actualTree, err := resolveTree(ctx, repoDir, head)
	if err != nil {
		return false, "", err
	}

	out, stderr, code, err := runGit(ctx, repoDir, "merge-tree", "--write-tree", "--merge-base="+m, base, mParent)
	if err != nil {
		if code == 1 {
			return false, "revert_conflict", nil
		}
		return false, "", fmt.Errorf("git merge-tree strict revert %s: %w (%s)", m, err, strings.TrimSpace(stderr))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return false, "", fmt.Errorf("empty output from git merge-tree --write-tree")
	}
	expectedTree := strings.TrimSpace(lines[0])
	if actualTree != expectedTree {
		return false, "revert_tree_mismatch", nil
	}
	return true, "strict_revert_tree_match", nil
}

// FirstParent returns M^1 for commit M.
func FirstParent(ctx context.Context, repoDir, commitSHA string) (string, error) {
	return ResolveCommit(ctx, repoDir, commitSHA+"^1")
}

// ShowFileAtRef reads a file's exact contents from a trusted git ref.
func ShowFileAtRef(ctx context.Context, repoDir, ref, filePath string) ([]byte, error) {
	out, stderr, _, err := runGit(ctx, repoDir, "show", ref+":"+filePath)
	if err != nil {
		return nil, fmt.Errorf("git show %s:%s: %w (%s)", ref, filePath, err, strings.TrimSpace(stderr))
	}
	return []byte(out), nil
}
