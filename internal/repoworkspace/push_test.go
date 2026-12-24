package repoworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPushCandidateBranchBeyond64Files(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	if out, err := exec.CommandContext(ctx, "git", "init", "--bare", "-q", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("init bare remote: %v\n%s", err, out)
	}

	sourceRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(sourceRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=base@invalid",
			"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=base@invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(sourceRepo, "add", "README.md")
	run(sourceRepo, "commit", "-qm", "base commit")
	baseSHA := run(sourceRepo, "rev-parse", "HEAD")

	// Prepare agent checkout and create 80 new files (>64 file limit).
	agentRepo := filepath.Join(tmp, "agent")
	if _, err := exec.CommandContext(ctx, "git", "clone", "-q", sourceRepo, agentRepo).CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	run(agentRepo, "checkout", "-q", "--detach", baseSHA)
	for i := 0; i < 80; i++ {
		rel := fmt.Sprintf("pkg/f%03d.go", i)
		full := filepath.Join(agentRepo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(fmt.Sprintf("package pkg\nconst File%03d = %d\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(agentRepo, "add", "pkg")
	run(agentRepo, "commit", "-qm", "create 80 files")

	exportDir := filepath.Join(tmp, "export")
	if err := os.MkdirAll(exportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(agentRepo, "bundle", "create", filepath.Join(exportDir, "candidate.bundle"), baseSHA+"..HEAD")

	boxRepo := filepath.Join(tmp, "box-work")
	res, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:      sourceRepo,
		BaseSHA:         baseSHA,
		ExportDir:       exportDir,
		WorkRepoDir:     boxRepo,
		AllowedPrefixes: []string{"pkg/"},
	})
	if err != nil {
		t.Fatalf("CollectBundleCandidate failed: %v", err)
	}
	if len(res.ChangedPaths) != 80 {
		t.Fatalf("ChangedPaths = %d, want 80", len(res.ChangedPaths))
	}

	headBranch := "summa42/issue-77-0123456789abcdef"
	if err := PushCandidateBranch(ctx, PushBranchOptions{
		WorkRepoDir: boxRepo,
		Candidate:   res.Candidate,
		RemoteURL:   bareRemote,
		HeadBranch:  headBranch,
		Token:       "secret-install-token",
	}); err != nil {
		t.Fatalf("PushCandidateBranch failed: %v", err)
	}

	pushedSHA := run(bareRemote, "rev-parse", "refs/heads/"+headBranch)
	if pushedSHA != res.Candidate.CandidateSHA {
		t.Fatalf("remote head = %s, want %s", pushedSHA, res.Candidate.CandidateSHA)
	}
}

func TestGitPushRefusesForceOverwriteAndCredentialsStayOutOfRepo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	if out, err := exec.CommandContext(ctx, "git", "init", "--bare", "-q", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("init bare remote: %v\n%s", err, out)
	}

	sourceRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(sourceRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=base@invalid",
			"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=base@invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "code.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(sourceRepo, "add", "code.go")
	run(sourceRepo, "commit", "-qm", "base")
	baseSHA := run(sourceRepo, "rev-parse", "HEAD")

	c1, err := PrepareCandidate(ctx, sourceRepo, baseSHA, []string{"code.go"}, []Edit{{Path: "code.go", Content: "package b\n"}})
	if err != nil {
		t.Fatal(err)
	}
	headBranch := "summa42/issue-78-0123456789abcdef"
	token := "very-secret-github-token-xyz"
	if err := PushCandidateBranch(ctx, PushBranchOptions{
		WorkRepoDir: sourceRepo,
		Candidate:   c1,
		RemoteURL:   bareRemote,
		HeadBranch:  headBranch,
		Token:       token,
	}); err != nil {
		t.Fatalf("initial push failed: %v", err)
	}

	// Verify credentials never persisted into .git/config or remotes.
	cfgRaw, err := os.ReadFile(filepath.Join(sourceRepo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgRaw), token) || strings.Contains(string(cfgRaw), bareRemote) {
		t.Fatalf("push leaked token or remote into .git/config:\n%s", cfgRaw)
	}

	// Attempting to push a DIFFERENT candidate onto an existing branch must refuse without overwriting!
	otherRepo := filepath.Join(tmp, "other-work")
	if _, err := exec.CommandContext(ctx, "git", "clone", "-q", sourceRepo, otherRepo).CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	run(otherRepo, "checkout", "-q", "--detach", baseSHA)
	c2, err := PrepareCandidate(ctx, otherRepo, baseSHA, []string{"code.go"}, []Edit{{Path: "code.go", Content: "package c\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := PushCandidateBranch(ctx, PushBranchOptions{
		WorkRepoDir: otherRepo,
		Candidate:   c2,
		RemoteURL:   bareRemote,
		HeadBranch:  headBranch,
		Token:       token,
	}); err == nil {
		t.Fatal("expected PushCandidateBranch to refuse overwriting existing branch with different commit")
	}
	stillSHA := run(bareRemote, "rev-parse", "refs/heads/"+headBranch)
	if stillSHA != c1.CandidateSHA {
		t.Fatalf("existing remote ref mutated from %s to %s", c1.CandidateSHA, stillSHA)
	}
}

func TestPushRefusesBranchCreatedConcurrently(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, realGit, "init", "--bare", "-q", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("init bare remote: %v\n%s", err, out)
	}
	sourceRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(sourceRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, realGit, append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=base@invalid",
			"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=base@invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "code.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(sourceRepo, "add", "code.go")
	run(sourceRepo, "commit", "-qm", "base")
	baseSHA := run(sourceRepo, "rev-parse", "HEAD")
	candidate, err := PrepareCandidate(ctx, sourceRepo, baseSHA, []string{"code.go"}, []Edit{{Path: "code.go", Content: "package b\n"}})
	if err != nil {
		t.Fatal(err)
	}
	headBranch := "summa42/issue-79-0123456789abcdef"

	// A git wrapper that creates the head branch at the candidate's ancestor
	// (baseSHA) right after the create-only ls-remote check has observed it
	// absent: the exact race between check and push. A plain push would
	// fast-forward that branch to the candidate; create-only must refuse.
	wrapperDir := filepath.Join(tmp, "wrapper")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "race-done")
	script := fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ls-remote" ] && [ ! -e %q ]; then
    %q "$@"
    status=$?
    : > %q
    %q -C %q push -q %q %q
    exit $status
  fi
done
exec %q "$@"
`, marker, realGit, marker, realGit, sourceRepo, bareRemote, baseSHA+":refs/heads/"+headBranch, realGit)
	if err := os.WriteFile(filepath.Join(wrapperDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err = PushCandidateBranch(ctx, PushBranchOptions{
		WorkRepoDir: sourceRepo,
		Candidate:   candidate,
		RemoteURL:   bareRemote,
		HeadBranch:  headBranch,
		Token:       "test-token",
	})
	if !errors.Is(err, ErrBranchConflict) {
		t.Fatalf("expected ErrBranchConflict for a branch created concurrently at an ancestor, got %v", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("race wrapper never fired, test proves nothing: %v", statErr)
	}
	if got := run(bareRemote, "rev-parse", "refs/heads/"+headBranch); got != baseSHA {
		t.Fatalf("concurrently created branch mutated to %s, want ancestor %s", got, baseSHA)
	}
}

func TestCandidateDiffBytesCountsNewBlobsAndSkipsSensitiveDeletion(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=base@invalid",
			"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=base@invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "code.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env.example"), []byte("TOKEN=example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "code.go", ".env.example")
	run("commit", "-qm", "base")
	baseSHA := run("rev-parse", "HEAD")
	candidate, err := PrepareCandidate(ctx, repo, baseSHA,
		[]string{".env.example", "code.go"},
		[]Edit{{Path: ".env.example", Delete: true}, {Path: "code.go", Content: "package b\n"}})
	if err != nil {
		t.Fatal(err)
	}
	total, err := CandidateDiffBytes(ctx, repo, candidate)
	if err != nil {
		t.Fatalf("CandidateDiffBytes refused a sensitive-path deletion: %v", err)
	}
	if want := len("package b\n"); total != want {
		t.Fatalf("CandidateDiffBytes = %d, want %d (new blob only, deletion counts 0)", total, want)
	}
}
