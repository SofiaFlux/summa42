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

func TestParsePlanOutputKeepsSubTasksForPlannerScopeCheck(t *testing.T) {
	// The parser is structural only. A plan carrying sub_tasks parses, and
	// the planner scope-checks it (TestPlannerRefusesSubTaskOutsidePlanScope),
	// so the adapter never spends repair prompts on a plan the planner would
	// refuse anyway.
	raw := `{"summary":"Fix","steps":[{"objective":"Do it","done_when":"Done"}],"sub_tasks":[{"objective":"part","done_when":"done"}]}`
	got, err := ghtriage.ParsePlanOutput([]byte(raw))
	if err != nil {
		t.Fatalf("structurally valid plan with sub_tasks must parse (refusal lives in the planner): %v", err)
	}
	if len(got.SubTasks) != 1 || got.SubTasks[0].Objective != "part" {
		t.Fatalf("parsed plan lost its sub_tasks: %+v", got)
	}
}

func TestPlannerRefusesSubTaskOutsidePlanScope(t *testing.T) {
	// F02 replaced the F49 blanket refusal of model-returned sub_tasks
	// plans: the planner now scope-checks them. A sub-task prefix outside
	// the pinned contract fails validation as a plan failure.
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
		t.Fatalf("a model-returned sub_task outside the plan scope must be refused as a plan failure: result=%+v", result)
	}
	if !strings.Contains(result.Failures[0], "outside the plan scope") || strings.Contains(result.Failures[0], "sub_tasks") {
		t.Fatalf("refusal must name the out-of-scope path, not refuse sub_tasks: %q", result.Failures[0])
	}
}
