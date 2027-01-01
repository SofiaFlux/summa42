//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

// F50: a stage added to the pipeline later without the Project id fails here.
func TestEveryPipelineStageReceivesProjectID(t *testing.T) {
	scoped, _ := parsedPipeline(t, append(validPipelineArgs(t), "--project-id=project_b"))
	for _, s := range slices.Concat(scoped.stages, scoped.perCase) {
		if got := projectIDFromArgs(s.args); got != "project_b" {
			t.Errorf("stage %s: project id = %q, want project_b (argv %v)", s.name, got, s.args)
		}
	}
	unscoped, _ := parsedPipeline(t, validPipelineArgs(t))
	for _, s := range slices.Concat(unscoped.stages, unscoped.perCase) {
		if got := projectIDFromArgs(s.args); got != "" {
			t.Errorf("stage %s of an unscoped pipeline has project id %q", s.name, got)
		}
	}
}

func TestTakeProjectID(t *testing.T) {
	for _, args := range [][]string{
		{"--mission", "m", "--project-id=project_b"}, {"-project-id", "project_b", "--mission", "m"}, {"--mission", "m", "--project-id", " project_b "},
	} {
		rest, id, err := takeProjectID("run-gh-plan", args)
		if err != nil || id != "project_b" || !slices.Equal(rest, []string{"--mission", "m"}) {
			t.Errorf("takeProjectID(%v) = %v, %q, %v", args, rest, id, err)
		}
	}
	for _, args := range [][]string{{"--project-id="}, {"--project-id", "  "}, {"--project-id"}, {"--project-id=a", "--project-id=b"}} {
		if _, _, err := takeProjectID("run-gh-plan", args); err == nil {
			t.Errorf("takeProjectID(%v) was accepted", args)
		}
	}
	// --project is expanded only by run-gh-pipeline and run-worker.
	if err := runGHTriageDriver(context.Background(), []string{"--mission", "m", "--project", "b", "--project-id=b"}); err == nil {
		t.Error("run-gh-triage-driver accepted --project with --project-id")
	}
}

