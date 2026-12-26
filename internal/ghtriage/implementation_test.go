package ghtriage_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type implementationModel struct {
	calls            atomic.Int64
	onCall           func(ghtriage.ImplementationInput)
	entered, release chan struct{}
}

func (m *implementationModel) Implement(ctx context.Context, in ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
	m.calls.Add(1)
	if m.onCall != nil {
		m.onCall(in)
	}
	if m.entered != nil {
		close(m.entered)
		select {
		case <-m.release:
		case <-ctx.Done():
			return ghtriage.ImplementationOutput{}, ctx.Err()
		}
	}
	return ghtriage.ImplementationOutput{Summary: "Apply bounded change", Edits: []repoworkspace.Edit{{Path: "code.go", Content: "package test\n// implemented\n"}}}, nil
}

// fixedEditModel is implementationModel with a configurable edit path, so a
// test can have the model edit a path the plan names but the manifest does
// not allow.
type fixedEditModel struct {
	path string
}

func (m fixedEditModel) Implement(ctx context.Context, in ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
	return ghtriage.ImplementationOutput{Summary: "Apply bounded change", Edits: []repoworkspace.Edit{{Path: m.path, Content: "package test\n// implemented\n"}}}, nil
}

// sizedEditModel edits one path to exactly size bytes.
type sizedEditModel struct {
	path string
	size int
}

func (m sizedEditModel) Implement(ctx context.Context, in ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
	return ghtriage.ImplementationOutput{Summary: "Apply bounded change", Edits: []repoworkspace.Edit{{Path: m.path, Content: strings.Repeat("x", m.size)}}}, nil
}

// newImplementer wires the validator the way production does: validation
// commands run through the model launcher (a fake sudo here).
func newImplementer(t *testing.T, f *driverFixture, m ghtriage.ImplementationModel) *ghtriage.Implementer {
	t.Helper()
	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := modelruntest.LockModelHome(); err != nil {
		t.Fatal(err)
	}
	v, err := repoworkspace.NewValidator(modelruntest.ValidationUser, modelruntest.User, nil, 0, filepath.Join(t.TempDir(), "validation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return ghtriage.NewImplementer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, m).WithValidator(v)
}

func readyImplementation(t *testing.T, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID) {
	t.Helper()
	return readyImplementationWithPlanPaths(t, nil, commands...)
}

// readyImplementationWithPlanPaths is readyImplementation with an explicit
// plan contract: the stored plan's Source.AllowedPaths is planPaths (nil
// keeps the grounding fixture's contract), so a test whose agent writes
// files beyond that contract can give the plan a contract that covers them
// (F02: the unified owner scope is plan ∩ manifest).
func readyImplementationWithPlanPaths(t *testing.T, planPaths []string, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID) {
	t.Helper()
	f, plannerModel := readyPlannerFixture(t)
	cfg := groundingFixture(t)
	if planPaths != nil {
		cfg.AllowedPaths = planPaths
	}
	cfg.ValidationCommands = [][]string{{"test", "-f", "code.go"}}
	if len(commands) > 0 {
		cfg.ValidationCommands = commands
	}
	c := f.casesByRev[fixtureRevision]
	_, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`, `{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, plannerModel)
	if err := planner.SetGrounding(cfg); err != nil {
		t.Fatal(err)
	}
	out, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || out.Planned != 1 {
		t.Fatalf("plan %+v %v", out, err)
	}
	review := &planReviewModel{output: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "scope fits"}}
	reviewed, err := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, review).Tick(f.ctx, f.missionID)
	if err != nil || reviewed.Reviewed != 1 || len(reviewed.Failures) != 0 {
		t.Fatalf("review %+v %v", reviewed, err)
	}
	return f, cfg, c.ID
}
func TestImplementationProducesBoundCandidateWithoutAcceptingTask(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{}
	impl := newImplementer(t, f, m)
	got, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got.Record == nil || !got.Record.AllPassed || got.Record.BaseSHA != cfg.Source.Commit || got.Record.PlanEvidenceID == "" || got.Record.ReviewEvidenceID == "" || got.EvidenceID == "" {
		t.Fatalf("%+v", got)
	}
	task, err := f.execSvc.Task(f.ctx, got.Record.TaskID)
	if err != nil || task.State != domain.TaskAwaitingVerification {
		t.Fatalf("task %+v %v", task, err)
	}
	c, _ := f.cases.Get(f.ctx, id)
	if c.NextWork.Kind != ghtriage.ImplementationWorkKind {
		t.Fatal("advanced without code review")
	}
	replay, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || !replay.Reused || replay.EvidenceID != got.EvidenceID || m.calls.Load() != 1 {
		t.Fatalf("replay %+v %v calls=%d", replay, err, m.calls.Load())
	}
	data, _ := os.ReadFile(filepath.Join(cfg.Source.LocalPath, "code.go"))
	if string(data) != "package test\n" {
		t.Fatal("source changed")
	}
}

