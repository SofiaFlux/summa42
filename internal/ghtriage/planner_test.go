package ghtriage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type plannerModel struct {
	calls  int
	input  ghtriage.PlanInput
	output ghtriage.PlanOutput
	err    error
	onCall func()
}

func (m *plannerModel) Plan(_ context.Context, input ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	m.calls++
	m.input = input
	if m.onCall != nil {
		m.onCall()
	}
	return m.output, m.err
}

func validPlannerOutput() ghtriage.PlanOutput {
	return ghtriage.PlanOutput{Summary: "Fix the save crash", Steps: []ghtriage.PlanStep{
		{Objective: "Reproduce the crash", DoneWhen: "A regression test fails before the fix"},
		{Objective: "Fix save", DoneWhen: "The regression test passes after the fix"},
	}}
}

func readyPlannerFixture(t *testing.T) (*driverFixture, *plannerModel) {
	t.Helper()
	f := newDriverFixture(t)
	f.completeTaskWithDecision(t, fixtureRevision, readyToPlanDecision(42, fixtureRevision))
	result, err := f.driver.Tick(f.ctx, f.missionID)
	if err != nil || len(result.Failures) != 0 {
		t.Fatalf("triage tick: result=%+v err=%v", result, err)
	}
	return f, &plannerModel{output: validPlannerOutput()}
}

