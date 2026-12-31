package repoworkspace

import (
	"context"
	"fmt"
	"strings"
)

// ResolveBranchCommit resolves refs/heads/<branch>^{commit} in the local
// repository at localPath and returns the full commit SHA. It reads the
// local ref only: no fetch, and no fallback to HEAD when the branch is
// missing. The branch name must be a valid ref component, so a value like
// "../HEAD" or "main@{1}" cannot resolve to anything but that branch.
func ResolveBranchCommit(ctx context.Context, localPath, branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", fmt.Errorf("branch name is empty")
	}
	ref := "refs/heads/" + branch
	if _, err := runSafeGit(ctx, defaultGitTimeout, localPath, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("branch %q is not a valid branch name: %w", branch, err)
	}
	out, err := runSafeGit(ctx, defaultGitTimeout, localPath, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s in %s: %w", ref, localPath, err)
	}
	sha := strings.TrimSpace(string(out))
	if !FullCommit(sha) {
		return "", fmt.Errorf("%s in %s resolved to %q, not a full commit", ref, localPath, sha)
	}
	return sha, nil
}
