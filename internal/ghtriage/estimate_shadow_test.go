package ghtriage_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
)

// The shadow tests use the evidence kind as a literal and read
// PlannerResult.EstimateFailures by reflection, so they compile and fail
// on assertions against a tree without the estimator (F58a Part 1).
const estimateKindLiteral = "github.issue.plan.estimate"

type estimateRecordForTest struct {
	Schema  string `json:"schema"`
	Mode    string `json:"mode"`
	CaseID  string `json:"case_id"`
	WorkID  string `json:"work_id"`
	Verdict string `json:"verdict"`
	Error   string `json:"error"`
	Signals struct {
		ScopeFiles int  `json:"scope_files"`
		Greenfield bool `json:"greenfield"`
	} `json:"signals"`
	Reasons []struct {
		Signal string `json:"signal"`
	} `json:"reasons"`
}

func estimateRecords(t *testing.T, f *driverFixture) []estimateRecordForTest {
	t.Helper()
	rows, err := f.store.DB().QueryContext(f.ctx,
		`SELECT evidence_id FROM evidence_objects WHERE kind = ? ORDER BY created_at, evidence_id`, estimateKindLiteral)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []domain.ID
	for rows.Next() {
		var id domain.ID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := []estimateRecordForTest{}
	for _, id := range ids {
		_, raw, err := f.evidenceStore.Get(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var rec estimateRecordForTest
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("decode estimate record: %v (%s)", err, raw)
		}
		out = append(out, rec)
	}
	return out
}

func estimateFailuresOf(t *testing.T, result ghtriage.PlannerResult) []string {
	t.Helper()
	field := reflect.ValueOf(result).FieldByName("EstimateFailures")
	if !field.IsValid() {
		t.Fatalf("PlannerResult has no EstimateFailures field: %+v", result)
	}
	out, _ := field.Interface().([]string)
	return out
}

// readyEstimateFixture is readyPlannerFixture with a caller-written issue
// body, so the issue can name tracked paths.
func readyEstimateFixture(t *testing.T, body string) (*driverFixture, *plannerModel) {
	t.Helper()
	f := newDriverFixture(t)
	f.registerSnapshotRevision(t, fixtureIssue, fixtureRevision, ghtriage.Snapshot{
		Repo: "o/r", Issue: 42, Title: "Crash on save", Body: body,
		Author: "maintainer", Labels: []string{"bug"}, Triage: "bug",
	})
	f.completeTaskWithDecision(t, fixtureRevision, readyToPlanDecision(42, fixtureRevision))
	result, err := f.driver.Tick(f.ctx, f.missionID)
	if err != nil || len(result.Failures) != 0 {
		t.Fatalf("triage tick: result=%+v err=%v", result, err)
	}
	return f, &plannerModel{output: validPlannerOutput()}
}

// groundingWithOtherFile extends groundingFixture's repository with a
// second tracked file outside the allowed contract.
func groundingWithOtherFile(t *testing.T) ghtriage.GroundingConfig {
	t.Helper()
	cfg := groundingFixture(t)
	dir := cfg.Source.LocalPath
	if err := os.WriteFile(filepath.Join(dir, "other.go"), []byte("package test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, raw, err)
		}
		return strings.TrimSpace(string(raw))
	}
	run("add", "other.go")
	run("commit", "-qm", "other")
	cfg.Source.Commit = run("rev-parse", "HEAD")
	return cfg
}

type estimateCheckingModel struct {
	plan        func(context.Context, ghtriage.PlanInput) (ghtriage.PlanOutput, error)
	selectFiles func(context.Context, ghtriage.FileSelectionInput) (ghtriage.FileSelection, error)
}

func (m *estimateCheckingModel) Plan(ctx context.Context, input ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	return m.plan(ctx, input)
}

func (m *estimateCheckingModel) SelectFiles(ctx context.Context, input ghtriage.FileSelectionInput) (ghtriage.FileSelection, error) {
	return m.selectFiles(ctx, input)
}

// TestEstimatorRunsBeforeAnyModelCall (F58a Part 1): in read mode and in
// prefix mode the estimate evidence exists before the fake model's first
// call, selectFiles included.
func TestEstimatorRunsBeforeAnyModelCall(t *testing.T) {
	t.Run("read mode", func(t *testing.T) {
		f, _ := readyPlannerFixture(t)
		cfg, _, _ := readLoopFixture(t)
		inner := &multiTurnModel{turns: []ghtriage.PlanOutput{{
			Summary: "Immediate final plan", Steps: []ghtriage.PlanStep{{Objective: "Do", DoneWhen: "Done"}},
			AllowedPaths: []string{"pkg/foo.go"},
		}}}
		seenAtFirstCall := -1
		model := &estimateCheckingModel{plan: func(ctx context.Context, input ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
			if seenAtFirstCall < 0 {
				seenAtFirstCall = len(estimateRecords(t, f))
			}
			return inner.Plan(ctx, input)
		}}
		planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
		if err := planner.SetGrounding(cfg); err != nil {
			t.Fatal(err)
		}
		result, err := planner.Tick(f.ctx, f.missionID)
		if err != nil || result.Planned != 1 {
			t.Fatalf("tick: %+v %v", result, err)
		}
		if seenAtFirstCall != 1 {
			t.Fatalf("estimate records at first model call = %d, want 1", seenAtFirstCall)
		}
	})
	t.Run("prefix mode", func(t *testing.T) {
		f, inner, planner := prefixPlanner(t, ghtriage.FileSelection{
			ContextFiles: []string{"internal/purpose/research.go"},
			AllowedPaths: []string{"internal/purpose/research.go"},
		})
		seenAtSelect := -1
		model := &estimateCheckingModel{
			plan: inner.Plan,
			selectFiles: func(ctx context.Context, input ghtriage.FileSelectionInput) (ghtriage.FileSelection, error) {
				seenAtSelect = len(estimateRecords(t, f))
				return inner.SelectFiles(ctx, input)
			},
		}
		// prefixPlanner froze its grounding into its own planner, which
		// cannot be re-pointed at model; drive a fresh planner over a
		// fresh prefix fixture on the same case instead.
		_ = planner
		planner2 := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
		if err := planner2.SetGrounding(prefixFixture(t)); err != nil {
			t.Fatal(err)
		}
		result, err := planner2.Tick(f.ctx, f.missionID)
		if err != nil || result.Planned != 1 {
			t.Fatalf("tick: %+v %v", result, err)
		}
		if seenAtSelect != 1 {
			t.Fatalf("estimate records at selectFiles = %d, want 1", seenAtSelect)
		}
	})
}

// TestShadowEstimateCausesNoEffect (F58a Part 1): a large verdict in
// shadow changes nothing; the case reaches plan review with the plan the
// model wrote.
func TestShadowEstimateCausesNoEffect(t *testing.T) {
	f, model := readyEstimateFixture(t, "the crash is in other.go, please fix it")
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingWithOtherFile(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(manifestResolverForTest(&ghtriage.AgenticConfig{
		Mode: "required", AllowedPaths: []string{"code.go"},
	}, nil))
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Verdict != "large" || records[0].Mode != "shadow" {
		t.Fatalf("estimate records = %+v, want one large shadow record", records)
	}
	found := false
	for _, reason := range records[0].Reasons {
		found = found || reason.Signal == "named_outside_scope"
	}
	if !found {
		t.Fatalf("reasons = %+v, want named_outside_scope", records[0].Reasons)
	}
	p, _ := storedPlan(t, f)
	if p.Summary != model.output.Summary {
		t.Fatalf("stored plan summary = %q, want the model's %q", p.Summary, model.output.Summary)
	}
	current, err := f.cases.Get(f.ctx, f.casesByRev[fixtureRevision].ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.NextWork.Kind != ghtriage.PlanReviewWorkKind {
		t.Fatalf("case next work = %q, want plan review %q", current.NextWork.Kind, ghtriage.PlanReviewWorkKind)
	}
}

// TestShadowEstimateErrorRecordedAsUnknown (F58a Part 1): an estimator
// error (here the manifest cannot be resolved) is recorded as unknown
// with the error, and planning continues.
func TestShadowEstimateErrorRecordedAsUnknown(t *testing.T) {
	f, model := readyPlannerFixture(t)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(func(context.Context, string) (*ghtriage.AgenticConfig, error) {
		return nil, errors.New("manifest digest mismatch")
	})
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Verdict != "unknown" || !strings.Contains(records[0].Error, "manifest digest mismatch") {
		t.Fatalf("estimate records = %+v, want one unknown record naming the error", records)
	}
}

// TestEstimateStoreFailureReportedNotSilent (F58a Part 1): when the
// record cannot be stored (the work ID's subject already points at a
// different record), EstimateFailures names the case and planning
// continues.
func TestEstimateStoreFailureReportedNotSilent(t *testing.T) {
	f, model := readyPlannerFixture(t)
	c, err := f.cases.Get(f.ctx, f.casesByRev[fixtureRevision].ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.evidenceStore.Put(f.ctx, strings.NewReader(`{"schema":"large_work.estimate.v1","verdict":"small"}`),
		evidence.Metadata{MediaType: "application/json", Kind: estimateKindLiteral, Subject: string(c.CurrentWorkID)}); err != nil {
		t.Fatal(err)
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v", result, err)
	}
	failures := estimateFailuresOf(t, result)
	if len(failures) != 1 || !strings.Contains(failures[0], string(c.ID)) {
		t.Fatalf("EstimateFailures = %v, want one entry naming case %s", failures, c.ID)
	}
}

// TestEstimatorGreenfieldScaffoldOnly (F58a Part 1): a scaffold-only
// greenfield repository gets a verdict, not unknown.
func TestEstimatorGreenfieldScaffoldOnly(t *testing.T) {
	dir, commit := greenfieldRepo(t, func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# scaffold\n"))
		writeRepoFile(t, dir, "code.go", []byte("package scaffold\n"))
	})
	f, _ := readyPlannerFixture(t)
	model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model).
		WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: true}))
	if err := planner.SetGrounding(greenfieldGrounding(dir, commit)); err != nil {
		t.Fatal(err)
	}
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Verdict != "small" || !records[0].Signals.Greenfield || records[0].Signals.ScopeFiles != 2 {
		t.Fatalf("estimate records = %+v, want one small greenfield record over 2 scope files", records)
	}
}
