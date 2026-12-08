package ghtriage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type fanoutPlanModel struct {
	subTasks []ghtriage.PlanSubTask
}

func (m *fanoutPlanModel) Plan(_ context.Context, _ ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	return ghtriage.PlanOutput{
		Summary: "Split plan into parallel child tasks",
		Steps: []ghtriage.PlanStep{
			{Objective: "Implement parallel sub-tasks", DoneWhen: "Both packages compile and pass"},
		},
		SubTasks: m.subTasks,
	}, nil
}

// injectFanOutPlan writes a plan record carrying sub_tasks directly.
// F49 blocks sub_tasks in production plan validation until F02 lands; fan-out
// mechanics tests keep using this helper to exercise the executor path.
func injectFanOutPlan(t *testing.T, f *driverFixture, cfg ghtriage.GroundingConfig, subTasks []ghtriage.PlanSubTask) error {
	t.Helper()
	c := f.casesByRev[fixtureRevision]
	// Reuse the accepted decision evidence already stored for this case.
	var decisionID domain.ID
	if err := f.store.DB().QueryRowContext(f.ctx,
		`SELECT evidence_id FROM evidence_objects WHERE kind=? ORDER BY rowid DESC LIMIT 1`,
		ghtriage.KindDecision).Scan(&decisionID); err != nil {
		return err
	}
	if decisionID == "" {
		return errors.New("no decision evidence for fixture case")
	}
	// Minimal source context evidence to satisfy PlanReviewer.loadPlan checks.
	content := "# FanOut Repo\n"
	h := sha256.Sum256([]byte(content))
	srcSnap := repoworkspace.Snapshot{Schema: repoworkspace.Schema, Repository: "o/r", Commit: cfg.Source.Commit, Files: []repoworkspace.File{{Path: "README.md", SHA256: hex.EncodeToString(h[:]), Content: content}}}
	srcRaw, err := srcSnap.Canonical()
	if err != nil {
		return err
	}
	srcObj, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(srcRaw), evidence.Metadata{MediaType: ghtriage.DecisionMediaType, Kind: ghtriage.KindSourceContext})
	if err != nil {
		return err
	}
	plan := ghtriage.Plan{
		Schema: ghtriage.PlanSchemaV2,
		Source: &ghtriage.PlanSource{
			BaseSHA:            cfg.Source.Commit,
			ContextEvidenceID:  srcObj.ID,
			ContextHash:        srcObj.ContentHash,
			AllowedPaths:       append([]string(nil), cfg.AllowedPaths...),
			ValidationCommands: append([][]string(nil), cfg.ValidationCommands...),
		},
		CaseID:             c.ID,
		DecisionEvidenceID: decisionID,
		SnapshotEvidenceID: domain.ID(c.ObservationEvidenceID),
		Repository:         "o/r",
		Issue:              42,
		Revision:           c.RevisionID,
		PlanOutput: ghtriage.PlanOutput{
			Summary:  "Split plan into parallel child tasks",
			Steps:    []ghtriage.PlanStep{{Objective: "Implement parallel sub-tasks", DoneWhen: "Both packages compile and pass"}},
			SubTasks: append([]ghtriage.PlanSubTask(nil), subTasks...),
		},
	}
	// F49 refuses sub_tasks in production planning (ParsePlanOutput and the
	// planner model path) until F02 scope intersection lands; Validate() only
	// checks their structure. Fan-out mechanics tests therefore construct the
	// plan record directly and keep running. loadPlan() verifies canonical
	// bytes, so provide canonical.
	raw, err := plan.Canonical()
	if err != nil {
		return err
	}
	object, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: ghtriage.DecisionMediaType, Kind: ghtriage.KindPlan})
	if err != nil {
		return err
	}
	// Advance case to plan-reviewed state directly (bypasses planner+reviewer
	// validation which correctly rejects sub_tasks in production per F49).
	_, err = f.cases.Assess(f.ctx, workflowcase.AssessmentRequest{
		CaseID: c.ID, WorkID: c.CurrentWorkID, RemainingBudget: c.RemainingBudget,
		ProgressSignature: object.ContentHash, RequireLatestRevision: true,
		Assessment: workflow.Assessment{
			Verdict:     workflow.Continue,
			Reason:      ghtriage.PlanningAssessmentReason,
			EvidenceIDs: []string{string(object.ID)},
			Next: &workflow.WorkProposal{
				Kind:                 ghtriage.PlanReviewWorkKind,
				RequiredCapabilities: []string{ghtriage.RequiredCapability},
				AuthorityCeiling:     []string{ghtriage.RequiredCapability},
				ProposedActions:      []string{ghtriage.RequiredCapability},
			},
		},
	})
	if err != nil {
		return err
	}
	// Reload: first assessment advanced the case to a new work item.
	c2, err := f.cases.Get(f.ctx, c.ID)
	if err != nil {
		return err
	}
	// Create implementation task/attempt/verification so loadInput's exact binding checks pass.
	implTask, err := f.execSvc.CreateTask(f.ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: f.missionID},
		TaskClass:            ghtriage.ImplementationWorkKind,
		Objective:            "implementation",
		AcceptanceCriteria:   []string{"accepted plan review"},
		RequiredCapabilities: []string{"workspace.repo.write", "workspace.test"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"workspace.repo.write", "workspace.test"},
		ResourceEnvelopeID:   f.envelope,
		IdempotencyKey:       string(c2.CurrentWorkID),
	})
	if err != nil {
		return err
	}
	implAttempt, err := f.execSvc.StartAttempt(f.ctx, implTask.ID, "plan-review", 10*time.Minute)
	if err != nil {
		return err
	}
	// Store a proper PlanReviewRecord (v2) so loadInput can decode it.
	reviewRec := ghtriage.PlanReviewRecord{
		Schema: ghtriage.PlanReviewVersion, CaseID: c2.ID, WorkID: c2.CurrentWorkID,
		TaskID: implTask.ID, AttemptID: implAttempt.ID,
		PlanEvidenceID: object.ID, ContextEvidenceID: srcObj.ID, BaseSHA: cfg.Source.Commit,
		PlanReviewOutput: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "fanout test fixture (F49 bypass)"},
	}
	reviewRaw, err := json.Marshal(reviewRec)
	if err != nil {
		return err
	}
	revObj, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(reviewRaw), evidence.Metadata{MediaType: ghtriage.DecisionMediaType, Kind: ghtriage.KindPlanReview})
	if err != nil {
		return err
	}
	if _, err := f.verifSvc.CompleteAttempt(f.ctx, implAttempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{revObj.ID}}); err != nil {
		return err
	}
	if _, err := f.verifSvc.AcceptTask(f.ctx, implTask.ID, verification.AcceptanceRequest{VerifierID: domain.ID("github-plan-review-binding"), VerifierType: "github.issue.plan.review.binding.v1", CriteriaMet: true, EvidenceIDs: []domain.ID{revObj.ID}}); err != nil {
		return err
	}
	_, err = f.cases.Assess(f.ctx, workflowcase.AssessmentRequest{
		CaseID: c2.ID, WorkID: c2.CurrentWorkID, RemainingBudget: c2.RemainingBudget,
		ProgressSignature: revObj.ContentHash, RequireLatestRevision: true,
		PlanReviewVerdict: "ACCEPT",
		Assessment: workflow.Assessment{
			Verdict:     workflow.Continue,
			Reason:      "plan-review:ACCEPT: fanout test fixture (F49 bypass)",
			EvidenceIDs: []string{string(revObj.ID)},
			Next: &workflow.WorkProposal{
				Kind:                 ghtriage.ImplementationWorkKind,
				RequiredCapabilities: []string{"workspace.repo.write", "workspace.test"},
				AuthorityCeiling:     []string{"workspace.repo.write", "workspace.test"},
				ProposedActions:      []string{"workspace.repo.write", "workspace.test"},
			},
		},
	})
	return err
}