// addProjectCase registers a case under the Project's envelope, at work kind.
func (f *triageDriverFixture) addProjectCase(t *testing.T, projectID domain.ID, object, kind string) workflowcase.Case {
	t.Helper()
	ctx := context.Background()
	envelope := domain.NewID("envelope")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 100, ?)`, envelope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `INSERT OR IGNORE INTO projects(project_id, slug, name, state, envelope_id, manifest_sha256, created_at, updated_at)
		VALUES (?, ?, ?, 'ACTIVE', ?, 'digest', ?, ?)`, projectID, projectID, projectID, envelope, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `UPDATE resource_envelopes SET project_id = ? WHERE envelope_id = ?`, projectID, envelope); err != nil {
		t.Fatal(err)
	}
	caps := []string{"workspace.repo.write"}
	c, _, err := f.cases.EnsureAndMaterialize(ctx, f.execSvc, workflowcase.Observation{
		MissionID: f.mission, Source: ghtriage.SourceGitHub, ObjectID: object, RevisionID: "2026-12-01T10:00:00Z", EvidenceID: "ev",
		FirstWork: workflow.WorkProposal{Kind: kind, RequiredCapabilities: caps, AuthorityCeiling: caps, ProposedActions: caps},
		Grant:     workflow.Grant{Capabilities: caps, Actions: caps}, MaxSteps: 3, RemainingBudget: 10,
	}, execution.TaskRequest{
		Purpose: domain.PurposeRef{Kind: domain.PurposeMission, ID: f.mission}, TaskClass: kind, Objective: object,
		AcceptanceCriteria: []string{"done"}, RequiredCapabilities: caps, AuthorityCeiling: caps, ResourceEnvelopeID: envelope,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.ProjectID != projectID {
		t.Fatalf("case Project = %q, want %q", c.ProjectID, projectID)
	}
	return c
}

// rowsAbout counts everything a stage could leave behind for a case.
func (f *triageDriverFixture) rowsAbout(t *testing.T, c workflowcase.Case) [4]int {
	t.Helper()
	var got [4]int
	for i, q := range []string{
		`SELECT COUNT(*) FROM workflow_assessments WHERE case_id = ?1`,
		`SELECT COUNT(*) FROM attempts a JOIN tasks t ON t.task_id = a.task_id WHERE t.idempotency_key = ?2`,
		`SELECT COUNT(*) FROM evidence_objects WHERE ?1 <> ''`,
		`SELECT COUNT(*) FROM external_operations WHERE ?1 <> ''`,
	} {
		if err := f.store.DB().QueryRowContext(context.Background(), q, c.ID, c.CurrentWorkID).Scan(&got[i]); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return got
}

// Two Projects share one Mission and each has an ACTIVE case at implementation.
// The pass runs the real selection and the real per-case stages.
func TestScopedPipelineSkipsOtherProjectsCases(t *testing.T) {
	ctx := context.Background()
	f := newTriageDriverFixture(t, initializedCollective(t))
	defer f.Close()
	a := f.addProjectCase(t, "project_a", "o/r#1", ghtriage.ImplementationWorkKind)
	b := f.addProjectCase(t, "project_b", "o/r#2", ghtriage.ImplementationWorkKind)
	before := f.rowsAbout(t, a)

	for scope, want := range map[string][]domain.ID{"project_b": {b.ID}, "project_a": {a.ID}, "": {a.ID, b.ID}} {
		args := validPipelineArgs(t)
		args[slices.Index(args, "--mission")+1] = string(f.mission)
		if scope != "" {
			args = append(args, "--project-id="+scope)
		}
		p, _ := parsedPipeline(t, args)
		got, err := p.implementCases(ctx)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("scope %q selects %v, want %v", scope, got, want)
		}
		if scope != "project_b" {
			continue
		}
		var seen []string
		for i := range p.perCase {
			name := p.perCase[i].name
			p.perCase[i].run = func(_ context.Context, args []string) error { seen = append(seen, name+" "+args[1]); return nil }
		}
		for i := range p.stages {
			p.stages[i].run = func(context.Context, []string) error { return nil }
		}
		if err := p.pass(ctx); err != nil {
			t.Fatal(err)
		}
		if want := []string{"implement " + string(b.ID), "code-review " + string(b.ID), "publish " + string(b.ID)}; !slices.Equal(seen, want) {
			t.Fatalf("per-case stages = %v, want %v", seen, want)
		}
	}
	after, err := f.cases.Get(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Phase != a.Phase || after.CurrentWorkID != a.CurrentWorkID || f.rowsAbout(t, a) != before {
		t.Fatalf("Project A's case changed during B's pass: %+v", after)
	}
}

// The selection is not the only way in: a per-case stage takes a case ID. Each
// refuses before it runs a model, reads the credential or starts an operation.
func TestPerCaseStageRefusesOtherProjectsCase(t *testing.T) {
	ctx := context.Background()
	f := newTriageDriverFixture(t, initializedCollective(t))
	defer f.Close()
	a := f.addProjectCase(t, "project_a", "o/r#1", ghtriage.ImplementationWorkKind)
	before := f.rowsAbout(t, a)
	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	t.Setenv("SUMMA42_MODEL_USER", modelruntest.User)
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", modelruntest.ReviewerUser)
	dir := t.TempDir()
	source, work := filepath.Join(dir, "source"), filepath.Join(dir, "work")
	for _, d := range []string{source, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	marker, model := filepath.Join(dir, "model-ran"), filepath.Join(dir, "model")
	if err := os.WriteFile(model, []byte("#!/bin/sh\ncat > /dev/null\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	missingCredential := filepath.Join(dir, "no-such-token")
	for name, run := range map[string]func(project string) error{
		"implement": func(project string) error {
			return runGHImplement(ctx, []string{"--project-id=" + project, "--case", string(a.ID), "--source-repo", source, "--workspace-root", work,
				"--model-binary", model, "--model-user", modelruntest.User, "--validation-user", modelruntest.ValidationUser})
		},
		"code-review": func(project string) error {
			return runGHCodeReview(ctx, []string{"--project-id=" + project, "--case", string(a.ID), "--source-repo", source,
				"--model-binary", model, "--model-user", modelruntest.ReviewerUser})
		},
		// The credential file does not exist, so reading it would be the error.
		"publish": func(project string) error {
			return runGHPublish(ctx, []string{"--project-id=" + project, "--case", string(a.ID), "--source-repo", source,
				"--base-branch", "main", "--repository", "o/r", "--credential-file", missingCredential})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := run("project_b"); !errors.Is(err, workflowcase.ErrCaseOfOtherProject) {
				t.Fatalf("%s on another Project's case = %v, want ErrCaseOfOtherProject", name, err)
			}
			if got := f.rowsAbout(t, a); got != before {
				t.Fatalf("%s left rows behind: %v, had %v", name, got, before)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("%s ran the model", name)
			}
			// Its own Project gets past the check and fails later.
			if err := run("project_a"); err == nil || errors.Is(err, workflowcase.ErrCaseOfOtherProject) {
				t.Fatalf("%s on its own Project's case = %v, want a later error", name, err)
			} else if name == "publish" && !strings.Contains(err.Error(), "token") && !strings.Contains(err.Error(), "credential") {
				t.Fatalf("publish of the own case = %v, want the credential error", err)
			}
		})
	}
}

// The four stages that pick cases by Mission, run through their real
// run-gh-* entry points with --project-id, each given a case of project_a it
// has something to say about: scoped to project_b a stage touches nothing and
// never calls the model, scoped to project_a it reaches its case. Dropping
// WithProject from any run-gh-* wiring fails here (Opus B1 on #261).
func TestMissionStagesPickOnlyTheirProjectsCases(t *testing.T) {
	ctx := context.Background()
	f := newTriageDriverFixture(t, initializedCollective(t))
	stuck := f.addCaseWithAnUnreplayableTriage(t, "o/r#42", "2026-09-28T10:00:00Z")
	if _, err := f.store.DB().ExecContext(ctx, `UPDATE workflow_cases SET project_id = 'project_a' WHERE case_id = ?`, stuck); err != nil {
		t.Fatal(err)
	}
	f.addProjectCase(t, "project_a", "github:o/r#1", ghtriage.PlanRepairWorkKind)
	f.addProjectCase(t, "project_a", "github:o/r#2", ghtriage.PlanReviewWorkKind)
	f.Close()

	dir := t.TempDir()
	marker, model := filepath.Join(dir, "model-ran"), filepath.Join(dir, "model")
	if err := os.WriteFile(model, []byte("#!/bin/sh\ncat > /dev/null\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// touched runs one stage scoped to project and counts what its JSON
	// result says it reached; a stage that reached its case may also fail
	// the command, which is the run error, not a test failure.
	touched := func(t *testing.T, run func(ctx context.Context, args []string) error, args []string, count func(out string) int) (int, error) {
		t.Helper()
		readStdout := captureStdout(t)
		err := run(ctx, args)
		return count(readStdout()), err
	}
	decode := func(t *testing.T, out string, v any) {
		t.Helper()
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), v); err != nil {
			t.Fatalf("stdout %q is not a stage result: %v", out, err)
		}
	}
	mission := []string{"--mission", string(f.mission)}
	withModel := slices.Concat(mission, []string{"--model-binary", model, "--model-timeout", "5s"})
	for name, stage := range map[string]struct {
		run   func(ctx context.Context, args []string) error
		args  []string
		count func(t *testing.T, out string) int
	}{
		"triage-driver": {runGHTriageDriver, mission, func(t *testing.T, out string) int {
			var r ghtriage.DriverResult
			decode(t, out, &r)
			return r.Accepted + r.Assessed + r.Blocked + r.Superseded + len(r.Failures)
		}},
		"triage-review": {runGHTriageReview, withModel, func(t *testing.T, out string) int {
			var r ghtriage.ReviewResult
			decode(t, out, &r)
			return r.Reviewed + r.Skipped + r.AlreadyReviewed + r.NoDecision + r.Unreconciled + r.LostRace + r.Failed
		}},
		"plan": {runGHPlan, withModel, func(t *testing.T, out string) int {
			var r ghtriage.PlannerResult
			decode(t, out, &r)
			return r.Planned + r.Deferred + len(r.Failures)
		}},
		"plan-review": {runGHPlanReview, withModel, func(t *testing.T, out string) int {
			var r ghtriage.PlanReviewResult
			decode(t, out, &r)
			return r.Reviewed + r.Held + r.Busy + len(r.Failures)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(marker)
			n, err := touched(t, stage.run, append(slices.Clone(stage.args), "--project-id=project_b"),
				func(out string) int { return stage.count(t, out) })
			if err != nil || n != 0 {
				t.Errorf("scoped to project_b it touched %d case(s), %v; want none", n, err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("scoped to project_b it ran the model on another Project's case")
			}
			n, _ = touched(t, stage.run, append(slices.Clone(stage.args), "--project-id=project_a"),
				func(out string) int { return stage.count(t, out) })
			if n == 0 {
				t.Errorf("scoped to project_a it touched nothing; want its case")
			}
		})
	}
}
