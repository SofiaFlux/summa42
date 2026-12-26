package ghtriage

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// realCandidate builds a repository whose changed files hold
// reviewBytes in total (half before, half after) across paths files,
// and returns its directory and candidate.
func realCandidate(t *testing.T, paths, reviewBytes int) (string, repoworkspace.Candidate) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	names := make([]string, paths)
	per := reviewBytes / paths
	afterPer := per / 2
	if afterPer*paths > 240*1024 {
		afterPer = 240 * 1024 / paths
	}
	for i := range names {
		names[i] = fmt.Sprintf("pkg/f%03d.go", i)
		if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, names[i]), []byte(strings.Repeat("a", per-afterPer)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	edits := make([]repoworkspace.Edit, paths)
	for i, name := range names {
		size := afterPer
		if i == paths-1 {
			size += reviewBytes - per*paths
		}
		edits[i] = repoworkspace.Edit{Path: name, Content: strings.Repeat("b", size)}
	}
	candidate, err := repoworkspace.PrepareCandidate(t.Context(), dir, base, names, edits)
	if err != nil {
		t.Fatal(err)
	}
	return dir, candidate
}

// F26: without manifest limits, implement must refuse exactly what
// review refuses (64 paths / MaxReviewBytes of review bytes), whatever
// the publish mode. The smaller API export limit only decides whether
// an oversized candidate needs the push route.
func TestImplementAndReviewLimitsMatch(t *testing.T) {
	cases := []struct {
		name    string
		cfg     AgenticConfig
		paths   int
		bytes   int
		wantErr bool
	}{
		{"git_push at review limits", AgenticConfig{PublishMode: "git_push"}, 64, repoworkspace.MaxReviewBytes, false},
		{"git_push one byte over review", AgenticConfig{PublishMode: "git_push"}, 1, repoworkspace.MaxReviewBytes + 2, true},
		{"greenfield over review", AgenticConfig{Greenfield: true}, 1, repoworkspace.MaxReviewBytes + 2, true},
		{"api oversized for export only", AgenticConfig{PublishMode: "api"}, 1, repoworkspace.MaxContextBytes + 2, true},
		{"unset raised limits are not push consent", AgenticConfig{MaxDiffBytes: repoworkspace.MaxReviewBytes}, 1, repoworkspace.MaxContextBytes + 2, true},
		{"git_push oversized for export only", AgenticConfig{PublishMode: "git_push"}, 1, repoworkspace.MaxContextBytes + 2, false},
		{"manifest path limit below review binds implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 3, 1026, true},
		{"manifest byte limit below review binds implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 1, 2050, true},
		{"greenfield oversized for export only", AgenticConfig{Greenfield: true}, 1, repoworkspace.MaxContextBytes + 2, false},
		{"auto oversized for export only", AgenticConfig{PublishMode: "auto"}, 1, repoworkspace.MaxContextBytes + 2, false},
		{"unknown mode oversized for export only", AgenticConfig{PublishMode: "carrier_pigeon"}, 1, repoworkspace.MaxContextBytes + 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, candidate := realCandidate(t, tc.paths, tc.bytes)
			impl := &Implementer{agentic: &tc.cfg}
			err := impl.checkCollectedSize(t.Context(), dir, repoworkspace.CollectBundleResult{
				Candidate:    candidate,
				ChangedPaths: candidate.ChangedPaths,
				Oversized:    tc.bytes > repoworkspace.MaxContextBytes,
			})
			if tc.wantErr && err == nil {
				t.Fatalf("checkCollectedSize(%d paths, %d review bytes) = nil, want refusal", tc.paths, tc.bytes)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("checkCollectedSize(%d paths, %d review bytes) = %v, want nil", tc.paths, tc.bytes, err)
			}
		})
	}
}

// F26-O1: a 300 KiB file changed to 240 KiB passes the old new-blob
// measure (240 KiB) but is 540 KiB of review bytes, so implement
// refuses it in both the agentic check and the JSON-stage check
// (checkReviewMeasure is the shared call both stages make).
func TestImplementAndReviewUseOneByteMeasure(t *testing.T) {
	dir2 := t.TempDir()
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir2}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir2, "code.go"), []byte(strings.Repeat("a", 300*1024)), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "base")
	cand, err := repoworkspace.PrepareCandidate(t.Context(), dir2, git("rev-parse", "HEAD"),
		[]string{"code.go"}, []repoworkspace.Edit{{Path: "code.go", Content: strings.Repeat("b", 240*1024)}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := AgenticConfig{PublishMode: "git_push"}
	impl := &Implementer{agentic: &cfg}
	if err := impl.checkCollectedSize(t.Context(), dir2, repoworkspace.CollectBundleResult{Candidate: cand, ChangedPaths: cand.ChangedPaths, TotalDiffBytes: 240 * 1024}); err == nil {
		t.Fatal("agentic implement accepted 300->240 KiB candidate")
	}
	if err := impl.checkReviewMeasure(t.Context(), dir2, cand); err == nil {
		t.Fatal("JSON-stage check accepted 300->240 KiB candidate")
	}
	if _, err := repoworkspace.PlanReview(t.Context(), dir2, cand, repoworkspace.MaxCandidatePaths, repoworkspace.MaxCandidateBytes); err == nil {
		t.Fatal("review accepted 300->240 KiB candidate")
	}
}
