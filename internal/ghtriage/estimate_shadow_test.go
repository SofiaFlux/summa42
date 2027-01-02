package ghtriage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// The shadow tests use the evidence kind as a literal and read
// PlannerResult.EstimateFailures by reflection, so they compile and fail
// on assertions against a tree without the estimator (F58a Part 1).
const estimateKindLiteral = "github.issue.plan.estimate"

type estimateRecordForTest struct {
	Schema           string `json:"schema"`
	EstimatorVersion string `json:"estimator_version"`
	Mode             string `json:"mode"`
	CaseID           string `json:"case_id"`
	WorkID           string `json:"work_id"`
	Verdict          string `json:"verdict"`
	Commit           string `json:"commit"`
	FailedSignal     string `json:"failed_signal"`
	Error            string `json:"error"`
	Signals          struct {
		ScopeFiles   int    `json:"scope_files"`
		Greenfield   bool   `json:"greenfield"`
		RegistryMode string `json:"registry_mode"`
		ModulesError string `json:"modules_error"`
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
// record cannot be stored (every numbered subject for the work ID
// already points at a different record, so the bounded record set is
// full), EstimateFailures names the case and planning continues.
func TestEstimateStoreFailureReportedNotSilent(t *testing.T) {
	f, model := readyPlannerFixture(t)
	c, err := f.cases.Get(f.ctx, f.casesByRev[fixtureRevision].ID)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 16; n++ {
		subject := string(c.CurrentWorkID)
		if n > 1 {
			subject = fmt.Sprintf("%s#%d", c.CurrentWorkID, n)
		}
		body := fmt.Sprintf(`{"schema":"large_work.estimate.v1","verdict":"small","n":%d}`, n)
		if _, err := f.evidenceStore.Put(f.ctx, strings.NewReader(body),
			evidence.Metadata{MediaType: "application/json", Kind: estimateKindLiteral, Subject: subject}); err != nil {
			t.Fatal(err)
		}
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

// estimateRecordBySubject reads one estimate record through its subject
// link: the work ID for the first record, "<workID>#<n>" for later
// different records (F58a review B2, mirroring KindPlanFailure).
func estimateRecordBySubject(t *testing.T, f *driverFixture, subject string) (estimateRecordForTest, bool) {
	t.Helper()
	_, raw, found, err := f.evidenceStore.FindBySubject(f.ctx, estimateKindLiteral, subject)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return estimateRecordForTest{}, false
	}
	var rec estimateRecordForTest
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode estimate record %s: %v (%s)", subject, err, raw)
	}
	return rec, true
}

// TestEstimateRetryAfterUnknownStoresLatest (F58a review B2): a retry
// after a transient manifest error stores the new verdict under a
// numbered subject instead of leaving the stale unknown as the only
// record; the numbered record is the latest.
func TestEstimateRetryAfterUnknownStoresLatest(t *testing.T) {
	f, model := readyPlannerFixture(t)
	c, err := f.cases.Get(f.ctx, f.casesByRev[fixtureRevision].ID)
	if err != nil {
		t.Fatal(err)
	}
	workID := string(c.CurrentWorkID)
	resolverCalls := 0
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(func(context.Context, string) (*ghtriage.AgenticConfig, error) {
		resolverCalls++
		if resolverCalls == 1 {
			return nil, errors.New("manifest digest mismatch")
		}
		return nil, nil
	})
	model.err = errors.New("model unavailable")
	first, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || first.Planned != 0 || len(first.Failures) != 1 {
		t.Fatalf("first tick: %+v %v", first, err)
	}
	if rec, found := estimateRecordBySubject(t, f, workID); !found || rec.Verdict != "unknown" {
		t.Fatalf("first record = %+v found=%v, want unknown under the work ID", rec, found)
	}
	model.err = nil
	second, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || second.Planned != 1 || len(second.Failures) != 0 {
		t.Fatalf("second tick: %+v %v", second, err)
	}
	if failures := estimateFailuresOf(t, second); len(failures) != 0 {
		t.Fatalf("EstimateFailures = %v, want none: the retry record must store", failures)
	}
	latest, found := estimateRecordBySubject(t, f, workID+"#2")
	if !found || latest.Verdict != "small" {
		t.Fatalf("latest record = %+v found=%v, want small under %s#2", latest, found, workID)
	}
	if records := estimateRecords(t, f); len(records) != 2 {
		t.Fatalf("estimate records = %+v, want the unknown and the retry", records)
	}
}

// TestEstimateRetryWithNewCommitStoresLatest (F58a review B2): a retry
// pinned to a new source commit stores a record carrying that commit,
// not the first attempt's.
func TestEstimateRetryWithNewCommitStoresLatest(t *testing.T) {
	f, model := readyPlannerFixture(t)
	c, err := f.cases.Get(f.ctx, f.casesByRev[fixtureRevision].ID)
	if err != nil {
		t.Fatal(err)
	}
	workID := string(c.CurrentWorkID)
	cfg := groundingFixture(t)
	oldCommit := cfg.Source.Commit
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(cfg); err != nil {
		t.Fatal(err)
	}
	model.err = errors.New("model unavailable")
	if first, err := planner.Tick(f.ctx, f.missionID); err != nil || first.Planned != 0 {
		t.Fatalf("first tick: %+v %v", first, err)
	}
	// Advance the source repository and re-pin the planner to it.
	dir := cfg.Source.LocalPath
	if err := os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package test\n"), 0600); err != nil {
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
	run("add", "extra.go")
	run("commit", "-qm", "extra")
	cfg.Source.Commit = run("rev-parse", "HEAD")
	if cfg.Source.Commit == oldCommit {
		t.Fatal("commit did not advance")
	}
	if err := planner.SetGrounding(cfg); err != nil {
		t.Fatal(err)
	}
	model.err = nil
	second, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || second.Planned != 1 || len(second.Failures) != 0 {
		t.Fatalf("second tick: %+v %v", second, err)
	}
	if failures := estimateFailuresOf(t, second); len(failures) != 0 {
		t.Fatalf("EstimateFailures = %v, want none", failures)
	}
	latest, found := estimateRecordBySubject(t, f, workID+"#2")
	if !found || latest.Commit != cfg.Source.Commit {
		t.Fatalf("latest record = %+v found=%v, want commit %s", latest, found, cfg.Source.Commit)
	}
}

// TestEstimateIdenticalRetryReusesRecord: plan repair over the same
// inputs reuses the stored record instead of numbering a duplicate.
func TestEstimateIdenticalRetryReusesRecord(t *testing.T) {
	f, model := readyPlannerFixture(t)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	model.err = errors.New("model unavailable")
	if first, err := planner.Tick(f.ctx, f.missionID); err != nil || first.Planned != 0 {
		t.Fatalf("first tick: %+v %v", first, err)
	}
	model.err = nil
	second, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || second.Planned != 1 {
		t.Fatalf("second tick: %+v %v", second, err)
	}
	if failures := estimateFailuresOf(t, second); len(failures) != 0 {
		t.Fatalf("EstimateFailures = %v, want none", failures)
	}
	if records := estimateRecords(t, f); len(records) != 1 {
		t.Fatalf("estimate records = %+v, want one reused record", records)
	}
}

// TestEstimatePrivateRegistryModeRecordedNone (F58a review minor 4): a
// private repository's empty registry mode defaults to none in the
// proxy, so the record says none and no lockfile modules are loaded.
func TestEstimatePrivateRegistryModeRecordedNone(t *testing.T) {
	f, model := readyPlannerFixture(t)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(manifestResolverForTest(&ghtriage.AgenticConfig{
		Mode: "required", AllowedPaths: []string{"code.go"},
		Registry: &teb.RegistryConfig{DataClass: "private"},
	}, nil))
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Signals.RegistryMode != "none" || records[0].Signals.ModulesError != "" {
		t.Fatalf("estimate records = %+v, want registry_mode none without a module load", records)
	}
}

// TestEstimatorTimeoutRecordedAsUnknown (F58a review minor 2): the
// estimator runs under its own short budget; blowing it records
// unknown and planning continues on the parent context.
func TestEstimatorTimeoutRecordedAsUnknown(t *testing.T) {
	f, model := readyPlannerFixture(t)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingFixture(t)); err != nil {
		t.Fatal(err)
	}
	planner.SetConfig(ghtriage.PlannerConfig{EstimateTimeout: time.Nanosecond})
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v, want planning to continue past the estimate timeout", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Verdict != "unknown" || records[0].FailedSignal != "timeout" {
		t.Fatalf("estimate records = %+v, want one unknown timeout record", records)
	}
}

