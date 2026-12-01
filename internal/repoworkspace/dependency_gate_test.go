package repoworkspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectNewDependenciesInManifestsAndUsageInDiff(t *testing.T) {
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)

	// Commit base dependency manifests to a branch-free fresh source repo fixture?
	// Instead extend sourceRepo first and re-clone clean agentRepo so BaseSHA has existing deps.
	baseFiles := map[string]string{
		"go.mod":           "module example.com/app\n\ngo 1.24\n\nrequire github.com/existing/pkg v1.2.3\n",
		"go.sum":           "github.com/existing/pkg v1.2.3 h1:abc=\n",
		"package.json":     `{"name":"web","dependencies":{"existing-js":"^1.0.0"}}` + "\n",
		"requirements.txt": "requests==2.31.0\n",
		"app.csproj":       "<Project><ItemGroup><PackageReference Include=\"Serilog\" Version=\"3.1.1\" /></ItemGroup></Project>\n",
	}
	for name, body := range baseFiles {
		if err := os.WriteFile(filepath.Join(sourceRepo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commitInRepo(t, ctx, sourceRepo, "Base", "seed manifests", baseFiles)
	_ = baseSHA
	_ = agentRepo

	// Clone fresh agent workspace from updated sourceRepo.
	ws := filepath.Join(t.TempDir(), "agent-deps")
	newBase := strings.TrimSpace(string(mustGit(t, ctx, sourceRepo, "rev-parse", "HEAD")))
	mustGit(t, ctx, filepath.Dir(ws), "clone", "-q", sourceRepo, ws)
	mustGit(t, ctx, ws, "checkout", "-q", "--detach", newBase)

	// Add one new dep in each manifest + patch update in go.mod/requirements.txt/package.json + import in main.go.
	commitInRepo(t, ctx, ws, "Agent", "add new libs and patch updates", map[string]string{
		"go.mod":           "module example.com/app\n\ngo 1.24\n\nrequire (\n\tgithub.com/existing/pkg v1.2.5\n\tgithub.com/new/helper v0.4.2\n)\n",
		"go.sum":           "github.com/existing/pkg v1.2.5 h1:def=\ngithub.com/new/helper v0.4.2 h1:new=\n",
		"package.json":     `{"name":"web","dependencies":{"existing-js":"^1.1.0","new-js":"^2.0.1"}}` + "\n",
		"requirements.txt": "requests==2.32.3\nhttpx==0.27.0\n",
		"app.csproj":       "<Project><ItemGroup><PackageReference Include=\"Serilog\" Version=\"3.1.2\" /><PackageReference Include=\"Newtonsoft.Json\" Version=\"13.0.3\" /></ItemGroup></Project>\n",
		"main.go":          "package main\nimport \"github.com/new/helper\"\nfunc main() { _ = helper.Run }\n",
	})
	tipSHA := strings.TrimSpace(string(mustGit(t, ctx, ws, "rev-parse", "HEAD")))

	changes, err := AnalyzeDependencyChanges(ctx, ws, newBase, tipSHA)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	byName := map[string]DependencyChange{}
	for _, ch := range changes {
		byName[ch.Name] = ch
	}

	// Patch updates inside the same major version must NOT be returned as held changes.
	for _, patched := range []string{"github.com/existing/pkg", "existing-js", "requests", "Serilog"} {
		if ch, exists := byName[patched]; exists {
			t.Fatalf("patch/minor update inside same major version %q must not hold: %+v", patched, ch)
		}
	}

	// Brand-new dependencies MUST be returned with name, version, manifest, ecosystem, and UsedFor.
	for name, wantVer := range map[string]string{
		"github.com/new/helper": "v0.4.2",
		"new-js":                "^2.0.1",
		"httpx":                 "0.27.0",
		"Newtonsoft.Json":       "13.0.3",
	} {
		ch, ok := byName[name]
		if !ok {
			t.Fatalf("expected new dependency %q to be detected, got %+v", name, byName)
		}
		if ch.Version != wantVer {
			t.Fatalf("dep %q version = %q, want %q", name, ch.Version, wantVer)
		}
	}
	if !strings.Contains(byName["github.com/new/helper"].UsedFor, "main.go") {
		t.Fatalf("expected UsedFor to mention main.go diff usage, got %q", byName["github.com/new/helper"].UsedFor)
	}
}

func TestPatchUpdateAndMajorUpgradeClassification(t *testing.T) {
	ctx, sourceRepo, _, _ := initBundleTestRepos(t)
	commitInRepo(t, ctx, sourceRepo, "Base", "base gomod", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.24\n\nrequire (\n\tgithub.com/a/lib v1.2.0\n\tgithub.com/b/lib v1.9.0\n)\n",
	})
	base := strings.TrimSpace(string(mustGit(t, ctx, sourceRepo, "rev-parse", "HEAD")))

	ws := filepath.Join(t.TempDir(), "ws-patch")
	mustGit(t, ctx, filepath.Dir(ws), "clone", "-q", sourceRepo, ws)
	mustGit(t, ctx, ws, "checkout", "-q", "--detach", base)

	// Patch/minor bump only -> zero held dependencies.
	commitInRepo(t, ctx, ws, "Agent", "patch bump", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.24\n\nrequire (\n\tgithub.com/a/lib v1.2.4\n\tgithub.com/b/lib v1.12.0\n)\n",
	})
	tipPatch := strings.TrimSpace(string(mustGit(t, ctx, ws, "rev-parse", "HEAD")))
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tipPatch)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges(patch) failed: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("expected 0 held changes on same-major patch/minor updates, got %+v", changes)
	}

	// Major version bump v1 -> v2 (e.g. github.com/a/lib/v2 v2.0.0) MUST hold.
	commitInRepo(t, ctx, ws, "Agent", "major bump", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.24\n\nrequire (\n\tgithub.com/a/lib/v2 v2.0.0\n\tgithub.com/b/lib v1.12.0\n)\n",
	})
	tipMajor := strings.TrimSpace(string(mustGit(t, ctx, ws, "rev-parse", "HEAD")))
	majorChanges, err := AnalyzeDependencyChanges(ctx, ws, base, tipMajor)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges(major) failed: %v", err)
	}
	if len(majorChanges) != 1 || majorChanges[0].Name != "github.com/a/lib/v2" {
		t.Fatalf("expected major bump github.com/a/lib/v2 to be flagged, got %+v", majorChanges)
	}
}

func mustGit(t *testing.T, _ interface{ Done() <-chan struct{} }, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return out
}