func readyFanOutImplementation(t *testing.T, subTasks []ghtriage.PlanSubTask, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID) {
	t.Helper()
	f, _ := readyPlannerFixture(t)
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "Owner")
	run("config", "user.email", "owner@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# FanOut Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-qm", "base commit")

	cfg := ghtriage.GroundingConfig{
		Source: repoworkspace.Config{
			LocalPath:  dir,
			Repository: "o/r",
			Commit:     run("rev-parse", "HEAD"),
			Paths:      []string{"README.md"},
		},
		AllowedPaths:       []string{"README.md"},
		ValidationCommands: [][]string{{"true"}},
	}
	if len(commands) > 0 {
		cfg.ValidationCommands = commands
	}

	c := f.casesByRev[fixtureRevision]
	_, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`,
		`{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	// F49: production plan validation refuses sub_tasks until F02 lands.
	// Construct the plan record directly so fan-out mechanics remain testable.
	if err := injectFanOutPlan(t, f, cfg, subTasks); err != nil {
		t.Fatal(err)
	}
	return f, cfg, c.ID
}

func TestPlanFanOutRunsParallelSandboxes(t *testing.T) {
	subTasks := []ghtriage.PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	f, cfg, caseID := readyFanOutImplementation(t, subTasks, []string{"test", "-f", "pkg/alpha/a.go"}, []string{"test", "-f", "pkg/beta/b.go"})
	digest := strings.Repeat("d", 64)

	// Rendezvous proof inside mock Docker: subtask A creates started.A and waits for started.B
	// (and vice versa), proving BOTH sandboxes actually execute concurrently in separate workspaces!
	stepBody := `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      if [ "$child_obj" = "0" ]; then
        touch "$STATE/started.0"
        i=0
        while [ ! -f "$STATE/started.1" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.1" ] || { echo "subtask 0 did not observe concurrent subtask 1"; exit 31; }
        mkdir -p "$ws_src/pkg/alpha"
        printf 'package alpha\nfunc A() int { return 1 }\n' > "$ws_src/pkg/alpha/a.go"
        git -C "$ws_src" add pkg/alpha/a.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 0 alpha"
      else
        touch "$STATE/started.1"
        i=0
        while [ ! -f "$STATE/started.0" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.0" ] || { echo "subtask 1 did not observe concurrent subtask 0"; exit 32; }
        mkdir -p "$ws_src/pkg/beta"
        printf 'package beta\nfunc B() int { return 2 }\n' > "$ws_src/pkg/beta/b.go"
        git -C "$ws_src" add pkg/beta/b.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 1 beta"
      fi
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	reg := teb.NewWatcherRegistry()
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		Mode:                 "required",
		DockerBinary:         mockDocker,
		Image:                "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:           "/usr/local/bin/s42-entrypoint",
		CostControl:          "PREPAID_QUOTA",
		Model:                "claude-sonnet-4-5",
		Greenfield:           true,
		MaxParallelSandboxes: 2,
		Limits:               teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:            &nopUsageSink{},
		WatchRegistry:        reg,
		WatchInterval:        50 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("fanout Prepare failed: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected passing fanout record, got %+v", res.Record)
	}
	if strings.Join(res.Record.ChangedPaths, ",") != "pkg/alpha/a.go,pkg/beta/b.go" {
		t.Fatalf("merged ChangedPaths = %v, want [pkg/alpha/a.go pkg/beta/b.go]", res.Record.ChangedPaths)
	}
	if len(res.ChildTaskIDs) != 2 {
		t.Fatalf("expected 2 materialized child tasks, got %v", res.ChildTaskIDs)
	}
	for _, cid := range res.ChildTaskIDs {
		ct, err := f.execSvc.Task(f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.ParentTaskID != res.Record.TaskID || ct.State != domain.TaskSucceeded {
			t.Fatalf("child task %s unexpected: parent=%s (want %s) state=%s", cid, ct.ParentTaskID, res.Record.TaskID, ct.State)
		}
	}
	if len(reg.ActiveAttempts()) != 0 {
		t.Fatalf("WatcherRegistry leaked active attempts: %v", reg.ActiveAttempts())
	}
}

func TestParentFreezeKillsAllChildSandboxes(t *testing.T) {
	subTasks := []ghtriage.PlanSubTask{
		{Objective: "Slow child 0", DoneWhen: "done", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Slow child 1", DoneWhen: "done", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	f, cfg, caseID := readyFanOutImplementation(t, subTasks)
	digest := strings.Repeat("d", 64)

	stepBody := `
      sleep 15
`
	mockDocker, stateDir := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	reg := teb.NewWatcherRegistry()
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		Mode:                 "required",
		DockerBinary:         mockDocker,
		Image:                "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:           "/usr/local/bin/s42-entrypoint",
		CostControl:          "PREPAID_QUOTA",
		Model:                "claude-sonnet-4-5",
		Greenfield:           true,
		MaxParallelSandboxes: 2,
		Limits:               teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:            &nopUsageSink{},
		WatchRegistry:        reg,
		WatchInterval:        40 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	runCtx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := impl.Prepare(runCtx, caseID, cfg.Source.LocalPath, t.TempDir())
		done <- err
	}()

	deadline := time.Now().Add(8 * time.Second)
	for len(reg.ActiveAttempts()) < 2 && time.Now().Before(deadline) {
		select {
		case earlyErr := <-done:
			t.Fatalf("Prepare exited before both child sandboxes became active: %v", earlyErr)
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := len(reg.ActiveAttempts()); got != 2 {
		cancel()
		<-done
		t.Fatalf("expected 2 concurrent active child attempts in WatcherRegistry before freeze, got %d", got)
	}

	freezeAt := time.Now()
	cancel()
	err := <-done
	elapsed := time.Since(freezeAt)
	if err == nil {
		t.Fatal("expected cancelled fanout Prepare to fail")
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("parent freeze kill took %s (>= 5s bound)", elapsed)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "export.done")); !os.IsNotExist(statErr) {
		t.Fatal("expected zero Step-2 bundle export after freeze kill")
	}
}

func TestOverlappingChildEditsFailClosed(t *testing.T) {
	subTasks := []ghtriage.PlanSubTask{
		{Objective: "Child 0 touches shared.go", DoneWhen: "done"},
		{Objective: "Child 1 touches shared.go", DoneWhen: "done"},
	}
	f, cfg, caseID := readyFanOutImplementation(t, subTasks)
	digest := strings.Repeat("d", 64)

	stepBody := `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      printf 'package main\nvar Who = "%s"\n' "$child_obj" > "$ws_src/shared.go"
      git -C "$ws_src" add shared.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "conflict $child_obj"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
		Mode:                 "required",
		DockerBinary:         mockDocker,
		Image:                "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:           "/usr/local/bin/s42-entrypoint",
		CostControl:          "PREPAID_QUOTA",
		Model:                "claude-sonnet-4-5",
		Greenfield:           true,
		MaxParallelSandboxes: 2,
		Limits:               teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:            &nopUsageSink{},
		WatchInterval:        50 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})

	_, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if !errors.Is(err, repoworkspace.ErrOverlappingChildEdits) {
		t.Fatalf("expected ErrOverlappingChildEdits on conflicting child edits, got err=%v", err)
	}
}
