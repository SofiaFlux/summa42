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

func TestParsePlanOutputKeepsSubTasksForPlannerRefusal(t *testing.T) {
	// F49 review fix: the parser is structural only. A plan carrying
	// sub_tasks parses, and the single production refusal lives in the
	// planner (TestPlannerRefusesSubTasksFromModel), so the adapter never
	// spends repair prompts on a plan the planner would refuse anyway.
	raw := `{"summary":"Fix","steps":[{"objective":"Do it","done_when":"Done"}],"sub_tasks":[{"objective":"part","done_when":"done"}]}`
	got, err := ghtriage.ParsePlanOutput([]byte(raw))
	if err != nil {
		t.Fatalf("structurally valid plan with sub_tasks must parse (refusal lives in the planner): %v", err)
	}
	if len(got.SubTasks) != 1 || got.SubTasks[0].Objective != "part" {
		t.Fatalf("parsed plan lost its sub_tasks: %+v", got)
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
	// The refusal must land as a validation failure, not a transient
	// model-exit: a transient class would be retried and could be mistaken
	// for a flaky model instead of a policy refusal.
	c := f.casesByRev[fixtureRevision]
	_, raw, found, err := f.evidenceStore.FindBySubject(f.ctx, ghtriage.KindPlanFailure, string(c.CurrentWorkID)+"#1")
	if err != nil || !found {
		t.Fatalf("plan failure record not found: %v", err)
	}
	if !strings.Contains(string(raw), `"class":"validation"`) {
		t.Fatalf("expected validation failure class, got: %s", raw)
	}
	if !strings.Contains(string(raw), "sub_tasks") || !strings.Contains(string(raw), "F49") {
		t.Fatalf("failure record must name sub_tasks and F49, got: %s", raw)
	}
}
