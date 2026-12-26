package ghtriage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// realCandidate builds a repository whose changed files hold
// beforeBytes in total on the base commit and afterBytes (the new
// blobs) on the candidate commit, spread across paths files. It
// commits with git directly, not PrepareCandidate, so a candidate
// can hold more than 64 paths or more than MaxContextBytes of new
// bytes, as an agentic collect can.
func realCandidate(t *testing.T, paths, beforeBytes, afterBytes int) (string, repoworkspace.Candidate) {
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
	write := func(total int, fill string) {
		t.Helper()
		for i := range names {
			names[i] = fmt.Sprintf("pkg/f%03d.go", i)
			size := total / paths
			if i == paths-1 {
				size += total - size*paths
			}
			if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, names[i]), []byte(strings.Repeat(fill, size)), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(beforeBytes, "a")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	write(afterBytes, "b")
	git("add", ".")
	git("commit", "-qm", "candidate")
	head := git("rev-parse", "HEAD")
	diff, err := exec.Command("git", "-C", dir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--binary", "--full-index", base, head, "--").Output()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(diff)
	sort.Strings(names)
	return dir, repoworkspace.Candidate{
		BaseSHA:      base,
		CandidateSHA: head,
		TreeSHA:      git("rev-parse", "HEAD^{tree}"),
		DiffHash:     hex.EncodeToString(sum[:]),
		ChangedPaths: names,
	}
}

// F26: without manifest limits, implement must refuse exactly what
// review refuses (64 paths / MaxReviewBytes of review bytes, before
// plus after), whatever the publish mode. The smaller API export
// limit (64 paths / MaxContextBytes of new bytes) only decides
// whether an oversized candidate needs the push route; Oversized
// and TotalDiffBytes below are the new-byte measure, as collect
// computes them.
func TestImplementAndReviewLimitsMatch(t *testing.T) {
	half := repoworkspace.MaxReviewBytes / 2
	cases := []struct {
		name    string
		cfg     AgenticConfig
		paths   int
		before  int
		after   int
		wantErr bool
	}{
		{"git_push at review limits", AgenticConfig{PublishMode: "git_push"}, 64, half, half, false},
		{"git_push one path over review", AgenticConfig{PublishMode: "git_push"}, 65, 1024, 1024, true},
		{"git_push one byte over review", AgenticConfig{PublishMode: "git_push"}, 1, half, half + 1, true},
		{"auto one path over review", AgenticConfig{PublishMode: "auto"}, 65, 1024, 1024, true},
		{"greenfield one byte over review", AgenticConfig{Greenfield: true}, 1, half, half + 1, true},
		{"api oversized for export only", AgenticConfig{PublishMode: "api"}, 1, 1024, repoworkspace.MaxContextBytes + 1, true},
		{"unset raised limits are not push consent", AgenticConfig{MaxDiffBytes: repoworkspace.MaxReviewBytes}, 1, 1024, repoworkspace.MaxContextBytes + 1, true},
		{"git_push oversized for export only", AgenticConfig{PublishMode: "git_push"}, 1, 1024, repoworkspace.MaxContextBytes + 1, false},
		{"manifest path limit below review binds implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 3, 512, 512, true},
		{"manifest byte limit below review binds implement", AgenticConfig{PublishMode: "git_push", MaxChangedPaths: 2, MaxDiffBytes: 2048}, 1, 1024, 1025, true},
		{"greenfield oversized for export only", AgenticConfig{Greenfield: true}, 1, 1024, repoworkspace.MaxContextBytes + 1, false},
		{"auto oversized for export only", AgenticConfig{PublishMode: "auto"}, 1, 1024, repoworkspace.MaxContextBytes + 1, false},
		{"unknown mode oversized for export only", AgenticConfig{PublishMode: "carrier_pigeon"}, 1, 1024, repoworkspace.MaxContextBytes + 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, candidate := realCandidate(t, tc.paths, tc.before, tc.after)
			impl := &Implementer{agentic: &tc.cfg}
			err := impl.checkCollectedSize(t.Context(), dir, repoworkspace.CollectBundleResult{
				Candidate:      candidate,
				ChangedPaths:   candidate.ChangedPaths,
				TotalDiffBytes: tc.after,
				Oversized:      tc.paths > repoworkspace.MaxExportPaths || tc.after > repoworkspace.MaxContextBytes,
			})
			if tc.wantErr && err == nil {
				t.Fatalf("checkCollectedSize(%d paths, %d review bytes) = nil, want refusal", tc.paths, tc.before+tc.after)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("checkCollectedSize(%d paths, %d review bytes) = %v, want nil", tc.paths, tc.before+tc.after, err)
			}
		})
	}
}

// F26-O1: a 300 KiB file changed to 240 KiB passes the old new-blob
// measure (240 KiB) but is 540 KiB of review bytes, so the agentic
// implement check and review both refuse it. The JSON stage and
// publication gates are covered end to end in
// TestImplementationJSONStageRefusesCandidateOverReviewMeasure and
// TestPublicationRefusesCandidateOverReviewCeiling.
func TestImplementAndReviewUseOneByteMeasure(t *testing.T) {
	dir, cand := realCandidate(t, 1, 300*1024, 240*1024)
	cfg := AgenticConfig{PublishMode: "git_push"}
	impl := &Implementer{agentic: &cfg}
	if err := impl.checkCollectedSize(t.Context(), dir, repoworkspace.CollectBundleResult{Candidate: cand, ChangedPaths: cand.ChangedPaths, TotalDiffBytes: 240 * 1024}); err == nil {
		t.Fatal("agentic implement accepted 300->240 KiB candidate")
	}
	if _, err := repoworkspace.PlanReview(t.Context(), dir, cand, repoworkspace.MaxCandidatePaths, repoworkspace.MaxCandidateBytes); err == nil {
		t.Fatal("review accepted 300->240 KiB candidate")
	}
}
