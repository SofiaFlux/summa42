package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/runmanifest"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type chunkedPlanStub struct{}

func (chunkedPlanStub) Plan(context.Context, ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	return ghtriage.PlanOutput{
		Summary: "Shrink the big files",
		Steps: []ghtriage.PlanStep{
			{Objective: "Shrink internal/big1.go and internal/big2.go", DoneWhen: "both files are smaller"},
		},
		AllowedPaths: []string{"internal/big1.go", "internal/big2.go"},
	}, nil
}

type chunkedPlanReviewStub struct{}

func (chunkedPlanReviewStub) ReviewPlan(context.Context, ghtriage.PlanReviewInput) (ghtriage.PlanReviewOutput, error) {
	return ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "scope fits"}, nil
}

type chunkedImplementStub struct{}

func (chunkedImplementStub) Implement(context.Context, ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
	smaller := strings.Repeat("// edited line\n", 8000)
	return ghtriage.ImplementationOutput{Summary: "shrink big files", Edits: []repoworkspace.Edit{
		{Path: "internal/big1.go", Content: smaller},
		{Path: "internal/big2.go", Content: smaller},
	}}, nil
}

// B1 (F26-O2): through runGHCodeReview with an applied manifest whose
// sandbox.max_diff_bytes raises the review ceiling to 2 MiB, a real
// repository and a scripted reviewer binary: the candidate above the
// one-call threshold is reviewed in chunk calls plus integration, and
// the printed result carries the chunked record. Without the manifest
// limit reaching the reviewer, PlanReview would refuse the candidate.
func TestRunGHCodeReviewChunkedFromManifest(t *testing.T) {
	ctx := context.Background()
	t.Setenv("SUMMA42_MODEL_USER", modelruntest.User)
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", modelruntest.ReviewerUser)
	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := modelruntest.LockModelHome(); err != nil {
		t.Fatal(err)
	}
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
	repo["sandbox"] = map[string]any{"max_diff_bytes": repoworkspace.MaxChunkedReviewBytes, "publish_mode": "git_push"}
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
	if err := os.MkdirAll(filepath.Join(repoDir, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("// base line\n", 16000)
	for name, content := range map[string]string{
		"AGENTS.md":        "rules\n",
		"internal/code.go": "package internal\n",
		"internal/big1.go": big,
		"internal/big2.go": big,
	} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("commit", "-qm", "base")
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
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM missions WHERE mission_id=?`, missionID); err != nil {
		t.Fatal(err)
	}
	_ = store.DB().Close()

	f := newTriageDriverFixture(t, cfg)
	revision := "2026-09-28T10:00:00Z"
	snapshotRaw, err := json.Marshal(ghtriage.Snapshot{
		Repo: "SofiaFlux/summa42", Issue: 42, Title: "Shrink big files", Body: "too big",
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
	created, task, err := f.cases.EnsureAndMaterialize(ctx, f.execSvc, workflowcase.Observation{
		MissionID: f.mission, Source: ghtriage.SourceGitHub, ObjectID: "SofiaFlux/summa42#42",
		RevisionID: revision, EvidenceID: string(snapshot.ID),
		FirstWork: workflow.WorkProposal{
			Kind: ghtriage.TaskClass, RequiredCapabilities: []string{ghtriage.RequiredCapability},
			AuthorityCeiling: []string{ghtriage.RequiredCapability}, ProposedActions: []string{"github.issue.read"},
		},
		Grant:    workflow.Grant{Capabilities: []string{ghtriage.RequiredCapability}, Actions: []string{"github.issue.read"}},
		MaxSteps: 6, RemainingBudget: 12,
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
	if _, err := f.store.DB().ExecContext(ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`,
		`{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, created.ID); err != nil {
		t.Fatal(err)
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidence, chunkedPlanStub{})
	if err := planner.SetGrounding(ghtriage.GroundingConfig{
		Source: repoworkspace.Config{
			LocalPath: repoDir, Repository: "SofiaFlux/summa42", Commit: commit,
			Paths: []string{"AGENTS.md", "internal/code.go"},
		},
		AllowedPaths:       []string{"internal/big1.go", "internal/big2.go"},
		ValidationCommands: [][]string{{"test", "-f", "internal/code.go"}},
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := planner.Tick(ctx, f.mission); err != nil || out.Planned != 1 {
		t.Fatalf("plan %+v %v", out, err)
	}
	if reviewed, err := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidence, chunkedPlanReviewStub{}).Tick(ctx, f.mission); err != nil || reviewed.Reviewed != 1 || len(reviewed.Failures) != 0 {
		t.Fatalf("plan review %+v %v", reviewed, err)
	}
	validator, err := repoworkspace.NewValidator(modelruntest.ValidationUser, modelruntest.User, nil, 0, filepath.Join(t.TempDir(), "validation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	impl := ghtriage.NewImplementer(f.cases, f.execSvc, f.verifSvc, f.evidence, chunkedImplementStub{}).
		WithValidator(validator).
		WithAgentic(ghtriage.AgenticConfig{
			AllowedPrefixes: []string{"internal/"},
			MaxDiffBytes:    repoworkspace.MaxChunkedReviewBytes,
			PublishMode:     "git_push",
		})
	got, err := impl.Prepare(ctx, created.ID, repoDir, t.TempDir())
	if err != nil || got.Record == nil || !got.Record.AllPassed {
		t.Fatalf("implementation %+v %v", got, err)
	}
	f.Close()
	// The reviewer isolation probe refuses when another role's home is
	// readable by the reviewer uid; validation is done by now.
	if err := os.Chmod(modelruntest.ReviewHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modelruntest.ValidationHome(), 0); err != nil {
		t.Fatal(err)
	}

	prompts := filepath.Join(t.TempDir(), "prompts")
	binary := filepath.Join(t.TempDir(), "reviewer")
	script := "#!/bin/sh\ncat >> " + prompts + "\nprintf '\\n@@CALL@@\\n' >> " + prompts + "\nprintf '%s' '{\"verdict\":\"ACCEPT\",\"reason\":\"ok\"}'\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	readStdout := captureStdout(t)
	err = runGHCodeReview(ctx, []string{
		"--case", string(created.ID),
		"--source-repo", repoDir,
		"--model-binary", binary,
		"--model-user", modelruntest.ReviewerUser,
		"--model-timeout", "30s",
	})
	if err != nil {
		t.Fatalf("runGHCodeReview chunked: %v (stdout %s)", err, readStdout())
	}
	var result ghtriage.CodeReviewResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(readStdout())), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.Record == nil || result.Record.Chunked == nil || len(result.Record.Chunked.Chunks) != 2 || result.Record.Chunked.Integration == nil {
		t.Fatalf("result = %+v, want accepted chunked review with 2 chunks and integration", result)
	}
	rawPrompts, err := os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(string(rawPrompts), "\n@@CALL@@\n")
	if len(calls) != 4 {
		t.Fatalf("reviewer calls=%d, want 2 chunks + integration", len(calls)-1)
	}
	if !strings.Contains(calls[0], `"chunk"`) || !strings.Contains(calls[0], "internal/big1.go") || strings.Count(calls[0], "// base line") < 16000 {
		t.Fatalf("first chunk prompt lacks chunk ref or complete contents")
	}
	if !strings.Contains(calls[2], `"chunk_verdicts"`) {
		t.Fatalf("integration prompt lacks chunk_verdicts")
	}
}
