package ghtriage_test

import (
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/ghtriage"
)

func TestParsePlanOutputRequiresAConcreteBoundedPlan(t *testing.T) {
	valid := `{"summary":"Fix the save crash","steps":[{"objective":"Reproduce the crash","done_when":"A test fails on the reported input"},{"objective":"Fix save","done_when":"The regression test passes"}]}`
	got, err := ghtriage.ParsePlanOutput([]byte(valid))
	if err != nil || got.Summary != "Fix the save crash" || len(got.Steps) != 2 {
		t.Fatalf("valid plan = %+v, %v", got, err)
	}
	for _, raw := range []string{
		`{"steps":[{"objective":"Fix","done_when":"Test passes"}]}`,
		`{"summary":"Fix","steps":[]}`,
		`{"summary":"Fix","steps":[{"objective":"","done_when":"Test passes"}]}`,
		`{"summary":"Fix","steps":[{"objective":"Fix","done_when":""}]}`,
		`{"summary":"Fix","steps":[{"objective":"Fix","done_when":"Test passes","command":"rm -rf /"}]}`,
		valid + valid,
	} {
		if _, err := ghtriage.ParsePlanOutput([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid plan %q", raw)
		}
	}
	tooMany := `{"summary":"Fix","steps":[` + strings.Repeat(`{"objective":"Step","done_when":"Done"},`, 8) + `{"objective":"Step","done_when":"Done"}]}`
	if _, err := ghtriage.ParsePlanOutput([]byte(tooMany)); err == nil {
		t.Fatal("accepted a plan with nine steps")
	}
}

func TestPlanWithSubTasksRefusedInProduction(t *testing.T) {
	raw := `{"summary":"Fix","steps":[{"objective":"Do it","done_when":"Done"}],"sub_tasks":[{"objective":"part","done_when":"done"}]}`
	_, err := ghtriage.ParsePlanOutput([]byte(raw))
	if err == nil {
		t.Fatal("expected plan with sub_tasks to be refused (F49/F00(b))")
	}
	if !strings.Contains(err.Error(), "sub_tasks") {
		t.Fatalf("error should name sub_tasks, got: %v", err)
	}
	if !strings.Contains(err.Error(), "F49") {
		t.Fatalf("error should name the card (F49), got: %v", err)
	}
}

func TestPlannerRefusesSubTasksFromModel(t *testing.T) {
	f, model := readyPlannerFixture(t)
	model.output = ghtriage.PlanOutput{
		Summary: "Fix the save crash",
		Steps:   []ghtriage.PlanStep{{Objective: "Fix save", DoneWhen: "The regression test passes"}},
		SubTasks: []ghtriage.PlanSubTask{{
			Objective:       "Implement the fix",
			DoneWhen:        "The fix is committed",
			AllowedPrefixes: []string{"internal/"},
		}},
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Planned != 0 || len(result.Failures) != 1 {
		t.Fatalf("a model-returned sub_tasks plan must be refused as a plan failure: result=%+v", result)
	}
	if !strings.Contains(result.Failures[0], "sub_tasks") || !strings.Contains(result.Failures[0], "F49") {
		t.Fatalf("refusal must name sub_tasks and F49, got: %v", result.Failures[0])
	}
	if model.calls != 1 {
		t.Fatalf("model calls = %d, want 1", model.calls)
	}
	if n := f.assessmentCount(t, fixtureRevision); n != 0 {
		t.Fatalf("refused plan must not advance the case: assessments=%d", n)
	}
}
