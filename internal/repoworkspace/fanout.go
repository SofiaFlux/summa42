package repoworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var ErrOverlappingChildEdits = errors.New("parallel child tasks modified overlapping path")

// ChildCandidate pairs an already-verified child Box work repo and its Candidate commit.
type ChildCandidate struct {
	WorkRepoDir string
	Candidate   Candidate
}

// MergeChildOptions configures deterministic Box-side merging of disjoint child Candidates.
type MergeChildOptions struct {
	SourceRepo         string
	BaseSHA            string
	DestRepoDir        string
	ExtraPipelinePaths []string
	Children           []ChildCandidate
}

// MergeChildCandidates verifies each child Candidate, fails closed on any overlapping path
// or protected pipeline edit, applies every disjoint change onto BaseSHA inside DestRepoDir,
// checks tree hygiene, and produces one Box-authored single-parent Candidate commit.
func MergeChildCandidates(ctx context.Context, opts MergeChildOptions) (Candidate, []string, error) {
	if ctx == nil {
		return Candidate{}, nil, errors.New("merge context is required")
	}
	if !filepath.IsAbs(opts.SourceRepo) || !FullCommit(opts.BaseSHA) || opts.DestRepoDir == "" {
		return Candidate{}, nil, errors.New("absolute source_repo, full base_sha, and dest_repo_dir are required")
	}
	if len(opts.Children) == 0 {
		return Candidate{}, nil, errors.New("at least one child candidate is required")
	}

	seen := map[string]int{}
	seenLower := map[string]string{}
	var allPaths []string

	for idx, ch := range opts.Children {
		if ch.Candidate.BaseSHA != opts.BaseSHA {
			return Candidate{}, nil, fmt.Errorf("child %d base SHA %s differs from %s", idx, ch.Candidate.BaseSHA, opts.BaseSHA)
		}
		if err := VerifyCandidate(ctx, ch.WorkRepoDir, ch.Candidate); err != nil {
			return Candidate{}, nil, fmt.Errorf("verify child %d candidate: %w", idx, err)
		}
		for _, p := range ch.Candidate.ChangedPaths {
			if prev, dup := seen[p]; dup {
				return Candidate{}, nil, fmt.Errorf("%w: %q touched by child %d and child %d", ErrOverlappingChildEdits, p, prev, idx)
			}
			if IsProtectedPipelinePath(p, opts.ExtraPipelinePaths) {
				return Candidate{}, nil, fmt.Errorf("protected pipeline path %q rejected in merged candidate", p)
			}
			if !candidatePath(p) || isSuspiciousRepoControlPath(p) {
				return Candidate{}, nil, fmt.Errorf("forbidden merged candidate path %q", p)
			}
			low := strings.ToLower(p)
			if prevPath, dupCase := seenLower[low]; dupCase && prevPath != p {
				return Candidate{}, nil, fmt.Errorf("case-colliding merged paths %q and %q", prevPath, p)
			}
			seen[p] = idx
			seenLower[low] = p
			allPaths = append(allPaths, p)
		}
	}
	sort.Strings(allPaths)

	if err := os.RemoveAll(opts.DestRepoDir); err != nil {
		return Candidate{}, nil, err
	}
	if err := os.MkdirAll(opts.DestRepoDir, 0o755); err != nil {
		return Candidate{}, nil, err
	}
	if _, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "init", "-q"); err != nil {
		return Candidate{}, nil, err
	}
	if _, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "fetch", "--no-tags", "--no-recurse-submodules", opts.SourceRepo, opts.BaseSHA); err != nil {
		return Candidate{}, nil, err
	}
	if _, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "checkout", "-q", "--detach", opts.BaseSHA); err != nil {
		return Candidate{}, nil, err
	}

	for idx, ch := range opts.Children {
		for _, p := range ch.Candidate.ChangedPaths {
			target := filepath.Join(opts.DestRepoDir, filepath.FromSlash(p))
			entryRaw, err := runSafeGit(ctx, defaultGitTimeout, ch.WorkRepoDir, "ls-tree", "-z", ch.Candidate.CandidateSHA, "--", p)
			if err != nil {
				return Candidate{}, nil, fmt.Errorf("inspect child %d path %q: %w", idx, p, err)
			}
			if len(entryRaw) == 0 {
				if rmErr := os.Remove(target); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return Candidate{}, nil, rmErr
				}
				continue
			}
			header, _, _ := strings.Cut(strings.TrimSuffix(string(entryRaw), "\x00"), "\t")
			fields := strings.Fields(header)
			if len(fields) < 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
				return Candidate{}, nil, fmt.Errorf("child %d path %q must be a regular file blob", idx, p)
			}
			blob, err := runSafeGit(ctx, defaultGitTimeout, ch.WorkRepoDir, "cat-file", "blob", fields[2])
			if err != nil {
				return Candidate{}, nil, err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return Candidate{}, nil, err
			}
			perm := os.FileMode(0o644)
			if fields[0] == "100755" {
				perm = 0o755
			}
			if err := os.WriteFile(target, blob, perm); err != nil {
				return Candidate{}, nil, err
			}
		}
	}

	if _, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "add", "-A"); err != nil {
		return Candidate{}, nil, err
	}
	treeRaw, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "write-tree")
	if err != nil {
		return Candidate{}, nil, err
	}
	candRaw, err := runSafeGitWithEnv(ctx, defaultGitTimeout, opts.DestRepoDir, []string{
		"GIT_AUTHOR_NAME=Summa42",
		"GIT_AUTHOR_EMAIL=summa42@localhost.invalid",
		"GIT_COMMITTER_NAME=Summa42",
		"GIT_COMMITTER_EMAIL=summa42@localhost.invalid",
	}, "commit-tree", strings.TrimSpace(string(treeRaw)), "-p", opts.BaseSHA, "-m", fmt.Sprintf("Merge %d verified child candidates", len(opts.Children)))
	if err != nil {
		return Candidate{}, nil, err
	}
	candSHA := strings.TrimSpace(string(candRaw))
	if _, err := runSafeGit(ctx, defaultGitTimeout, opts.DestRepoDir, "reset", "--hard", "-q", candSHA); err != nil {
		return Candidate{}, nil, err
	}
	if err := CheckTreeHygiene(ctx, opts.DestRepoDir, opts.BaseSHA, candSHA); err != nil {
		return Candidate{}, nil, err
	}
	cand, err := inspectCandidate(ctx, opts.DestRepoDir, opts.BaseSHA, candSHA)
	if err != nil {
		return Candidate{}, nil, err
	}
	return cand, allPaths, nil
}