// TestImplementationRefusesEditInPlanButOutsideManifest (F02 review round):
// the JSON-stage candidate must use the same unified owner scope as replay
// (pathInOwnerScope). An edit to a path the plan names but the manifest does
// not allow is refused at collection, before any record is stored — it must
// not pass validation, get stored, and only fail later at replay as
// "record exceeds owner scope". Mode is unset, so the run takes the JSON
// path (tryPrepareAgentic declines) while i.agentic still carries the
// manifest scope.
func TestImplementationRefusesEditInPlanButOutsideManifest(t *testing.T) {
	f, cfg, id := readyImplementationWithPlanPaths(t, []string{"code.go", "other.go"})
	impl := newImplementer(t, f, fixedEditModel{path: "other.go"}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		AllowedPaths:   []string{"code.go"},
	})
	got, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "owner scope") {
		t.Fatalf("expected a scope refusal at collection, got result=%+v err=%v", got, err)
	}
	if got.Record != nil {
		t.Fatalf("refused candidate must not store a record, got %+v", got.Record)
	}
}

// TestImplementationJSONStageRefusesCandidateOverReviewMeasure
// (F26-O1): the JSON stage applies the one review-byte measure
// through Prepare, before validation. The manifest caps review
// bytes at 2048; the model replaces the 13-byte code.go with 3000
// bytes, 3013 review bytes, so Prepare refuses and stores no
// record. Mode is unset, so the run takes the JSON path while
// i.agentic carries the manifest limit.
func TestImplementationJSONStageRefusesCandidateOverReviewMeasure(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	impl := newImplementer(t, f, sizedEditModel{path: "code.go", size: 3000}).WithAgentic(ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		AllowedPaths:   []string{"code.go"},
		MaxDiffBytes:   2048,
	})
	got, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "review projection exceeds byte cap") {
		t.Fatalf("expected a review-measure refusal from Prepare, got result=%+v err=%v", got, err)
	}
	if got.Record != nil {
		t.Fatalf("refused candidate must not store a record, got %+v", got.Record)
	}
}
func TestImplementationChecksGrantAndSourceBeforeModel(t *testing.T) {
	for _, mode := range []string{"grant", "source", "review-binding"} {
		t.Run(mode, func(t *testing.T) {
			f, cfg, id := readyImplementation(t)
			m := &implementationModel{}
			source := cfg.Source.LocalPath
			switch mode {
			case "grant":
				f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json='{"Capabilities":["github.issue.read"],"Actions":["github.issue.read"]}' WHERE case_id=?`, id)
			case "source":
				source = t.TempDir()
			case "review-binding":
				f.store.DB().ExecContext(f.ctx, `UPDATE acceptance_records SET verifier_type='wrong' WHERE verifier_type='github.issue.plan.review.binding.v1'`)
			}
			_, err := newImplementer(t, f, m).Prepare(f.ctx, id, source, t.TempDir())
			if err == nil || m.calls.Load() != 0 {
				t.Fatalf("mode=%s err=%v calls=%d", mode, err, m.calls.Load())
			}
		})
	}
}
func TestImplementationDoesNotLetModelMutateOwnerContract(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{onCall: func(in ghtriage.ImplementationInput) {
		in.Plan.Source.AllowedPaths[0] = "escape"
		in.Plan.Source.ValidationCommands[0][0] = "missing-model-command"
	}}
	got, err := newImplementer(t, f, m).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || !got.Record.AllPassed || got.Record.Commands[0].Argv[0] != "test" {
		t.Fatalf("%+v %v", got, err)
	}
}
func TestImplementationClaimsBeforeConcurrentPaidCall(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{entered: make(chan struct{}), release: make(chan struct{})}
	impl := newImplementer(t, f, m)
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := impl.Prepare(ctx, id, cfg.Source.LocalPath, t.TempDir()); first <- err }()
	select {
	case <-m.entered:
	case <-ctx.Done():
		t.Fatal("model not entered")
	}
	second, err := impl.Prepare(ctx, id, cfg.Source.LocalPath, t.TempDir())
	close(m.release)
	if err != nil || !second.Busy || m.calls.Load() != 1 {
		t.Fatalf("%+v %v calls=%d", second, err, m.calls.Load())
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}
func TestImplementationExpiredLeaseCannotComplete(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{onCall: func(ghtriage.ImplementationInput) {
		f.clock.Advance(ghtriage.ImplementationLease(0, 1, 10*time.Minute) + time.Second)
	}}
	got, err := newImplementer(t, f, m).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || got.Record != nil {
		t.Fatalf("expired result %+v %v", got, err)
	}
}
func TestImplementationOutputStrictAndBounded(t *testing.T) {
	for _, raw := range []string{`{"summary":"x","edits":[],"command":"extra"}`, `{"summary":"x","edits":[]}`, `{"summary":"x","edits":[{"path":"code.go","content":"x","delete":false}]} {}`} {
		if _, err := ghtriage.ParseImplementationOutput([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	good := ghtriage.ImplementationOutput{Summary: "change", Edits: []repoworkspace.Edit{{Path: "code.go", Content: "x"}}}
	raw, _ := json.Marshal(good)
	if _, err := ghtriage.ParseImplementationOutput(raw); err != nil {
		t.Fatal(err)
	}
}

func TestImplementationNewRevisionDuringModelCannotComplete(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{onCall: func(ghtriage.ImplementationInput) { f.registerRevision(t, "2026-09-28T10:00:01Z") }}
	got, err := newImplementer(t, f, m).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || got.Record != nil {
		t.Fatalf("stale result %+v %v", got, err)
	}
}

func TestImplementationResumesStagedCompletionWithoutPaidReplay(t *testing.T) {
	script := filepath.Join(t.TempDir(), "validate.sh")
	counter := filepath.Join(t.TempDir(), "counter")
	f, cfg, id := readyImplementation(t, []string{script})
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf run >> '"+counter+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	m := &implementationModel{}
	_, err := f.store.DB().ExecContext(f.ctx, `CREATE TRIGGER interrupt_implementation_completion BEFORE INSERT ON attempt_completion_records BEGIN SELECT RAISE(ABORT,'injected completion interruption'); END`)
	if err != nil {
		t.Fatal(err)
	}
	impl := newImplementer(t, f, m)
	if _, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir()); err == nil {
		t.Fatal("interruption not observed")
	}
	if _, err := f.store.DB().ExecContext(f.ctx, `DROP TRIGGER interrupt_implementation_completion`); err != nil {
		t.Fatal(err)
	}
	got, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || !got.Reused || m.calls.Load() != 1 {
		t.Fatalf("completion replay %+v %v calls=%d", got, err, m.calls.Load())
	}
	data, err := os.ReadFile(counter)
	if err != nil || string(data) != "run" {
		t.Fatalf("validation replayed: %q %v", data, err)
	}
}

func TestImplementationDoesNotRerunExpiredStagedWork(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{}
	f.store.DB().ExecContext(f.ctx, `CREATE TRIGGER interrupt_implementation_completion BEFORE INSERT ON attempt_completion_records BEGIN SELECT RAISE(ABORT,'injected completion interruption'); END`)
	impl := newImplementer(t, f, m)
	_, _ = impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	f.store.DB().ExecContext(f.ctx, `DROP TRIGGER interrupt_implementation_completion`)
	f.clock.Advance(ghtriage.ImplementationLease(0, 1, 10*time.Minute) + time.Second)
	_, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || m.calls.Load() != 1 {
		t.Fatalf("expired staged run repeated: %v calls=%d", err, m.calls.Load())
	}
}
func TestImplementationValidationCannotModifySource(t *testing.T) {
	script := filepath.Join(t.TempDir(), "validation.sh")
	f, cfg, id := readyImplementation(t, []string{script})
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf changed > '"+filepath.Join(cfg.Source.LocalPath, "code.go")+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	got, err := newImplementer(t, f, &implementationModel{}).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || got.Record != nil {
		t.Fatalf("source mutation certified: %+v %v", got, err)
	}
}

func TestValidationFailureHoldsCase(t *testing.T) {
	f, cfg, id := readyImplementation(t, []string{"git", "diff", "--invalid-flag"})
	got, err := newImplementer(t, f, &implementationModel{}).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || got.Record == nil || got.Record.AllPassed {
		t.Fatalf("%+v %v", got, err)
	}
	assertAssessed(t, f, id, workflowcase.Blocked, "implementation-failed:validation")
}

func TestImplementationInputUsesTypedVerdict(t *testing.T) {
	for _, mode := range []string{"typed-reject", "legacy-prefix"} {
		t.Run(mode, func(t *testing.T) {
			f, cfg, id := readyImplementation(t)
			var requestJSON string
			if err := f.store.DB().QueryRowContext(f.ctx, `SELECT request_json FROM workflow_assessments WHERE request_json LIKE '%"PlanReviewVerdict":"ACCEPT"%'`).Scan(&requestJSON); err != nil {
				t.Fatalf("accepted review request must carry the typed verdict: %v", err)
			}
			replacement := `"PlanReviewVerdict":"REJECT"`
			if mode == "legacy-prefix" {
				replacement = `"PlanReviewVerdict":""`
			}
			rewritten := strings.Replace(requestJSON, `"PlanReviewVerdict":"ACCEPT"`, replacement, 1)
			if mode == "legacy-prefix" {
				rewritten = strings.Replace(rewritten, `,"PlanReviewVerdict":""`, "", 1)
			}
			if _, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_assessments SET request_json=? WHERE request_json=?`, rewritten, requestJSON); err != nil {
				t.Fatal(err)
			}
			m := &implementationModel{}
			_, err := newImplementer(t, f, m).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
			if mode == "typed-reject" && (err == nil || m.calls.Load() != 0) {
				t.Fatalf("typed REJECT with ACCEPT reason prefix authorized implementation: err=%v calls=%d", err, m.calls.Load())
			}
			if mode == "legacy-prefix" && err != nil {
				t.Fatalf("legacy row with reason prefix only was refused: %v", err)
			}
		})
	}
}

