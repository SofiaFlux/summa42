package main

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/ghissue"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/runmanifest"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

func TestBuildManifestArgsEmitsGreenfield(t *testing.T) {
	proj, m := manifestArgsFixture("")
	m.Repositories[0].AllowedPrefixes = []string{"internal/"}
	m.Repositories[0].ContextFiles = []string{"AGENTS.md"}
	m.Repositories[0].Validation.Commands = [][]string{{"go", "test", "./..."}}
	_, pipeline, _, err := buildManifestArgs(proj, m, domain.ID("mission-1"), true)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(pipeline, "--greenfield") {
		t.Fatalf("pipeline emits --greenfield without the manifest mark: %v", pipeline)
	}
	m.Repositories[0].Sandbox.Greenfield = true
	_, pipeline, _, err = buildManifestArgs(proj, m, domain.ID("mission-1"), true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pipeline, "--greenfield") {
		t.Fatalf("pipeline lacks --greenfield for a greenfield manifest: %v", pipeline)
	}
	// The flag round-trips through the grounding flags the pipeline forwards
	// to run-gh-plan.
	flags := flag.NewFlagSet("run-gh-plan", flag.ContinueOnError)
	grounding := registerGroundingFlags(flags)
	args := []string{"--source-repo=/repo", "--source-repository=o/r",
		"--source-sha=" + strings.Repeat("a", 40), "--greenfield",
		"--allowed-prefix=internal/", "--context-file=AGENTS.md",
		`--validation-command-json=["go","test","./..."]`}
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	cfg, err := grounding.config()
	if err != nil || cfg == nil || !cfg.Greenfield {
		t.Fatalf("grounding config = %+v %v", cfg, err)
	}
	if !slices.Contains(grounding.argv(), "--greenfield=true") {
		t.Fatalf("forwarded argv lacks --greenfield: %v", grounding.argv())
	}
}

