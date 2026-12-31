package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

func setupBoxManifestHome(t *testing.T) (home string, collectiveID, missionID string, owner identity.Signer, manifestJSON []byte) {
	t.Helper()
	ctx := context.Background()
	home = t.TempDir()
	t.Setenv("SUMMA42_HOME", home)
	stateDir := filepath.Join(home, "state")
	evDir := filepath.Join(home, "evidence")
	keysDir := filepath.Join(home, "keys")
	for _, d := range []string{stateDir, evDir, keysDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(stateDir, "summa42.db")
	store, err := state.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()

	owner, err = identity.CreateLocalEd25519(filepath.Join(keysDir, "owner.key"), "owner")
	if err != nil {
		t.Fatal(err)
	}
	cube, err := identity.CreateLocalEd25519(filepath.Join(keysDir, "cube.key"), "cube")
	if err != nil {
		t.Fatal(err)
	}
	rootKey, err := identity.CreateLocalEd25519(filepath.Join(keysDir, "root.key"), "root")
	if err != nil {
		t.Fatal(err)
	}
	initRes, err := bootstrap.New(store, clock.System{}).Init(ctx, bootstrap.InitRequest{
		Constitution: []byte(bootstrap.DefaultConstitution), Owner: owner, Cube: cube, ConstitutionalRoot: rootKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := localconfig.Write(home, localconfig.Config{
		Version:                       localconfig.CurrentVersion,
		CollectiveID:                  initRes.CollectiveID,
		OwnerPrincipalID:              initRes.OwnerPrincipalID,
		CubePrincipalID:               initRes.CubePrincipalID,
		ConstitutionalRootPrincipalID: initRes.ConstitutionalRootPrincipalID,
		ConstitutionHash:              initRes.ConstitutionHash,
		ActivePolicySetID:             initRes.PolicySetID,
		DatabasePath:                  dbPath,
		EvidencePath:                  evDir,
		ControlToken:                  "0123456789abcdef0123456789abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(home, "repos", "summa42")
	wsDir := filepath.Join(home, "ws")
	credFile := filepath.Join(home, "github_token")
	for _, d := range []string{repoDir, wsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initManifestTestRepo(t, repoDir)
	if err := os.WriteFile(credFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	valUser := "bin"
	manifest := map[string]any{
		"schema_version":    1,
		"project":           "summa42",
		"mission_statement": "Maintain summa42",
		"data_class":        "public",
		"workspace_root":    wsDir,
		"repositories": []map[string]any{{
			"id":               "main",
			"host":             "github",
			"repository":       "SofiaFlux/summa42",
			"local_path":       repoDir,
			"base_branch":      "main",
			"credential_file":  credFile,
			"data_class":       "public",
			"allowed_prefixes": []string{"internal/"},
			"context_files":    []string{"AGENTS.md"},
			"validation": map[string]any{
				"commands": [][]string{{"go", "test", "./..."}},
				"user":     valUser,
				"timeout":  "10m",
			},
			"intake": map[string]any{
				"maintainers":      []string{"owner-login"},
				"bot_login":        "summa42-bot",
				"auto_grant_label": "summa42-pilot",
				"poll_interval":    "45s",
			},
			"case_grants": map[string]any{
				"capabilities":      []string{"github.issue.read", "workspace.repo.write", "workspace.test"},
				"actions":           []string{"github.issue.read", "workspace.repo.write", "workspace.test"},
				"work_capabilities": []string{"workspace.repo.write", "workspace.test"},
			},
		}},
		"models": map[string]any{
			"producer": map[string]any{
				"binary": "codex", "user": "nobody", "timeout": "20m",
			},
			"reviewer": map[string]any{
				"binary": "claude", "user": "daemon", "timeout": "15m",
			},
		},
		"limits": map[string]any{
			"max_steps":          4,
			"remaining_budget":   12,
			"max_repairs":        2,
			"lease_duration":     "6m",
			"heartbeat_interval": "1m",
			"max_wall_time":      "2h",
		},
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "projects", "summa42"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "summa42", "project.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	projSvc := project.New(store, clock.System{})
	cCmd, err := project.NewCreateCommand(owner, initRes.CollectiveID, "summa42", "Summa42", "Create", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projSvc.CreateSigned(ctx, cCmd); err != nil {
		t.Fatal(err)
	}
	mID := "mission_test_1"
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO missions(mission_id, statement, active, created_at) VALUES (?, 'Maintain', 1, '2026-11-27T12:00:00Z')`, mID); err != nil {
		t.Fatal(err)
	}
	return home, string(initRes.CollectiveID), mID, owner, raw
}

func TestUnsignedManifestRefused(t *testing.T) {
	setupBoxManifestHome(t)
	err := runGHIntake(context.Background(), []string{"--project", "summa42", "--once"})
	if !errors.Is(err, project.ErrManifestUnsigned) {
		t.Fatalf("runGHIntake unsigned manifest err = %v, want ErrManifestUnsigned", err)
	}
	err = runServe(context.Background(), []string{"--project", "summa42"})
	if !errors.Is(err, project.ErrManifestUnsigned) {
		t.Fatalf("runServe unsigned manifest err = %v, want ErrManifestUnsigned", err)
	}
}

func TestEditedManifestRefusedUntilReapplied(t *testing.T) {
	home, colID, _, owner, raw := setupBoxManifestHome(t)
	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	projSvc := project.New(store, clock.System{})
	proj, err := projSvc.Get(context.Background(), "summa42")
	if err != nil {
		t.Fatal(err)
	}
	_, digest, err := project.LoadManifestFile(home, "summa42")
	if err != nil {
		t.Fatal(err)
	}
	applyCmd, err := project.NewApplyCommand(owner, domain.ID(colID), proj.ID, "summa42", digest, "apply", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projSvc.ApplyManifestSigned(context.Background(), applyCmd); err != nil {
		t.Fatal(err)
	}
	_ = store.DB().Close()

	// Edit project.json without reapplying.
	edited := strings.Replace(string(raw), `"max_steps": 4`, `"max_steps": 9`, 1)
	if err := os.WriteFile(filepath.Join(home, "projects", "summa42", "project.json"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	err = runGHIntake(context.Background(), []string{"--project", "summa42", "--once"})
	if !errors.Is(err, project.ErrManifestMismatch) {
		t.Fatalf("runGHIntake edited manifest err = %v, want ErrManifestMismatch", err)
	}
}

func TestPipelineFlagsAndManifestAreEquivalent(t *testing.T) {
	home, colID, mID, owner, _ := setupBoxManifestHome(t)
	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	projSvc := project.New(store, clock.System{})
	proj, err := projSvc.Get(context.Background(), "summa42")
	if err != nil {
		t.Fatal(err)
	}
	_, digest, err := project.LoadManifestFile(home, "summa42")
	if err != nil {
		t.Fatal(err)
	}
	applyCmd, err := project.NewApplyCommand(owner, domain.ID(colID), proj.ID, "summa42", digest, "apply", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projSvc.ApplyManifestSigned(context.Background(), applyCmd); err != nil {
		t.Fatal(err)
	}
	_ = store.DB().Close()

	intakeArgs, pipelineArgs, workerArgs, _, err := manifestArgsForProject(context.Background(), home, cfg, "summa42", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject failed: %v", err)
	}

	gotIntake, gotPoll, err := parseGHIntakeFlags(intakeArgs)
	if err != nil {
		t.Fatalf("parseGHIntakeFlags(manifest): %v", err)
	}
	explicitIntake, explicitPoll, err := parseGHIntakeFlags([]string{
		"--mission", mID,
		"--envelope", string(proj.EnvelopeID),
		"--repo", "SofiaFlux/summa42",
		"--maintainer", "owner-login",
		"--grant-capability", "github.issue.read",
		"--grant-capability", "workspace.repo.write",
		"--grant-capability", "workspace.test",
		"--grant-action", "github.issue.read",
		"--grant-action", "workspace.repo.write",
		"--grant-action", "workspace.test",
		"--work-capability", "workspace.repo.write",
		"--work-capability", "workspace.test",
		"--bot-login", "summa42-bot",
		"--auto-grant-label", "summa42-pilot",
		"--credential-file", filepath.Join(home, "github_token"),
		"--max-steps", "4",
		"--remaining-budget", "12",
		"--poll-interval", "45s",
		"--once",
	})
	if err != nil {
		t.Fatalf("parseGHIntakeFlags(explicit): %v", err)
	}
	if !reflect.DeepEqual(gotIntake, explicitIntake) || gotPoll != explicitPoll {
		t.Fatalf("intake mismatch:\ngot = %+v (%s)\nwant = %+v (%s)", gotIntake, gotPoll, explicitIntake, explicitPoll)
	}

	gotWorker, err := parseWorkerFlagsCtx(context.Background(), workerArgs)
	if err != nil {
		t.Fatalf("parseWorkerFlagsCtx(manifest): %v", err)
	}
	explicitWorker, err := parseWorkerFlagsCtx(context.Background(), []string{
		"--workspace-root", filepath.Join(home, "ws"),
		"--poll-interval", "45s",
		"--lease-duration", "6m",
		"--heartbeat-interval", "1m",
		"--max-wall-time", "2h",
		"--credential-file", filepath.Join(home, "github_token"),
		"--model-binary", "codex",
		"--model-user", "nobody",
		"--model-timeout", "20m",
		"--once",
	})
	if err != nil {
		t.Fatalf("parseWorkerFlagsCtx(explicit): %v", err)
	}
	if !reflect.DeepEqual(gotWorker, explicitWorker) {
		t.Fatalf("worker flags mismatch:\ngot = %+v\nwant = %+v", gotWorker, explicitWorker)
	}

	gotPipe, gotInterval, err := parsePipelineFlags([]string{"--project", "summa42", "--once"})
	if err != nil {
		t.Fatalf("parsePipelineFlags(--project): %v", err)
	}
	valUser := "bin"
	explicitPipe, explicitInterval, err := parsePipelineFlags([]string{
		"--mission", mID,
		"--project-id", string(proj.ID),
		"--source-repo", filepath.Join(home, "repos", "summa42"),
		"--source-repository", "SofiaFlux/summa42",
		"--repository", "SofiaFlux/summa42",
		"--base-branch", "main",
		"--workspace-root", filepath.Join(home, "ws"),
		"--credential-file", filepath.Join(home, "github_token"),
		"--max-repairs", "2",
		"--model-binary", "codex", "--model-user", "nobody", "--model-timeout", "20m",
		"--review-model-binary", "claude", "--review-model-user", "daemon", "--review-model-timeout", "15m",
		"--source-sha", gitInManifestRepo(t, filepath.Join(home, "repos", "summa42"), "rev-parse", "refs/heads/main^{commit}"),
		"--allowed-prefix", "internal/",
		"--context-file", "AGENTS.md",
		"--validation-command-json", `["go","test","./..."]`,
		"--validation-user", valUser,
		"--validation-timeout", "10m",
		"--once",
	})
	if err != nil {
		t.Fatalf("parsePipelineFlags(explicit): %v", err)
	}
	if gotInterval != explicitInterval ||
		gotPipe.producerUser != explicitPipe.producerUser ||
		gotPipe.reviewerUser != explicitPipe.reviewerUser ||
		gotPipe.reviewerPool != explicitPipe.reviewerPool ||
		!reflect.DeepEqual(gotPipe.reviewArgv, explicitPipe.reviewArgv) {
		t.Fatalf("pipeline mismatch:\ngot=(%s,%+v)\nwant=(%s,%+v)", gotInterval, gotPipe, explicitInterval, explicitPipe)
	}
	// F62: the stage arguments themselves must match, plan and plan-review
	// included; comparing only the pipeline fields let a missing
	// --source-sha through.
	stageArgs := func(pipe *pipeline) map[string][]string {
		out := map[string][]string{}
		for _, stage := range append(slices.Clone(pipe.stages), pipe.perCase...) {
			out[stage.name] = stage.args
		}
		return out
	}
	if got, want := stageArgs(gotPipe), stageArgs(explicitPipe); !reflect.DeepEqual(got, want) {
		t.Fatalf("pipeline stage args mismatch:\ngot = %v\nwant = %v", got, want)
	}
	if _, _, err := parsePipelineFlags([]string{"--project", "summa42", "--once", "--base-branch", "main"}); err == nil {
		t.Fatal("expected --project + conflicting pipeline flag to fail")
	}
	if len(pipelineArgs) == 0 {
		t.Fatal("pipelineArgs empty")
	}
}

func manifestArgsFixture(fallbackFile string) (project.Project, project.Manifest) {
	proj := project.Project{Slug: "daas", EnvelopeID: domain.ID("env-1")}
	m := project.Manifest{
		Project:       "daas",
		DataClass:     project.DataClassPublic,
		WorkspaceRoot: "/var/lib/summa42/ws/daas",
		Repositories: []project.RepositorySpec{{
			ID:             "summa-gh",
			Host:           project.HostGitHub,
			Repository:     "SofiaFlux/summa42",
			LocalPath:      "/var/lib/summa42/repos/summa42",
			BaseBranch:     "main",
			CredentialFile: "/etc/summa42/creds/github_token",
		}},
		Models: project.ModelSetSpec{
			Producer: project.ModelSpec{Binary: "cmd", User: "summa42-model"},
			Reviewer: project.ModelSpec{Binary: "cmd", User: "summa42-review"},
		},
		Limits: project.LimitsSpec{MaxSteps: 3, RemainingBudget: 10, MaxRepairs: 2},
	}
	m.Models.FallbackReviewersFile = fallbackFile
	return proj, m
}

func TestManifestModeNeverUsesDefaultFallbackFile(t *testing.T) {
	// Manifest mode with no fallback list must pass an explicit empty
	// --fallback-reviewers flag, so run-gh-pipeline never falls back to
	// the ~/.summa42/fallback-reviewers.json default.
	proj, m := manifestArgsFixture("")
	_, pipeline, _, err := buildManifestArgs(proj, m, domain.ID("mission-1"), true)
	if err != nil {
		t.Fatalf("buildManifestArgs: %v", err)
	}
	if !slices.Contains(pipeline, "--fallback-reviewers=") {
		t.Fatalf("pipeline argv must explicitly pass an empty --fallback-reviewers flag, got: %v", pipeline)
	}
	for _, a := range pipeline {
		if a == "--fallback-reviewers="+defaultFallbackReviewers() {
			t.Fatalf("pipeline argv must not use the default fallback file, got: %v", pipeline)
		}
	}

	// A manifest that names a fallback list passes that path through.
	proj, m = manifestArgsFixture("/etc/summa42/fallback-reviewers.json")
	_, pipeline, _, err = buildManifestArgs(proj, m, domain.ID("mission-1"), true)
	if err != nil {
		t.Fatalf("buildManifestArgs: %v", err)
	}
	if !slices.Contains(pipeline, "--fallback-reviewers=/etc/summa42/fallback-reviewers.json") {
		t.Fatalf("pipeline argv must pass the manifest fallback file, got: %v", pipeline)
	}
}

// gitInManifestRepo runs git in dir with a fixed identity and returns its
// trimmed output.
func gitInManifestRepo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...)
	c.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Base", "GIT_AUTHOR_EMAIL=b@t",
		"GIT_COMMITTER_NAME=Base", "GIT_COMMITTER_EMAIL=b@t",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// initManifestTestRepo turns dir into a real repository with one commit on
// main, so a manifest naming it as local_path can resolve its base commit
// (F62).
func initManifestTestRepo(t *testing.T, dir string) {
	t.Helper()
	gitInManifestRepo(t, dir, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, "internal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "internal", "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInManifestRepo(t, dir, "add", "AGENTS.md", "internal/keep.txt")
	gitInManifestRepo(t, dir, "commit", "-qm", "base")
}

// applyBoxManifest applies the fixture manifest for slug summa42.
func applyBoxManifest(t *testing.T, home, colID string, owner identity.Signer) {
	t.Helper()
	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	projSvc := project.New(store, clock.System{})
	proj, err := projSvc.Get(context.Background(), "summa42")
	if err != nil {
		t.Fatal(err)
	}
	_, digest, err := project.LoadManifestFile(home, "summa42")
	if err != nil {
		t.Fatal(err)
	}
	applyCmd, err := project.NewApplyCommand(owner, domain.ID(colID), proj.ID, "summa42", digest, "apply", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projSvc.ApplyManifestSigned(context.Background(), applyCmd); err != nil {
		t.Fatal(err)
	}
}

func manifestPipelineSHA(t *testing.T, pipeline []string) string {
	t.Helper()
	for _, a := range pipeline {
		if sha, ok := strings.CutPrefix(a, "--source-sha="); ok {
			return sha
		}
	}
	t.Fatalf("pipeline argv has no --source-sha: %v", pipeline)
	return ""
}

// F62: a manifest Project's plan stage must parse, grounded on the tip of
// base_branch in the manifest's local_path.
func TestManifestPlanStageParses(t *testing.T) {
	home, colID, _, owner, _ := setupBoxManifestHome(t)
	applyBoxManifest(t, home, colID, owner)
	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	_, pipelineArgs, _, _, err := manifestArgsForProject(context.Background(), home, cfg, "summa42", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject: %v", err)
	}
	repoDir := filepath.Join(home, "repos", "summa42")
	tip := gitInManifestRepo(t, repoDir, "rev-parse", "refs/heads/main^{commit}")
	if sha := manifestPipelineSHA(t, pipelineArgs); sha != tip {
		t.Fatalf("manifest --source-sha = %s, want tip of main %s", sha, tip)
	}
	pipe, _, err := parsePipelineFlags(pipelineArgs)
	if err != nil {
		t.Fatalf("parsePipelineFlags(manifest): %v", err)
	}
	var planArgs, reviewArgs []string
	for _, stage := range pipe.stages {
		switch stage.name {
		case "plan":
			planArgs = stage.args
		case "plan-review":
			reviewArgs = stage.args
		}
	}
	if planArgs == nil {
		t.Fatal("pipeline has no plan stage")
	}
	_, grounding, _, err := parseGHPlanFlags(planArgs)
	if err != nil {
		t.Fatalf("parseGHPlanFlags(plan stage args %v): %v", planArgs, err)
	}
	if grounding == nil || grounding.Source.Commit != tip {
		t.Fatalf("plan grounding = %+v, want commit %s", grounding, tip)
	}
	if !slices.Contains(reviewArgs, "--source-sha="+tip) {
		t.Fatalf("plan-review args %v lack --source-sha=%s", reviewArgs, tip)
	}
}

// F62: the base commit is resolved per pass, not pinned at first expansion.
func TestManifestBaseCommitResolvedPerPass(t *testing.T) {
	home, colID, _, owner, _ := setupBoxManifestHome(t)
	applyBoxManifest(t, home, colID, owner)
	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	_, first, _, _, err := manifestArgsForProject(context.Background(), home, cfg, "summa42", true)
	if err != nil {
		t.Fatalf("first manifestArgsForProject: %v", err)
	}
	repoDir := filepath.Join(home, "repos", "summa42")
	if err := os.WriteFile(filepath.Join(repoDir, "internal", "keep.txt"), []byte("keep 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInManifestRepo(t, repoDir, "commit", "-qam", "second")
	tip := gitInManifestRepo(t, repoDir, "rev-parse", "refs/heads/main^{commit}")

	_, second, _, _, err := manifestArgsForProject(context.Background(), home, cfg, "summa42", true)
	if err != nil {
		t.Fatalf("second manifestArgsForProject: %v", err)
	}
	if sha := manifestPipelineSHA(t, second); sha != tip {
		t.Fatalf("second pass --source-sha = %s, want new tip %s", sha, tip)
	}
	if manifestPipelineSHA(t, first) == tip {
		t.Fatal("first pass already used the second commit; the fixture did not move main")
	}
}

// F62: a missing base branch fails that Project's pass only; the other
// Project in the same round still gets a pipeline with its base commit.
func TestManifestMissingBaseBranchFailsOnlyThatProject(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	f.addProjectWithManifest(t, "alpha", true)
	f.addProjectWithManifest(t, "beta", true)
	alphaRepo := filepath.Join(f.home, "repos", "alpha")
	gitInManifestRepo(t, alphaRepo, "checkout", "-q", "-b", "other")
	gitInManifestRepo(t, alphaRepo, "branch", "-qD", "main")

	if _, _, _, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "alpha", true); err == nil {
		t.Fatal("manifestArgsForProject(alpha without main) succeeded, want a base-branch failure")
	} else if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "main") {
		t.Fatalf("alpha failure should name the Project and branch, got: %v", err)
	}

	served := map[string][]string{}
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(_ context.Context, slug string, intake, pipeline, worker []string) error {
			served[slug] = pipeline
			return nil
		},
	}
	if err := coord.runRound(context.Background()); err != nil {
		t.Fatalf("runRound: %v", err)
	}
	if _, ok := served["alpha"]; ok {
		t.Fatal("alpha was served despite its missing base branch")
	}
	betaTip := gitInManifestRepo(t, filepath.Join(f.home, "repos", "beta"), "rev-parse", "refs/heads/main^{commit}")
	if sha := manifestPipelineSHA(t, served["beta"]); sha != betaTip {
		t.Fatalf("beta --source-sha = %s, want %s", sha, betaTip)
	}
}
