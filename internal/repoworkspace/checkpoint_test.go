package repoworkspace

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCollectBundleExtractsMessagesAndPrepareAgentCheckoutFromCheckpoint(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)

	commitInRepo(t, ctx, agentRepo, "Agent", "step one: add feature stub", map[string]string{
		"code.go": "package main\nfunc stub() int { return 1 }\n",
	})
	commitInRepo(t, ctx, agentRepo, "Agent", "step two: wire helper", map[string]string{
		"other.go": "package main\nfunc helper() int { return 2 }\n",
	})
	// Plant hostile git config and harness session files in Attempt 1's workspace;
	// none of these may carry over into the resumed checkout.
	_ = exec.CommandContext(ctx, "git", "-C", agentRepo, "config", "core.hooksPath", "/tmp/evil-hooks").Run()
	if err := os.MkdirAll(filepath.Join(agentRepo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentRepo, ".claude", "session.json"), []byte(`{"secret":"harness-state"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)
	workRepo := filepath.Join(t.TempDir(), "box-collect")

	res, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:   sourceRepo,
		BaseSHA:      baseSHA,
		ExportDir:    exportDir,
		WorkRepoDir:  workRepo,
		AllowedPaths: []string{"code.go", "other.go"},
	})
	if err != nil {
		t.Fatalf("CollectBundleCandidate failed: %v", err)
	}
	wantMsgs := []string{"step one: add feature stub", "step two: wire helper"}
	if !slices.Equal(res.CommitMessages, wantMsgs) {
		t.Fatalf("CommitMessages = %v, want %v", res.CommitMessages, wantMsgs)
	}

	cleanBundle, err := CreateCleanCheckpointBundle(ctx, workRepo, baseSHA, res.Candidate.CandidateSHA)
	if err != nil {
		t.Fatalf("CreateCleanCheckpointBundle failed: %v", err)
	}
	if !bytes.HasPrefix(cleanBundle, []byte("# v2 git bundle\n")) && !bytes.HasPrefix(cleanBundle, []byte("# v3 git bundle\n")) {
		t.Fatalf("unexpected clean bundle header: %q", cleanBundle[:min(len(cleanBundle), 32)])
	}

	// Delete Attempt 1's tainted workspace completely before resuming Attempt 2.
	if err := os.RemoveAll(agentRepo); err != nil {
		t.Fatal(err)
	}

	resumedDir := filepath.Join(t.TempDir(), "attempt-2-ws")
	_, headSHA, err := PrepareAgentCheckoutFromCheckpoint(ctx, Config{
		LocalPath:  sourceRepo,
		Repository: "owner/repo",
		Commit:     baseSHA,
		Paths:      []string{"main.go"},
	}, resumedDir, cleanBundle, res.CommitMessages)
	if err != nil {
		t.Fatalf("PrepareAgentCheckoutFromCheckpoint failed: %v", err)
	}
	if headSHA == "" || headSHA == baseSHA {
		t.Fatalf("expected resumed HEAD on top of base %s, got %q", baseSHA, headSHA)
	}

	// Resumed workspace must contain verified files and verified commit messages,
	// with core.hooksPath=/dev/null and zero harness session files.
	gotCode, err := os.ReadFile(filepath.Join(resumedDir, "code.go"))
	if err != nil || !strings.Contains(string(gotCode), "stub()") {
		t.Fatalf("missing resumed code.go: err=%v content=%q", err, gotCode)
	}
	if _, err := os.Lstat(filepath.Join(resumedDir, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("expected no .claude harness dir in resumed workspace, stat err=%v", err)
	}
	hooksOut, err := exec.CommandContext(ctx, "git", "-C", resumedDir, "config", "--get", "core.hooksPath").CombinedOutput()
	if err != nil || strings.TrimSpace(string(hooksOut)) != "/dev/null" {
		t.Fatalf("core.hooksPath = %q (err=%v), want /dev/null", hooksOut, err)
	}
	logOut, err := exec.CommandContext(ctx, "git", "-C", resumedDir, "log", "-1", "--format=%B", headSHA).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range wantMsgs {
		if !strings.Contains(string(logOut), msg) {
			t.Fatalf("expected resumed commit log %q to include %q", logOut, msg)
		}
	}
}

func TestCollectBundleRejectsHiddenRunesInCommitMessages(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)

	commitInRepo(t, ctx, agentRepo, "Agent", "clean change\u200bwith hidden bidi", map[string]string{
		"main.go": "package main\nfunc main() { _ = 1 }\n",
	})
	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)
	workRepo := filepath.Join(t.TempDir(), "box-collect")

	_, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:   sourceRepo,
		BaseSHA:      baseSHA,
		ExportDir:    exportDir,
		WorkRepoDir:  workRepo,
		AllowedPaths: []string{"main.go"},
	})
	if err == nil {
		t.Fatal("expected hidden rune in commit message to be rejected")
	}
}