// TestShadowEstimateUsesAgenticOffManifestScope (F64): the estimator
// resolver may carry the manifest scope of an agentic: off Project.
// The record then measures that scope (named_outside_scope fires,
// registry mode is the manifest's, estimator version is raised),
// while the planner gate resolver still answers nil, so a sub-task
// outside the off manifest's scope is not rejected at planning (S8).
func TestShadowEstimateUsesAgenticOffManifestScope(t *testing.T) {
	f, model := readyEstimateFixture(t, "the crash is in other.go, please fix it")
	model.output.SubTasks = []ghtriage.PlanSubTask{
		{Objective: "Write the tests", DoneWhen: "code_test.go exists", AllowedPaths: []string{"code_test.go"}},
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
	if err := planner.SetGrounding(groundingWithOtherFile(t)); err != nil {
		t.Fatal(err)
	}
	planner.WithManifestResolver(manifestResolverForTest(nil, nil))
	planner.WithEstimateManifestResolver(manifestResolverForTest(&ghtriage.AgenticConfig{
		Mode: "off", AllowedPaths: []string{"code.go"},
		Registry: &teb.RegistryConfig{DataClass: "public"},
	}, nil))
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("tick: %+v %v, want the plan stored (gate resolver unchanged)", result, err)
	}
	records := estimateRecords(t, f)
	if len(records) != 1 || records[0].Verdict != "large" || records[0].EstimatorVersion != "3" ||
		records[0].Signals.ScopeFiles != 1 || records[0].Signals.RegistryMode != "lockfile" {
		t.Fatalf("estimate records = %+v, want one large v3 record scoped to code.go with registry mode lockfile", records)
	}
	found := false
	for _, reason := range records[0].Reasons {
		found = found || reason.Signal == "named_outside_scope"
	}
	if !found {
		t.Fatalf("reasons = %+v, want named_outside_scope", records[0].Reasons)
	}
}
