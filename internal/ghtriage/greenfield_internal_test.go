package ghtriage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// observeReview is the replay check code review and publication share: a
// stored greenfield snapshot that no longer matches a fresh whole-tree
// capture refuses there, whatever field was mutated.
func TestGreenfieldObserveReviewRefusesMutatedSnapshot(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, raw, err)
		}
		return strings.TrimSpace(string(raw))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.example"), []byte("SECRET=hunter2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-qm", "base")
	commit := run("rev-parse", "HEAD")
	ctx := context.Background()
	snap, err := repoworkspace.Capture(ctx, repoworkspace.Config{
		LocalPath: dir, Repository: "o/r", Commit: commit, Greenfield: true})
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "checkout")
	if _, err := repoworkspace.Checkout(ctx, repoworkspace.ReplayConfig(snap, dir), workspace); err != nil {
		t.Fatal(err)
	}
	candidate, err := repoworkspace.PrepareCandidate(ctx, workspace, commit,
		[]string{"code.go"}, []repoworkspace.Edit{{Path: "code.go", Content: "package test\n"}})
	if err != nil {
		t.Fatal(err)
	}
	record := ImplementationRecord{Workspace: workspace, Candidate: candidate}
	input := ImplementationInput{
		Plan:    Plan{Repository: "o/r"},
		Context: snap,
	}
	if err := observeReview(ctx, dir, input, record); err != nil {
		t.Fatalf("observeReview refused the pinned snapshot: %v", err)
	}
	rows := []struct {
		name   string
		mutate func(*repoworkspace.Snapshot)
	}{
		{"another tree_sha", func(s *repoworkspace.Snapshot) { s.TreeSHA = strings.Repeat("b", 40) }},
		{"missing file", func(s *repoworkspace.Snapshot) { s.Files = []repoworkspace.File{} }},
		{"another omission reason", func(s *repoworkspace.Snapshot) { s.Omitted[0].Reason = "not_text" }},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			mutated := input
			mutated.Context = snap
			mutated.Context.Files = append([]repoworkspace.File(nil), snap.Files...)
			mutated.Context.Omitted = append([]repoworkspace.OmittedEntry(nil), snap.Omitted...)
			row.mutate(&mutated.Context)
			if err := observeReview(ctx, dir, mutated, record); err == nil || !strings.Contains(err.Error(), "differs") {
				t.Fatalf("observeReview accepted a mutated snapshot: err = %v", err)
			}
		})
	}
}