func TestPlannerStoresPlanAndAdvancesReadyCaseOnce(t *testing.T) {
	f, model := readyPlannerFixture(t)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	before := f.casesByRev[fixtureRevision]
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || len(result.Failures) != 0 || result.Planned != 1 {
		t.Fatalf("planner tick: result=%+v err=%v", result, err)
	}
	if model.calls != 1 || model.input.Question != ghtriage.PlanQuestion || model.input.Snapshot.Title != "Crash on save" {
		t.Fatalf("model calls=%d input=%+v", model.calls, model.input)
	}
	current, err := f.cases.Get(f.ctx, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != workflowcase.Active || current.CurrentWorkID == before.CurrentWorkID ||
		current.NextWork.Kind != ghtriage.PlanReviewWorkKind || current.CompletedSteps != 1 {
		t.Fatalf("case after planning = %+v", current)
	}
	if _, found, err := f.execSvc.FindByIdempotencyKey(f.ctx, string(current.CurrentWorkID)); err != nil || found {
		t.Fatalf("review Work was prematurely materialized: found=%v err=%v", found, err)
	}
	records, err := f.cases.ListAssessments(f.ctx, before.ID)
	if err != nil || len(records) != 1 {
		t.Fatalf("assessments=%+v err=%v", records, err)
	}
	var request workflowcase.AssessmentRequest
	if err := json.Unmarshal([]byte(records[0].RequestJSON), &request); err != nil {
		t.Fatal(err)
	}
	if request.Assessment.Reason != ghtriage.PlanningAssessmentReason || !request.RequireLatestRevision || len(request.Assessment.EvidenceIDs) != 1 {
		t.Fatalf("planning assessment = %+v", request)
	}
	object, raw, err := f.evidenceStore.Get(f.ctx, domain.ID(request.Assessment.EvidenceIDs[0]))
	if err != nil || object.Kind != ghtriage.KindPlan {
		t.Fatalf("plan evidence = %+v, %v", object, err)
	}
	var plan ghtriage.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.CaseID != before.ID || plan.Revision != before.RevisionID || plan.Summary != model.output.Summary {
		t.Fatalf("stored plan = %+v", plan)
	}
	second, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || second.Planned != 0 || model.calls != 1 {
		t.Fatalf("repeat tick=%+v err=%v calls=%d", second, err, model.calls)
	}
}

func TestPlannerRejectsRevisionRegisteredDuringModelCall(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.onCall = func() { f.registerRevision(t, "2026-09-28T10:00:00.5Z") }
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 {
		t.Fatalf("race result = %+v", result)
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("stale case assessments = %d", n)
	}
}

func TestPlannerModelFailureLeavesReadyCaseUntouched(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.err = errors.New("model unavailable")
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 {
		t.Fatalf("model failure result = %+v", result)
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("failed plan assessments = %d", n)
	}
}

func TestPlannerStopsAtTickBudget(t *testing.T) {
	f, model := readyPlannerFixture(t)
	for i := 1; i < 5; i++ {
		rev := time.Date(2026, 9, 28, 10, i, 0, 0, time.UTC).Format(time.RFC3339)
		f.registerIssueRevision(t, fmt.Sprintf("o/r#%d", 42+i), rev)
		f.completeTaskWithDecision(t, rev, readyToPlanDecision(int64(42+i), rev))
	}
	if result, err := f.driver.Tick(f.ctx, f.missionID); err != nil || len(result.Failures) != 0 {
		t.Fatalf("triage tick: %+v, %v", result, err)
	}
	const timeout = 40 * time.Millisecond
	model.err = errors.New("slow failure")
	model.onCall = func() { time.Sleep(timeout) }
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	planner.SetConfig(ghtriage.PlannerConfig{TickBudget: 3 * timeout, ModelTimeout: timeout})
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if model.calls < 1 || model.calls > 2 {
		t.Fatalf("model calls = %d, want 1..2 (budget/timeout)", model.calls)
	}
	if result.Deferred != 5-model.calls {
		t.Fatalf("deferred = %d with %d calls, want %d", result.Deferred, model.calls, 5-model.calls)
	}
}

// A budget clamped to exactly one case's reserve must still plan the first
// case, or every tick defers every case forever.
func TestPlannerAlwaysStartsTheFirstCaseWhateverTheBudget(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.err = errors.New("slow failure")
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	planner.SetConfig(ghtriage.PlannerConfig{TickBudget: time.Nanosecond, ModelTimeout: 40 * time.Millisecond})
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || model.calls != 1 || result.Deferred != 0 {
		t.Fatalf("calls=%d deferred=%d err=%v", model.calls, result.Deferred, err)
	}
}

func TestPlannerHoldsCaseAfterMaxFailures(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.err = errors.New("model exited")
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	for i := 0; i < 3; i++ {
		if result, err := planner.Tick(f.ctx, f.missionID); err != nil || len(result.Failures) != 1 {
			t.Fatalf("tick %d: %+v %v", i, result, err)
		}
	}
	if state := f.caseState(t, fixtureRevision); state != string(workflowcase.Blocked) {
		t.Fatalf("case state = %s, want BLOCKED", state)
	}
	if reason := f.latestAssessmentReason(t, fixtureRevision); !strings.HasPrefix(reason, "planning-failed:") {
		t.Fatalf("hold reason = %q", reason)
	}
	if _, err := planner.Tick(f.ctx, f.missionID); err != nil || model.calls != 3 {
		t.Fatalf("held case was planned again: calls=%d err=%v", model.calls, err)
	}
}

func TestPlannerHoldsAtCapWithoutModelCall(t *testing.T) {
	f, model := readyPlannerFixture(t)
	c := f.casesByRev[fixtureRevision]
	for i := 1; i <= 3; i++ {
		raw := `{"case_id":"` + string(c.ID) + `","work_id":"` + string(c.CurrentWorkID) + `","class":"timeout","error":"x"}`
		if _, err := f.evidenceStore.Put(f.ctx, strings.NewReader(raw), evidence.Metadata{
			MediaType: "application/json", Kind: ghtriage.KindPlanFailure, Subject: fmt.Sprintf("%s#%d", c.CurrentWorkID, i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if _, err := planner.Tick(f.ctx, f.missionID); err != nil {
		t.Fatal(err)
	}
	if model.calls != 0 || f.caseState(t, fixtureRevision) != string(workflowcase.Blocked) ||
		f.latestAssessmentReason(t, fixtureRevision) != "planning-failed:timeout" {
		t.Fatalf("calls=%d state=%s reason=%s", model.calls, f.caseState(t, fixtureRevision), f.latestAssessmentReason(t, fixtureRevision))
	}
}

// TestSubTaskPathOutsidePlanScopeRejectedAtPlanning (F02): a model-produced
// plan whose sub-task names a path outside the grounded contract is a
// validation failure at planning time — the plan is not stored. It is no
// longer the F49 sub_tasks refusal: the failure names the out-of-scope path,
// not sub_tasks themselves.
func TestSubTaskPathOutsidePlanScopeRejectedAtPlanning(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.output = ghtriage.PlanOutput{
		Summary: "Split the work",
		Steps:   []ghtriage.PlanStep{{Objective: "Do the work", DoneWhen: "Tests pass"}},
		SubTasks: []ghtriage.PlanSubTask{
			{Objective: "Write the helper", DoneWhen: "helper.go exists", AllowedPaths: []string{"internal/secret/helper.go"}},
		},
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	// The check needs the pinned contract: without grounding the planner
	// stores an ungrounded plan and the downstream OwnerScope fails closed.
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 {
		t.Fatalf("out-of-scope sub_task plan must fail validation once: %+v", result)
	}
	if !strings.Contains(result.Failures[0], "outside the plan scope") || strings.Contains(result.Failures[0], "sub_tasks") {
		t.Fatalf("failure must name the out-of-scope path, not refuse sub_tasks: %q", result.Failures[0])
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("rejected plan stored %d assessments", n)
	}
}

// manifestResolverForTest returns a ManifestResolver that records the
// repository it was asked for and always answers manifest (nil means no
// verified agentic manifest binds the repository).
func manifestResolverForTest(manifest *ghtriage.AgenticConfig, gotRepo *string) ghtriage.ManifestResolver {
	return func(_ context.Context, repository string) (*ghtriage.AgenticConfig, error) {
		if gotRepo != nil {
			*gotRepo = repository
		}
		return manifest, nil
	}
}

// TestPlannerRejectsSubTaskOutsideManifestScope (F51): a sub-task inside the
// plan contract (groundingFixture allows code.go and code_test.go) but
// outside the verified manifest scope (only code.go) is rejected at
// planning, before the plan is stored and before any review model call or
// Attempt. Before F51 this plan passed planning and plan review and failed
// only at the fan-out pre-check.
func TestPlannerRejectsSubTaskOutsideManifestScope(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.output = ghtriage.PlanOutput{
		Summary: "Split the work",
		Steps:   []ghtriage.PlanStep{{Objective: "Do the work", DoneWhen: "Tests pass"}},
		SubTasks: []ghtriage.PlanSubTask{
			{Objective: "Write the tests", DoneWhen: "code_test.go exists", AllowedPaths: []string{"code_test.go"}},
		},
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	var gotRepo string
	planner.WithManifestResolver(manifestResolverForTest(&ghtriage.AgenticConfig{
		Mode: "required", AllowedPaths: []string{"code.go"},
	}, &gotRepo))
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 {
		t.Fatalf("out-of-manifest sub_task plan must fail at planning once: %+v", result)
	}
	if !strings.Contains(result.Failures[0], "code_test.go") || !strings.Contains(result.Failures[0], "outside the manifest scope") {
		t.Fatalf("failure must name the out-of-manifest path: %q", result.Failures[0])
	}
	if gotRepo != "o/r" {
		t.Fatalf("manifest resolver asked for repository %q, want o/r", gotRepo)
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("rejected plan stored %d assessments; review must never see it", n)
	}
}

// TestPlannerManifestResolverErrorFailsClosed (F51): a manifest that was
// expected but cannot be verified is an internal-class failure, never a
// silently skipped check and never counted against the case.
func TestPlannerManifestResolverErrorFailsClosed(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.output.SubTasks = []ghtriage.PlanSubTask{
		{Objective: "Write the tests", DoneWhen: "code_test.go exists", AllowedPaths: []string{"code_test.go"}},
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(func(context.Context, string) (*ghtriage.AgenticConfig, error) {
		return nil, errors.New("manifest digest mismatch")
	})
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 || !strings.Contains(result.Failures[0], "manifest digest mismatch") {
		t.Fatalf("unverifiable manifest must fail planning closed: %+v", result)
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("plan stored despite unverifiable manifest: %d assessments", n)
	}
}
