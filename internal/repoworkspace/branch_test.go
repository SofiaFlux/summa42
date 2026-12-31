package repoworkspace

import (
	"context"
	"testing"
)

func TestResolveBranchCommit(t *testing.T) {
	cfg := sourceFixture(t)
	gitTest(t, cfg.LocalPath, "branch", "-M", "main")

	sha, err := ResolveBranchCommit(context.Background(), cfg.LocalPath, "main")
	if err != nil {
		t.Fatal(err)
	}
	if sha != cfg.Commit {
		t.Fatalf("ResolveBranchCommit(main) = %s, want %s", sha, cfg.Commit)
	}

	// A missing branch fails; it never falls back to HEAD, which points at
	// the same commit here and would mask the missing branch.
	if _, err := ResolveBranchCommit(context.Background(), cfg.LocalPath, "nope"); err == nil {
		t.Fatal("missing branch resolved, want an error")
	}
	// Names that would resolve to something other than the named branch
	// are refused before rev-parse.
	for _, branch := range []string{"../HEAD", "main@{1}", "main^{tree}", "-h", ""} {
		if _, err := ResolveBranchCommit(context.Background(), cfg.LocalPath, branch); err == nil {
			t.Fatalf("branch %q resolved, want an error", branch)
		}
	}
}
