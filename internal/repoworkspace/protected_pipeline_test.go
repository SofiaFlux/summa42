package repoworkspace

import (
	"path/filepath"
	"testing"
)

func TestProtectedPipelineFilesRejectedInEveryProject(t *testing.T) {
	cases := []string{
		".github/workflows/ci.yml",
		".github/actions/deploy/action.yml",
		".github/dependabot.yml",
		".GiThUb/Workflows/release.yml",
		"azure-pipelines.yml",
		"services/api/azure-pipelines-prod.yaml",
		".gitlab-ci.yml",
		"Jenkinsfile",
		".circleci/config.yml",
	}
	for _, p := range cases {
		if !IsProtectedPipelinePath(p, nil) {
			t.Errorf("IsProtectedPipelinePath(%q) = false, want true", p)
		}
		if err := ValidateEdits([]string{p}, []Edit{{Path: p, Content: "x\n"}}); err == nil {
			t.Errorf("ValidateEdits allowed protected pipeline path %q", p)
		}
	}

	// Custom project manifest pipeline_paths are also rejected even for greenfield collections.
	if !IsProtectedPipelinePath("deploy/custom-release.yml", []string{"deploy/custom-*"}) {
		t.Fatal("expected manifest pipeline_paths pattern to reject deploy/custom-release.yml")
	}
	if IsProtectedPipelinePath("internal/app/main.go", []string{"deploy/"}) {
		t.Fatal("normal source path must not be flagged as protected pipeline path")
	}

	// Bundle collection must reject protected pipeline commits even when Greenfield=true.
	ctx, sourceRepo, baseSHA, agentRepo := initBundleTestRepos(t)
	commitInRepo(t, ctx, agentRepo, "Agent", "ci edit", map[string]string{
		".github/workflows/evil.yml": "name: evil\non: push\n",
	})
	exportDir := t.TempDir()
	makeBundle(t, ctx, agentRepo, baseSHA, exportDir)
	if _, err := CollectBundleCandidate(ctx, CollectBundleOptions{
		SourceRepo:  sourceRepo,
		BaseSHA:     baseSHA,
		ExportDir:   exportDir,
		WorkRepoDir: filepath.Join(t.TempDir(), "work"),
		Greenfield:  true,
	}); err == nil {
		t.Fatal("expected CollectBundleCandidate to reject .github/workflows/evil.yml in greenfield project")
	}
}