// Through runGHPlan with an applied signed manifest (R3): the --greenfield
// flag is only a request, the manifest's sandbox.greenfield is the authority,
// and an empty repository (one --allow-empty commit) plans.
func TestRunGHPlanGreenfieldFromManifest(t *testing.T) {
	ctx := context.Background()
	t.Setenv("SUMMA42_MODEL_USER", modelruntest.User)
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", modelruntest.ReviewerUser)
	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := modelruntest.LockReviewHome(); err != nil {
		t.Fatal(err)
	}

	home, colID, missionID, owner, raw := setupBoxManifestHome(t)
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["agentic"] = "preferred"
	repo := manifest["repositories"].([]any)[0].(map[string]any)
	repo["sandbox"] = map[string]any{"greenfield": true}
	edited, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "summa42", "project.json"), edited, 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(home, "repos", "summa42")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	git("commit", "-q", "--allow-empty", "-m", "empty")
	commit := git("rev-parse", "HEAD")

	cfg, err := localconfig.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	projSvc := project.New(store, clock.System{})
	proj, err := projSvc.Get(ctx, "summa42")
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
	if _, err := projSvc.ApplyManifestSigned(ctx, applyCmd); err != nil {
		t.Fatal(err)
	}
	// The fixture creates its own active Mission; drop the manifest home's.
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM missions WHERE mission_id=?`, missionID); err != nil {
		t.Fatal(err)
	}
	_ = store.DB().Close()

	f := newTriageDriverFixture(t, cfg)
	revision := "2026-09-28T10:00:00Z"
	snapshotRaw, err := json.Marshal(ghtriage.Snapshot{
		Repo: "SofiaFlux/summa42", Issue: 42, Title: "Build the thing", Body: "from scratch",
		Author: "maintainer", Labels: []string{"bug"}, Triage: "bug", UpdatedAt: revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.evidence.Put(ctx, strings.NewReader(string(snapshotRaw)), evidence.Metadata{
		MediaType: "application/json", Kind: ghissue.SnapshotKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, task, err := f.cases.EnsureAndMaterialize(ctx, f.execSvc, workflowcase.Observation{
		MissionID: f.mission, Source: ghtriage.SourceGitHub, ObjectID: "SofiaFlux/summa42#42",
		RevisionID: revision, EvidenceID: string(snapshot.ID),
		FirstWork: workflow.WorkProposal{
			Kind: ghtriage.TaskClass, RequiredCapabilities: []string{ghtriage.RequiredCapability},
			AuthorityCeiling: []string{ghtriage.RequiredCapability}, ProposedActions: []string{"github.issue.read"},
		},
		Grant:    workflow.Grant{Capabilities: []string{ghtriage.RequiredCapability}, Actions: []string{"github.issue.read"}},
		MaxSteps: 4, RemainingBudget: 12,
	}, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: f.mission},
		TaskClass:            ghtriage.TaskClass,
		Objective:            "Triage SofiaFlux/summa42#42",
		AcceptanceCriteria:   []string{"triage decision recorded for " + revision},
		RequiredCapabilities: []string{ghtriage.RequiredCapability},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{ghtriage.RequiredCapability},
		ResourceEnvelopeID:   f.envelope,
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := f.execSvc.StartAttempt(ctx, task.ID, ghtriage.ExecutorKind, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := (ghtriage.Decision{
		Schema: ghtriage.DecisionSchema, Repository: "SofiaFlux/summa42", Issue: 42, Revision: revision,
		TriageRulesVersion: ghtriage.TriageRulesVersion, DispositionRulesVersion: ghtriage.DispositionRulesVersion,
		Stage1:             ghtriage.Stage1Result{Triage: ghtriage.TriageBug, Signals: []string{"has-repro"}},
		Stage2:             &ghtriage.Stage2Output{IsActionable: true, Scope: ghtriage.ScopeSmall, Rationale: "enough detail"},
		Stage3:             &ghtriage.Stage3Result{Disposition: ghtriage.DispositionReadyToPlan, Rule: "actionable-without-repro-small-or-medium"},
		SnapshotEvidenceID: string(snapshot.ID),
	}).Canonical()
	if err != nil {
		t.Fatal(err)
	}
	stored, err := f.evidence.Put(ctx, strings.NewReader(string(decision)), evidence.Metadata{
		MediaType: "text/plain", Kind: ghtriage.KindDecision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.verifSvc.CompleteAttempt(ctx, attempt.ID, verification.CompletionManifest{
		EvidenceIDs: []domain.ID{stored.ID},
	}); err != nil {
		t.Fatal(err)
	}
	driver := ghtriage.NewDriver(f.cases, f.execSvc, f.verifSvc,
		runmanifest.New(f.store, runmanifest.StaticContext{TEBProfile: teb.EnforcedOfflineProfile()}),
		f.evidence, clock.System{})
	if result, err := driver.Tick(ctx, f.mission); err != nil || len(result.Failures) != 0 {
		t.Fatalf("driver tick: %+v %v", result, err)
	}
	f.Close()

	binary := filepath.Join(t.TempDir(), "model")
	answer := `{"summary":"Create the entry point","steps":[{"objective":"Create internal/main.go","done_when":"internal/main.go exists and builds"}],"allowed_paths":["internal/main.go"]}`
	script := "#!/bin/sh\ncat > /dev/null\nprintf '%s' '" + answer + "'\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	readStdout := captureStdout(t)
	err = runGHPlan(ctx, []string{
		"--mission", string(f.mission),
		"--model-binary", binary, "--model-timeout", "10s",
		"--source-repo", repoDir, "--source-repository", "SofiaFlux/summa42",
		"--source-sha", commit, "--greenfield",
		"--allowed-prefix", "internal/", "--context-file", "AGENTS.md",
		"--validation-command-json", `["go","test","./..."]`,
	})
	if err != nil {
		t.Fatalf("runGHPlan greenfield: %v (stdout %s)", err, readStdout())
	}
	var result ghtriage.PlannerResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(readStdout())), &result); err != nil {
		t.Fatal(err)
	}
	if result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("result = %+v, want one greenfield plan", result)
	}
}
