package repoworkspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewCandidateContainsCompletePinnedChanges(t *testing.T) {
	cfg, repo := candidateFixture(t)
	base := cfg.Commit
	c, err := PrepareCandidate(t.Context(), repo, base, []string{"code.go", "new.go"}, []Edit{{Path: "code.go", Delete: true}, {Path: "new.go", Content: "package new\n"}})
	if err != nil {
		t.Fatal(err)
	}
	changes, err := ReviewCandidate(t.Context(), repo, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Path != "code.go" || changes[0].Before == nil || changes[0].Before.Content != "old code\n" || changes[0].After != nil || changes[1].Before != nil || changes[1].After.Content != "package new\n" {
		t.Fatalf("%+v", changes)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.go"), []byte("drift"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReviewCandidate(t.Context(), repo, c); err == nil {
		t.Fatal("dirty candidate reviewed")
	}
}
func TestReviewCandidateRejectsOversizedAndInvalidSource(t *testing.T) {
	for _, content := range []string{strings.Repeat("a", MaxReviewBytes+1), "bad\xff"} {
		t.Run("rejected", func(t *testing.T) {
			cfg, repo := candidateFixture(t)
			base := cfg.Commit
			if err := os.WriteFile(filepath.Join(repo, "code.go"), []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := git(t.Context(), repo, "add", "code.go"); err != nil {
				t.Fatal(err)
			}
			if _, err := git(t.Context(), repo, "-c", "user.name=test", "-c", "user.email=test@invalid", "commit", "-qm", "large base"); err != nil {
				t.Fatal(err)
			}
			raw, err := git(t.Context(), repo, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			base = strings.TrimSpace(string(raw))
			c, err := PrepareCandidate(t.Context(), repo, base, []string{"code.go"}, []Edit{{Path: "code.go", Content: "package fixed\n"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReviewCandidate(t.Context(), repo, c); err == nil {
				t.Fatal("unreviewable source accepted")
			}
		})
	}
}

func TestPlanReviewChunksDeterministic(t *testing.T) {
	cfg, repo := candidateFixture(t)
	// PrepareCandidate caps edits at 256 KiB; build the candidate by hand.
	for _, p := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(repo, p), []byte(strings.Repeat("x", 100*1024)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := git(t.Context(), repo, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), repo, "-c", "user.name=test", "-c", "user.email=test@invalid", "commit", "-qm", "candidate"); err != nil {
		t.Fatal(err)
	}
	headRaw, err := git(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	c, err := inspectCandidate(t.Context(), repo, cfg.Commit, strings.TrimSpace(string(headRaw)))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanReview(t.Context(), repo, c, MaxCandidatePaths, MaxCandidateBytes)
	if err != nil {
		t.Fatal(err)
	}
	again, err := PlanReview(t.Context(), repo, c, MaxCandidatePaths, MaxCandidateBytes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.TotalBytes != 300*1024 || len(plan.Changes) != 3 {
		t.Fatalf("plan %+v", plan)
	}
	if len(plan.Manifest.Chunks) != 2 || len(plan.Manifest.Chunks[0].Paths) != 2 || len(plan.Manifest.Chunks[1].Paths) != 1 {
		t.Fatalf("chunks %+v", plan.Manifest.Chunks)
	}
	seen := map[string]int{}
	for _, ch := range plan.Manifest.Chunks {
		if ch.Bytes > ReviewChunkTargetBytes && len(ch.Paths) > 1 {
			t.Fatalf("chunk over target with several files: %+v", ch)
		}
		if len(ch.SHA256) != 64 {
			t.Fatalf("chunk hash %+v", ch)
		}
		for _, p := range ch.Paths {
			seen[p]++
		}
	}
	if len(seen) != 3 {
		t.Fatalf("paths not exactly once: %v", seen)
	}
	if plan.Manifest.CandidateSHA != c.CandidateSHA || plan.Manifest.TreeSHA != c.TreeSHA || plan.Manifest.DiffHash != c.DiffHash {
		t.Fatalf("manifest not bound: %+v", plan.Manifest)
	}
	for _, inv := range plan.Manifest.Inventory {
		if inv.Before != nil || inv.After == nil || inv.After.Bytes != 100*1024 || len(inv.After.SHA256) != 64 {
			t.Fatalf("inventory %+v", inv)
		}
	}
	if again.Manifest.Chunks[0].SHA256 != plan.Manifest.Chunks[0].SHA256 {
		t.Fatal("not deterministic")
	}
	if _, err := PlanReview(t.Context(), repo, c, MaxCandidatePaths, 300*1024-1); err == nil {
		t.Fatal("over-limit candidate planned")
	}
}
