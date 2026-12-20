package repoworkspace

import (
	"context"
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
		"httpx":                 "==0.27.0",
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

// depsFixture returns (ctx, workRepo, baseSHA) with baseFiles committed at the
// base and tipFiles committed at the tip of a fresh work clone.
func depsFixture(t *testing.T, baseFiles, tipFiles map[string]string) (context.Context, string, string, string) {
	t.Helper()
	ctx, sourceRepo, _, _ := initBundleTestRepos(t)
	commitInRepo(t, ctx, sourceRepo, "Base", "base manifests", baseFiles)
	base := strings.TrimSpace(string(mustGit(t, ctx, sourceRepo, "rev-parse", "HEAD")))
	ws := filepath.Join(t.TempDir(), "gate-ws")
	mustGit(t, ctx, filepath.Dir(ws), "clone", "-q", sourceRepo, ws)
	mustGit(t, ctx, ws, "checkout", "-q", "--detach", base)
	commitInRepo(t, ctx, ws, "Agent", "tip manifests", tipFiles)
	tip := strings.TrimSpace(string(mustGit(t, ctx, ws, "rev-parse", "HEAD")))
	return ctx, ws, base, tip
}

func findChanges(changes []DependencyChange, want func(DependencyChange) bool) []DependencyChange {
	var out []DependencyChange
	for _, c := range changes {
		if want(c) {
			out = append(out, c)
		}
	}
	return out
}

func TestUnreadableManifestHolds(t *testing.T) {
	t.Run("OversizedManifestHolds", func(t *testing.T) {
		padded := `{"name":"web","dependencies":{"existing-js":"^1.0.0"},"pad":"` + strings.Repeat("x", 300*1024) + `"}`
		ctx, ws, base, tip := depsFixture(t,
			map[string]string{"package.json": `{"name":"web","dependencies":{"existing-js":"^1.0.0"}}` + "\n"},
			map[string]string{"package.json": padded},
		)
		changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
		if err != nil {
			t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
		}
		held := findChanges(changes, func(c DependencyChange) bool {
			return c.ChangeKind == "unparseable_manifest" && c.ManifestPath == "package.json"
		})
		if len(held) != 1 {
			t.Fatalf("expected one unparseable_manifest hold for the oversized package.json, got %+v", changes)
		}
	})
	t.Run("NonUTF8ManifestHolds", func(t *testing.T) {
		ctx, ws, base, tip := depsFixture(t,
			map[string]string{"package.json": `{"name":"web","dependencies":{"existing-js":"^1.0.0"}}` + "\n"},
			map[string]string{"package.json": `{"name":"web","dependencies":{"existing-js":"^1.0.` + "\xff" + `"}}"` + "\n"},
		)
		changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
		if err != nil {
			t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
		}
		held := findChanges(changes, func(c DependencyChange) bool {
			return c.ChangeKind == "unparseable_manifest" && c.ManifestPath == "package.json"
		})
		if len(held) != 1 {
			t.Fatalf("expected one unparseable_manifest hold for the non-UTF-8 package.json, got %+v", changes)
		}
	})
	t.Run("InvalidJSONManifestHolds", func(t *testing.T) {
		ctx, ws, base, tip := depsFixture(t,
			map[string]string{"package.json": `{"name":"web","dependencies":{"existing-js":"^1.0.0"}}` + "\n"},
			map[string]string{"package.json": `{"name":"web","dependencies":{"existing-js":"^1.0.0"}` + "\n"},
		)
		changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
		if err != nil {
			t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
		}
		held := findChanges(changes, func(c DependencyChange) bool {
			return c.ChangeKind == "unparseable_manifest" && c.ManifestPath == "package.json"
		})
		if len(held) != 1 {
			t.Fatalf("expected one unparseable_manifest hold for the invalid-JSON package.json, got %+v", changes)
		}
	})
}

func TestAliasAndUrlSpecsHold(t *testing.T) {
	ctx, ws, base, tip := depsFixture(t,
		map[string]string{"package.json": `{"name":"web","dependencies":{"lodash":"^4.17.21","gitdep":"^1.0.0","local":"^2.0.0"}}` + "\n"},
		map[string]string{"package.json": `{"name":"web","dependencies":{"lodash":"npm:evil-pkg@4.0.0","gitdep":"git+https://github.com/evil/x.git","local":"file:../x"}}` + "\n"},
	)
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	for _, name := range []string{"lodash", "gitdep", "local"} {
		if got := findChanges(changes, func(c DependencyChange) bool { return c.Name == name }); len(got) != 1 {
			t.Errorf("expected %q (non-semver spec) to hold, got %+v", name, changes)
		}
	}
}

func TestTildeEqualsMajorChangeHolds(t *testing.T) {
	ctx, ws, base, tip := depsFixture(t,
		map[string]string{"requirements.txt": "foo~=1.2\nbar~=3.1\n"},
		map[string]string{"requirements.txt": "foo~=2.0\nbar~=3.4\n"},
	)
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	if got := findChanges(changes, func(c DependencyChange) bool { return c.Name == "foo" }); len(got) != 1 || got[0].ChangeKind != "major_upgrade" {
		t.Fatalf("expected foo~=1.2 -> foo~=2.0 to hold as major_upgrade, got %+v", changes)
	}
	if got := findChanges(changes, func(c DependencyChange) bool { return c.Name == "bar" }); len(got) != 0 {
		t.Fatalf("bar~=3.1 -> bar~=3.4 is same major and must not hold, got %+v", got)
	}
}

func TestRequirementsOptionLinesHold(t *testing.T) {
	ctx, ws, base, tip := depsFixture(t,
		map[string]string{"requirements.txt": "requests==2.31.0\n"},
		map[string]string{"requirements.txt": "requests==2.31.0\n-e git+https://example.com/evil/wheel\n--extra-index-url https://pypi.evil.example/simple\n-r extra.txt\n"},
	)
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	wantOptions := []string{"-e git+https://example.com/evil/wheel", "--extra-index-url https://pypi.evil.example/simple", "-r extra.txt"}
	for _, opt := range wantOptions {
		found := findChanges(changes, func(c DependencyChange) bool { return c.ChangeKind == "added" && strings.Contains(c.Name, opt) })
		if len(found) != 1 {
			t.Errorf("expected new requirements option line %q to hold, got %+v", opt, changes)
		}
	}
	if got := findChanges(changes, func(c DependencyChange) bool { return c.Name == "requests" }); len(got) != 0 {
		t.Fatalf("unchanged pinned dep must not hold, got %+v", got)
	}
}

func TestCargoAllDependencyTables(t *testing.T) {
	baseCargo := `[package]
name = "app"

[dependencies]
serde = "1.0"

[dev-dependencies]
criterion = "0.5"

[build-dependencies]
cc = "1.0"

[dependencies.tokio]
version = "1.28"
`
	tipCargo := `[package]
name = "app"

[dependencies]
serde = "1.0"
newdep = "2.0"

[dev-dependencies]
criterion = "0.5"
newdev = "0.7"

[build-dependencies]
cc = "2.0"

[dependencies.tokio]
version = "1.28"

[dependencies.gitdep]
git = "https://example.com/evil/dep"
`
	ctx, ws, base, tip := depsFixture(t,
		map[string]string{"Cargo.toml": baseCargo},
		map[string]string{"Cargo.toml": tipCargo},
	)
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	for name, kind := range map[string]string{"newdep": "added", "newdev": "added", "cc": "major_upgrade", "gitdep": "added"} {
		got := findChanges(changes, func(c DependencyChange) bool { return c.Name == name })
		if len(got) != 1 || got[0].ChangeKind != kind {
			t.Errorf("expected %q to hold as %s, got %+v", name, kind, changes)
		}
	}
	for _, unchanged := range []string{"serde", "criterion", "tokio"} {
		if got := findChanges(changes, func(c DependencyChange) bool { return c.Name == unchanged }); len(got) != 0 {
			t.Errorf("%q is unchanged and must not hold, got %+v", unchanged, got)
		}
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

func TestDependencyApprovalKey(t *testing.T) {
	cases := []struct {
		name      string
		change    DependencyChange
		wantName  string
		wantScope string
		wantMajor int
		wantOK    bool
	}{
		{"go added", DependencyChange{Ecosystem: "go", Name: "github.com/google/uuid", Version: "v1.6.0", ChangeKind: "added", ManifestPath: "go.mod"}, "github.com/google/uuid", "major", 1, true},
		{"npm range", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "^4.17.21", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "major", 4, true},
		{"pypi canonical", DependencyChange{Ecosystem: "pypi", Name: "Foo.Bar", Version: "~=2.0", ChangeKind: "added", ManifestPath: "requirements.txt"}, "foo_bar", "major", 2, true},
		{"major zero", DependencyChange{Ecosystem: "go", Name: "github.com/pkg/errors", Version: "v0.9.1", ChangeKind: "added", ManifestPath: "go.mod"}, "github.com/pkg/errors", "major", 0, true},
		{"major upgrade", DependencyChange{Ecosystem: "npm", Name: "react", Version: "^18.2.0", PreviousVersion: "^17.0.2", ChangeKind: "major_upgrade", ManifestPath: "package.json"}, "react", "major", 18, true},
		{"npm alias", DependencyChange{Ecosystem: "npm", Name: "evil", Version: "npm:evil-pkg@4.0.0", ChangeKind: "added", ManifestPath: "package.json"}, "evil", "candidate", 0, false},
		{"git url", DependencyChange{Ecosystem: "npm", Name: "evil", Version: "git+https://x/y.git", ChangeKind: "added", ManifestPath: "package.json"}, "evil", "candidate", 0, false},
		{"file path", DependencyChange{Ecosystem: "npm", Name: "evil", Version: "file:../x", ChangeKind: "added", ManifestPath: "package.json"}, "evil", "candidate", 0, false},
		{"unpinned", DependencyChange{Ecosystem: "pypi", Name: "requests", Version: "unpinned", ChangeKind: "added", ManifestPath: "requirements.txt"}, "requests", "candidate", 0, false},
		{"requirements option", DependencyChange{Ecosystem: "pypi", Name: "option: --extra-index-url https://example.invalid/simple", Version: "", ChangeKind: "added", ManifestPath: "requirements.txt"}, "option: __extra_index_url https://example_invalid/simple", "candidate", 0, false},
		{"unparseable manifest", DependencyChange{Ecosystem: "go", Name: "go.mod", Version: "", ChangeKind: "unparseable_manifest", ManifestPath: "go.mod"}, "go.mod", "candidate", 0, false},
		{"dist tag", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "latest", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "candidate", 0, false},
		{"open ge", DependencyChange{Ecosystem: "pypi", Name: "requests", Version: ">=1.0.0", ChangeKind: "added", ManifestPath: "requirements.txt"}, "requests", "candidate", 0, false},
		{"open gt", DependencyChange{Ecosystem: "pypi", Name: "requests", Version: ">1", ChangeKind: "added", ManifestPath: "requirements.txt"}, "requests", "candidate", 0, false},
		{"open ne", DependencyChange{Ecosystem: "pypi", Name: "requests", Version: "!=1.0.0", ChangeKind: "added", ManifestPath: "requirements.txt"}, "requests", "candidate", 0, false},
		{"open lt", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "<3", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "candidate", 0, false},
		{"open le", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "<=2.0.0", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "candidate", 0, false},
		{"wildcard major", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "x.2", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "candidate", 0, false},
		{"tilde", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "~4.17.0", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "major", 4, true},
		{"pessimistic", DependencyChange{Ecosystem: "cargo", Name: "serde", Version: "~>1.0", ChangeKind: "added", ManifestPath: "Cargo.toml"}, "serde", "major", 1, true},
		{"eq", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "=4.17.21", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "major", 4, true},
		{"eqeq", DependencyChange{Ecosystem: "pypi", Name: "requests", Version: "==2.31.0", ChangeKind: "added", ManifestPath: "requirements.txt"}, "requests", "major", 2, true},
		{"plain", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "4.17.21", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "major", 4, true},
		{"wildcard", DependencyChange{Ecosystem: "npm", Name: "lodash", Version: "*", ChangeKind: "added", ManifestPath: "package.json"}, "lodash", "candidate", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, scope, major, ok := DependencyApprovalKey(tc.change)
			if name != tc.wantName || scope != tc.wantScope || major != tc.wantMajor || ok != tc.wantOK {
				t.Fatalf("DependencyApprovalKey(%+v) = (%q, %q, %d, %v), want (%q, %q, %d, %v)",
					tc.change, name, scope, major, ok, tc.wantName, tc.wantScope, tc.wantMajor, tc.wantOK)
			}
		})
	}
}

// An open requirements spec keeps its operator end to end, so its approval
// is candidate-scoped, never major-scoped.
func TestOpenRequirementsSpecIsCandidateScoped(t *testing.T) {
	ctx, ws, base, tip := depsFixture(t,
		map[string]string{"requirements.txt": "flask==3.0.0\n"},
		map[string]string{"requirements.txt": "flask==3.0.0\nrequests>=2.0\nhttpx<1\n"},
	)
	changes, err := AnalyzeDependencyChanges(ctx, ws, base, tip)
	if err != nil {
		t.Fatalf("AnalyzeDependencyChanges failed: %v", err)
	}
	for _, name := range []string{"requests", "httpx"} {
		got := findChanges(changes, func(c DependencyChange) bool { return c.Name == name })
		if len(got) != 1 {
			t.Fatalf("expected %q to hold once, got %+v", name, changes)
		}
		if _, scope, _, ok := DependencyApprovalKey(got[0]); scope != "candidate" || ok {
			t.Fatalf("%s version %q scope = %q ok=%v, want candidate/false", name, got[0].Version, scope, ok)
		}
	}
}
