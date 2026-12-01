package ghpublish

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

func TestGitPushPublicationBeyond64Files(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	if out, err := exec.CommandContext(ctx, "git", "init", "--bare", "-q", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("init bare remote: %v\n%s", err, out)
	}

	srcRepo := filepath.Join(tmp, "source")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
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
	run(srcRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(srcRepo, "seed.go"), []byte("package seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(srcRepo, "add", "seed.go")
	run(srcRepo, "commit", "-qm", "base")
	baseSHA := run(srcRepo, "rev-parse", "HEAD")

	agentRepo := filepath.Join(tmp, "agent")
	if _, err := exec.CommandContext(ctx, "git", "clone", "-q", srcRepo, agentRepo).CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	run(agentRepo, "checkout", "-q", "--detach", baseSHA)
	for i := 0; i < 80; i++ {
		rel := fmt.Sprintf("pkg/f%03d.go", i)
		full := filepath.Join(agentRepo, rel)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte(fmt.Sprintf("package pkg\nconst N%03d = %d\n", i, i)), 0o644)
	}
	run(agentRepo, "add", "pkg")
	run(agentRepo, "commit", "-qm", "80 files")

	exportDir := filepath.Join(tmp, "export")
	_ = os.MkdirAll(exportDir, 0o755)
	run(agentRepo, "bundle", "create", filepath.Join(exportDir, "candidate.bundle"), baseSHA+"..HEAD")

	workRepo := filepath.Join(tmp, "work")
	collected, err := repoworkspace.CollectBundleCandidate(ctx, repoworkspace.CollectBundleOptions{
		SourceRepo:      srcRepo,
		BaseSHA:         baseSHA,
		ExportDir:       exportDir,
		WorkRepoDir:     workRepo,
		AllowedPrefixes: []string{"pkg/"},
	})
	if err != nil {
		t.Fatal(err)
	}

	headBranch := "summa42/issue-80-0123456789abcdef"
	intent := PushIntent{
		Repository:       "o/r",
		BaseBranch:       "main",
		HeadBranch:       headBranch,
		WorkRepoDir:      workRepo,
		RemoteURL:        bareRemote,
		Candidate:        collected.Candidate,
		ChangedPathCount: len(collected.ChangedPaths),
		TotalDiffBytes:   collected.TotalDiffBytes,
	}

	apiBlobWrites := 0
	tr := transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			return response(200, map[string]any{"object": map[string]string{"sha": baseSHA}}), nil
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/git/ref/heads/"+headBranch):
			// Check real bare remote state so LookupOutcome reflects the actual git push!
			cmd := exec.CommandContext(ctx, "git", "-C", bareRemote, "rev-parse", "--verify", "refs/heads/"+headBranch)
			if out, err := cmd.Output(); err == nil {
				return response(200, map[string]any{"object": map[string]string{"sha": strings.TrimSpace(string(out))}}), nil
			}
			return response(404, map[string]any{"message": "Not Found"}), nil
		default:
			apiBlobWrites++
			return nil, fmt.Errorf("unexpected REST write API call %s %s", r.Method, r.URL.Path)
		}
	})

	prov, err := NewPushBranchProvider(Config{Repository: "o/r", CredentialSource: tokenSource{}, HTTPClient: &http.Client{Transport: tr}})
	if err != nil {
		t.Fatal(err)
	}
	rawIntent, err := prov.CanonicalIntent(intent)
	if err != nil {
		t.Fatalf("CanonicalIntent failed: %v", err)
	}
	out, err := prov.Dispatch(ctx, operations.ProviderDispatchRequest{CanonicalIntent: rawIntent})
	if err != nil {
		t.Fatalf("Dispatch failed: %v", err)
	}
	if out.State != domain.OperationConfirmedEffect || apiBlobWrites != 0 {
		t.Fatalf("out=%+v apiBlobWrites=%d", out, apiBlobWrites)
	}
	if got := run(bareRemote, "rev-parse", "refs/heads/"+headBranch); got != collected.Candidate.CandidateSHA {
		t.Fatalf("remote commit = %s, want %s", got, collected.Candidate.CandidateSHA)
	}
}
