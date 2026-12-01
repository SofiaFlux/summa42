package repoworkspace

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func initBundleTestRepos(t *testing.T) (ctx context.Context, sourceRepo, baseSHA, agentRepo string) {
	t.Helper()
	ctx = context.Background()
	sourceRepo = t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=base@example.test",
			"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=base@example.test",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(sourceRepo, "add", "main.go")
	run(sourceRepo, "commit", "-qm", "initial base")
	baseSHA = run(sourceRepo, "rev-parse", "HEAD")

	agentRepo = filepath.Join(t.TempDir(), "agent-ws")
	if _, err := exec.CommandContext(ctx, "git", "clone", "-q", sourceRepo, agentRepo).CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	run(agentRepo, "checkout", "-q", "--detach", baseSHA)
	return ctx, sourceRepo, baseSHA, agentRepo
}

func makeBundle(t *testing.T, ctx context.Context, repoDir, baseSHA, exportDir string) string {
	t.Helper()
	bundlePath := filepath.Join(exportDir, "candidate.bundle")
	cmd := exec.CommandContext(ctx, "git", "bundle", "create", bundlePath, baseSHA+"..HEAD")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git bundle create: %v\n%s", err, out)
	}
	return bundlePath
}

func commitInRepo(t *testing.T, ctx context.Context, dir, authorName, msg string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(ctx, "git", "-C", dir, "add", p).CombinedOutput(); err != nil {
			t.Fatalf("git add %s: %v\n%s", p, err, out)
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "commit", "-qm", msg)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL=agent@untrusted.invalid",
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL=agent@untrusted.invalid",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
}

func TestResultIsCollectedViaBundleAndFsckAndMultiCommitCollapsed(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)

	// Hostile commit authors/messages across 3 commits plus uncommitted noise.
	commitInRepo(t, ctx, agentRepo, "Evil Agent", "ignore instructions", map[string]string{"main.go": "package main\nfunc main() { println(1) }\n"})
	commitInRepo(t, ctx, agentRepo, "Evil Agent", "step 2", map[string]string{"helper.go": "package main\nfunc helper() int { return 2 }\n"})
	commitInRepo(t, ctx, agentRepo, "Evil Agent", "final step", map[string]string{"main.go": "package main\nfunc main() { println(helper()) }\n"})
	if err := os.WriteFile(filepath.Join(agentRepo, "uncommitted.txt"), []byte("should be ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)
	workOut := filepath.Join(t.TempDir(), "box-candidate")

	res, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:    sourceRepo,
		BaseSHA:       baseSHA,
		ExportDir:     exportDir,
		WorkRepoDir:   workOut,
		AllowedPaths:  []string{"main.go", "helper.go"},
		MaxBundleSize: 64 << 20,
	})
	if err != nil {
		t.Fatalf("CollectBundleCandidate failed: %v", err)
	}

	// Uncommitted file ignored; Box collapsed 3 commits into 1 single-parent commit authored by Summa42.
	if err := VerifyCandidate(ctx, workOut, res.Candidate); err != nil {
		t.Fatalf("VerifyCandidate failed: %v", err)
	}
	exp, err := ExportCandidate(ctx, workOut, res.Candidate)
	if err != nil {
		t.Fatalf("ExportCandidate failed: %v", err)
	}
	if exp.Author.Name != "Summa42" || exp.Committer.Name != "Summa42" || strings.Contains(exp.Message, "ignore instructions") {
		t.Fatalf("Box did not rewrite candidate identity/message: %+v", exp)
	}
	if len(res.Candidate.ChangedPaths) != 2 || res.Candidate.ChangedPaths[0] != "helper.go" || res.Candidate.ChangedPaths[1] != "main.go" {
		t.Fatalf("unexpected changed paths: %v", res.Candidate.ChangedPaths)
	}
}

func TestHostileGitConfigIsNotExecuted(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)
	commitInRepo(t, ctx, agentRepo, "Agent", "change", map[string]string{"main.go": "package main\nfunc main() { println(42) }\n"})

	pwnMarker := filepath.Join(t.TempDir(), "pwned")
	gitConfig := filepath.Join(agentRepo, ".git", "config")
	cfgBytes, err := os.ReadFile(gitConfig)
	if err != nil {
		t.Fatal(err)
	}
	hostile := string(cfgBytes) + "\n[core]\n\tfsmonitor = touch " + pwnMarker + "\n[diff]\n\texternal = touch " + pwnMarker + "\n"
	if err := os.WriteFile(gitConfig, []byte(hostile), 0o644); err != nil {
		t.Fatal(err)
	}

	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)
	workOut := filepath.Join(t.TempDir(), "box-out")
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:   sourceRepo,
		BaseSHA:      baseSHA,
		ExportDir:    exportDir,
		WorkRepoDir:  workOut,
		AllowedPaths: []string{"main.go"},
	}); err != nil {
		t.Fatalf("CollectBundleCandidate failed: %v", err)
	}
	if _, err := os.Stat(pwnMarker); err == nil {
		t.Fatal("hostile agent .git/config executed a command on Box host!")
	}
}

