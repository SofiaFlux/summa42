package repoworkspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeChildCandidatesDisjointAndOverlappingFailClosed(t *testing.T) {
	ctx, sourceRepo, baseSHA, _ := initBundleTestRepos(t)

	// Child A adds pkg/alpha/a.go; Child B modifies main.go and adds pkg/beta/b.go.
	childRepoA := filepath.Join(t.TempDir(), "child-a")
	Checkout(ctx, Config{LocalPath: sourceRepo, Repository: "o/r", Commit: baseSHA, Paths: []string{"main.go"}}, childRepoA)
	candA, err := PrepareCandidate(ctx, childRepoA, baseSHA, []string{"pkg/alpha/a.go"}, []Edit{
		{Path: "pkg/alpha/a.go", Content: "package alpha\nfunc A() int { return 1 }\n"},
	})
	if err != nil {
		t.Fatal(err)
	}

	childRepoB := filepath.Join(t.TempDir(), "child-b")
	Checkout(ctx, Config{LocalPath: sourceRepo, Repository: "o/r", Commit: baseSHA, Paths: []string{"main.go"}}, childRepoB)
	candB, err := PrepareCandidate(ctx, childRepoB, baseSHA, []string{"pkg/beta/b.go"}, []Edit{
		{Path: "pkg/beta/b.go", Content: "package beta\nfunc B() int { return 2 }\n"},
	})
	if err != nil {
		t.Fatal(err)
	}

	mergedDir := filepath.Join(t.TempDir(), "merged-box")
	merged, paths, err := MergeChildCandidates(ctx, MergeChildOptions{
		SourceRepo:  sourceRepo,
		BaseSHA:     baseSHA,
		DestRepoDir: mergedDir,
		Children: []ChildCandidate{
			{WorkRepoDir: childRepoA, Candidate: candA},
			{WorkRepoDir: childRepoB, Candidate: candB},
		},
	})
	if err != nil {
		t.Fatalf("MergeChildCandidates failed: %v", err)
	}
	if strings.Join(paths, ",") != "pkg/alpha/a.go,pkg/beta/b.go" {
		t.Fatalf("merged paths = %v, want [pkg/alpha/a.go pkg/beta/b.go]", paths)
	}
	if err := VerifyCandidate(ctx, mergedDir, merged); err != nil {
		t.Fatalf("VerifyCandidate(merged) failed: %v", err)
	}

	// Overlapping edits on the same file must fail closed cleanly.
	childRepoC := filepath.Join(t.TempDir(), "child-c")
	Checkout(ctx, Config{LocalPath: sourceRepo, Repository: "o/r", Commit: baseSHA, Paths: []string{"main.go"}}, childRepoC)
	candC, err := PrepareCandidate(ctx, childRepoC, baseSHA, []string{"pkg/alpha/a.go"}, []Edit{
		{Path: "pkg/alpha/a.go", Content: "package alpha\nfunc A() int { return 999 }\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := MergeChildCandidates(ctx, MergeChildOptions{
		SourceRepo:  sourceRepo,
		BaseSHA:     baseSHA,
		DestRepoDir: filepath.Join(t.TempDir(), "merged-overlap"),
		Children: []ChildCandidate{
			{WorkRepoDir: childRepoA, Candidate: candA},
			{WorkRepoDir: childRepoC, Candidate: candC},
		},
	}); !errors.Is(err, ErrOverlappingChildEdits) {
		t.Fatalf("expected ErrOverlappingChildEdits on conflict, got %v", err)
	}
	_ = os.RemoveAll(mergedDir)
}