func TestImplementationLeaseCoversASlowModelCall(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{onCall: func(ghtriage.ImplementationInput) { f.clock.Advance(20 * time.Minute) }}
	got, err := newImplementer(t, f, m).WithModelTimeout(30*time.Minute).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || got.Record == nil {
		t.Fatalf("slow but healthy implementation lost its attempt: %+v %v", got, err)
	}
}

// Without a model-user validator the model's code must not run at all, and the
// model is not even called.
func TestImplementationRefusesToRunWithoutAModelUserValidator(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	m := &implementationModel{}
	_, err := ghtriage.NewImplementer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, m).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err == nil || m.calls.Load() != 0 {
		t.Fatalf("err=%v modelCalls=%d", err, m.calls.Load())
	}
}

func TestImplementationValidationGoesThroughTheValidationUserLauncher(t *testing.T) {
	f, cfg, id := readyImplementation(t)
	_, sudoLog, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := modelruntest.LockModelHome(); err != nil {
		t.Fatal(err)
	}
	v, err := repoworkspace.NewValidator(modelruntest.ValidationUser, modelruntest.User, nil, 0, filepath.Join(t.TempDir(), "validation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := ghtriage.NewImplementer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, &implementationModel{}).WithValidator(v).
		Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || got.Record == nil || !got.Record.AllPassed {
		t.Fatalf("%+v %v", got, err)
	}
	logged, _ := os.ReadFile(sudoLog)
	if !strings.Contains(string(logged), "-u "+modelruntest.ValidationUser+" -- /bin/sh -c") {
		t.Fatalf("validation ran without the validation-user launcher: %q", logged)
	}
}

type repairModel struct {
	implement func(context.Context, ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error)
}

func (r *repairModel) Implement(ctx context.Context, in ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
	return r.implement(ctx, in)
}

func TestImplementationRepairLoopRecoversFromInitialFailure(t *testing.T) {
	f, cfg, id := readyImplementation(t, []string{"grep", "-q", "working", "code.go"})
	var turnsSeen []int
	var errorStrings []string
	turnCount := 0
	model := &repairModel{
		implement: func(ctx context.Context, in ghtriage.ImplementationInput) (ghtriage.ImplementationOutput, error) {
			turnsSeen = append(turnsSeen, in.Turn)
			errorStrings = append(errorStrings, in.ValidationErrors)
			turnCount++
			if turnCount == 1 {
				// Turn 0: does not contain "working" -> validation grep fails
				return ghtriage.ImplementationOutput{
					Summary: "First attempt broken",
					Edits:   []repoworkspace.Edit{{Path: "code.go", Content: "package test\n// broken\n"}},
				}, nil
			}
			// Turn 1: fixes it by writing "working" -> validation passes
			return ghtriage.ImplementationOutput{
				Summary: "Fixed attempt",
				Edits:   []repoworkspace.Edit{{Path: "code.go", Content: "package test\n// working\n"}},
			}, nil
		},
	}
	got, err := newImplementer(t, f, model).Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || got.Record == nil || !got.Record.AllPassed {
		t.Fatalf("expected repair loop to recover and pass: got=%+v err=%v", got, err)
	}
	if turnCount != 2 {
		t.Fatalf("expected 2 turns (turn 0 + turn 1), got %d", turnCount)
	}
	if len(turnsSeen) != 2 || turnsSeen[0] != 0 || turnsSeen[1] != 1 {
		t.Fatalf("turns seen mismatch: %v", turnsSeen)
	}
	if !strings.Contains(errorStrings[1], "grep -q working code.go") {
		t.Fatalf("repair turn 1 did not receive the validation failure output: %q", errorStrings[1])
	}
}