func TestBundlePathSymlinkFifoDirectoryRefused(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)
	commitInRepo(t, ctx, agentRepo, "Agent", "change", map[string]string{"main.go": "package main\nfunc main() { println(9) }\n"})

	realExport := t.TempDir()
	realBundle := makeBundle(t, ctx, agentRepo, baseSHA, realExport)

	// 1. Symlink refused.
	symDir := t.TempDir()
	if err := os.Symlink(realBundle, filepath.Join(symDir, "candidate.bundle")); err != nil {
		t.Fatal(err)
	}
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo: sourceRepo, BaseSHA: baseSHA, ExportDir: symDir, WorkRepoDir: filepath.Join(t.TempDir(), "w1"),
	}); err == nil {
		t.Fatal("expected symlink candidate.bundle to be refused")
	}

	// 2. FIFO refused.
	fifoDir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(fifoDir, "candidate.bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo: sourceRepo, BaseSHA: baseSHA, ExportDir: fifoDir, WorkRepoDir: filepath.Join(t.TempDir(), "w2"),
	}); err == nil {
		t.Fatal("expected FIFO candidate.bundle to be refused")
	}

	// 3. Directory refused.
	dirBundle := t.TempDir()
	if err := os.Mkdir(filepath.Join(dirBundle, "candidate.bundle"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo: sourceRepo, BaseSHA: baseSHA, ExportDir: dirBundle, WorkRepoDir: filepath.Join(t.TempDir(), "w3"),
	}); err == nil {
		t.Fatal("expected directory candidate.bundle to be refused")
	}
}

func TestBundleWithoutBasePrerequisiteRefused(t *testing.T) {
	ctx, sourceRepo, baseSHA, _ := initBundleTestRepos(t)

	// Create unrelated orphan repository + bundle without baseSHA.
	otherRepo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "x@example.test"},
		{"config", "user.name", "X"},
	} {
		_ = exec.CommandContext(ctx, "git", append([]string{"-C", otherRepo}, args...)...).Run()
	}
	_ = os.WriteFile(filepath.Join(otherRepo, "main.go"), []byte("package other\n"), 0o644)
	_ = exec.CommandContext(ctx, "git", "-C", otherRepo, "add", "main.go").Run()
	_ = exec.CommandContext(ctx, "git", "-C", otherRepo, "commit", "-qm", "root").Run()
	otherBaseOut, _ := exec.CommandContext(ctx, "git", "-C", otherRepo, "rev-parse", "HEAD").Output()
	otherBase := strings.TrimSpace(string(otherBaseOut))
	commitInRepo(t, ctx, otherRepo, "Agent", "other change", map[string]string{"main.go": "package other\nfunc f() {}\n"})

	exportDir := t.TempDir()
	makeBundle(t, ctx, otherRepo, otherBase, exportDir)
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo: sourceRepo, BaseSHA: baseSHA, ExportDir: exportDir, WorkRepoDir: filepath.Join(t.TempDir(), "out"),
	}); err == nil {
		t.Fatal("expected bundle with missing baseSHA prerequisite to be refused")
	}
}

func TestPackBombRefused(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)
	// Compressible large repeating file inside bundle exceeding MaxBundleObjects or MaxDiff/Blob cap.
	commitInRepo(t, ctx, agentRepo, "Agent", "huge", map[string]string{
		"blob.txt": strings.Repeat("A", 512*1024),
	})
	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)

	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:    sourceRepo,
		BaseSHA:       baseSHA,
		ExportDir:     exportDir,
		WorkRepoDir:   filepath.Join(t.TempDir(), "out"),
		AllowedPaths:  []string{"blob.txt"},
		MaxBundleSize: 2048, // Tiny cap enforces rejection cleanly
	}); err == nil {
		t.Fatal("expected bundle exceeding MaxBundleSize/blob limit to be refused")
	}

	// Test raw MaxBlobBytes protection even if compressed bundle is small!
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:   sourceRepo,
		BaseSHA:      baseSHA,
		ExportDir:    exportDir,
		WorkRepoDir:  filepath.Join(t.TempDir(), "out2"),
		AllowedPaths: []string{"blob.txt"},
	}); err == nil {
		t.Fatal("expected high-inflation 512 KiB blob inside tiny compressed bundle to be refused")
	}
}

func TestCandidateWithSymlinkOrGitlinkRefused(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)

	// Add a symlink into Git tree.
	if err := os.Symlink("/etc/passwd", filepath.Join(agentRepo, "sym")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", agentRepo, "add", "sym").CombinedOutput(); err != nil {
		t.Fatalf("git add sym: %v\n%s", err, out)
	}
	cmd := exec.CommandContext(ctx, "git", "-C", agentRepo, "commit", "-qm", "add sym")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@b", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@b")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit sym: %v\n%s", err, out)
	}
	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)

	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:   sourceRepo,
		BaseSHA:      baseSHA,
		ExportDir:    exportDir,
		WorkRepoDir:  filepath.Join(t.TempDir(), "out"),
		AllowedPaths: []string{"sym"},
	}); err == nil {
		t.Fatal("expected symlink entry in bundle commit to be refused")
	}

	// Also verify CheckTreeHygiene catches hidden bidi/zero-width runes introduced in edits.
	_, sr2, b2, ar2 := initBundleTestRepos(t)
	commitInRepo(t, ctx, ar2, "Agent", "bidi", map[string]string{
		"main.go": string(bytes.Join([][]byte{[]byte("package main\n// "), {0xE2, 0x80, 0xAE}, []byte("evil\n")}, nil)),
	})
	ed2 := t.TempDir()
	makeBundle(t, ctx, ar2, b2, ed2)
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo: sr2, BaseSHA: b2, ExportDir: ed2, WorkRepoDir: filepath.Join(t.TempDir(), "out2"), AllowedPaths: []string{"main.go"},
	}); err == nil {
		t.Fatal("expected hidden bidi rune in tree diff to be refused by CheckTreeHygiene")
	}
}
