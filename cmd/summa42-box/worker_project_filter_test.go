//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/ghissue"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// addProjectTriageTask creates one ELIGIBLE triage task for proj whose
// snapshot is a duplicate, so Stage 1 resolves it without consulting the
// model: the attempt can complete end to end with a model binary that is
// only ever resolved, never invoked.
func addProjectTriageTask(t *testing.T, f multiProjectFixture, proj project.Project, priority int) domain.Task {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.DB().Close() })
	clk := clock.System{}
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)

	envelopeID := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
		envelopeID, 100, clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}

	revision := "2026-09-24T10:00:00Z"
	repo := "SofiaFlux/" + proj.Slug
	evidenceStore, err := evidence.New(store, f.cfg.EvidencePath, clk)
	if err != nil {
		t.Fatal(err)
	}
	rawSnap, err := json.Marshal(ghtriage.Snapshot{
		Repo: repo, Issue: 7, Title: "Crash", Body: "boom",
		Triage: "bug", Labels: []string{"duplicate-of:41"}, UpdatedAt: revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := evidenceStore.Put(ctx, bytes.NewReader(rawSnap), evidence.Metadata{
		MediaType: "application/json", Kind: ghissue.SnapshotKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"repo": repo, "issue": 7, "revision": revision, "issueSnapshot": string(snapshot.ID),
		"title": "Crash", "url": "https://github.com/" + repo + "/issues/7",
		"author": "octocat", "labels": []string{"bug"}, "triage": "unclassified",
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-f05-" + proj.Slug)},
		TaskClass:            ghtriage.TaskClass,
		Objective:            "Triage GitHub issue " + repo + "#7",
		PayloadJSON:          payload,
		AcceptanceCriteria:   []string{"triage decision recorded for " + revision},
		RequiredCapabilities: []string{ghtriage.RequiredCapability},
		RequiredEnforcement:  domain.EnforcementUnenforced,
		AuthorityCeiling:     []string{ghtriage.RequiredCapability},
		ResourceEnvelopeID:   envelopeID,
		Priority:             priority,
		ProjectID:            proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// addProjectlessTriageTask creates one ELIGIBLE triage task that belongs to
// no Project (the feedback-emit / control-API shape): same duplicate
// snapshot as addProjectTriageTask, so it resolves in Stage 1 without a
// model call.
func addProjectlessTriageTask(t *testing.T, f multiProjectFixture, priority int) domain.Task {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.DB().Close() })
	clk := clock.System{}
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)

	envelopeID := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
		envelopeID, 100, clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}

	revision := "2026-09-24T10:00:00Z"
	repo := "SofiaFlux/collective"
	evidenceStore, err := evidence.New(store, f.cfg.EvidencePath, clk)
	if err != nil {
		t.Fatal(err)
	}
	rawSnap, err := json.Marshal(ghtriage.Snapshot{
		Repo: repo, Issue: 7, Title: "Crash", Body: "boom",
		Triage: "bug", Labels: []string{"duplicate-of:41"}, UpdatedAt: revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := evidenceStore.Put(ctx, bytes.NewReader(rawSnap), evidence.Metadata{
		MediaType: "application/json", Kind: ghissue.SnapshotKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"repo": repo, "issue": 7, "revision": revision, "issueSnapshot": string(snapshot.ID),
		"title": "Crash", "url": "https://github.com/" + repo + "/issues/7",
		"author": "octocat", "labels": []string{"bug"}, "triage": "unclassified",
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-f05-collective")},
		TaskClass:            ghtriage.TaskClass,
		Objective:            "Triage GitHub issue " + repo + "#7",
		PayloadJSON:          payload,
		AcceptanceCriteria:   []string{"triage decision recorded for " + revision},
		RequiredCapabilities: []string{ghtriage.RequiredCapability},
		RequiredEnforcement:  domain.EnforcementUnenforced,
		AuthorityCeiling:     []string{ghtriage.RequiredCapability},
		ResourceEnvelopeID:   envelopeID,
		Priority:             priority,
		ProjectID:            "",
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func taskState(t *testing.T, f multiProjectFixture, id domain.ID) string {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	var state string
	if err := store.DB().QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func taskAttemptCount(t *testing.T, f multiProjectFixture, id domain.ID) int {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	var count int
	if err := store.DB().QueryRowContext(ctx, `SELECT count(*) FROM attempts WHERE task_id = ?`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func attemptLeaseState(t *testing.T, f multiProjectFixture, attemptID domain.ID) string {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	var leaseState string
	if err := store.DB().QueryRowContext(ctx, `SELECT lease_state FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&leaseState); err != nil {
		t.Fatal(err)
	}
	return leaseState
}

// F05: the --project-id seam runRound uses must scope a real worker pass.
// The worker argv is built exactly as runRound builds it — the manifest argv
// for beta plus --project-id=<beta id> — and driven through the real
// runWorker, so the chain runRound -> runWorker --project-id -> resolve ->
// filter is covered end to end, not only in pieces.
func TestProjectPassViaProjectIDDoesNotLeaseOtherProjectsTask(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	// Exactly the argv runRound hands to the worker for beta's pass.
	_, _, worker, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	}
	worker = append(worker, "--project-id="+string(beta.ID))

	if err := runWorker(context.Background(), worker); err != nil {
		t.Fatalf("runWorker --once --project-id beta: %v", err)
	}

	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1 (the pass must lease it)", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (the pass must not touch it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskEligible) {
		t.Fatalf("alpha task state = %q, want ELIGIBLE", got)
	}
	if got := taskState(t, f, taskBeta.ID); got == string(domain.TaskEligible) {
		t.Fatalf("beta task state = ELIGIBLE, want it leased and executed, not left eligible")
	}
}

// F05: a Project pass runs only that Project's tasks. Project beta's pass
// must lease beta's task and leave alpha's task ELIGIBLE. The pass targets
// beta deliberately: a fresh scheduler's round-robin cursor starts empty and
// picks the lowest Project ID first, so an unfiltered pass for beta leases
// alpha's task instead — the finding, deterministically. (A pass for alpha
// would pass even unfixed, because alpha is already the lowest ID.)
func TestProjectPassDoesNotLeaseOtherProjectsTask(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	// The model binary is only resolved at startup, never invoked: both
	// snapshots resolve in Stage 1. A real codex path would couple the test
	// to the ambient PATH.
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	if err := runWorker(context.Background(), []string{"--once", "--project", "beta"}); err != nil {
		t.Fatalf("runWorker --once --project beta: %v", err)
	}

	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1 (the pass must lease it)", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (the pass must not touch it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskEligible) {
		t.Fatalf("alpha task state = %q, want ELIGIBLE", got)
	}
	if got := taskState(t, f, taskBeta.ID); got == string(domain.TaskEligible) {
		t.Fatalf("beta task state = ELIGIBLE, want it leased and executed, not left eligible")
	}
}

// Opus review of #204 (F05): --project-id only checked State == ACTIVE,
// while --project and listRunnableProjects require an applied manifest.
// A Project whose manifest was never applied must not run a worker pass.
func TestRunWorkerProjectIDRequiresAppliedManifest(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	gamma := f.addProjectWithManifest(t, "gamma", false) // created, manifest not applied

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	err := runWorker(context.Background(), []string{
		"--once",
		"--workspace-root=" + t.TempDir(),
		"--project-id=" + string(gamma.ID),
	})
	if err == nil {
		t.Fatal("runWorker --project-id with no applied manifest must fail")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "manifest") {
		t.Fatalf("runWorker --project-id error = %v, want it to name the missing manifest", err)
	}
}

// Opus review of #204 (F05): startup recovery ran across the whole store, so
// beta's scoped pass could expire and requeue alpha's attempt. The pass must
// recover only its own Project's leases (plus project-less work).
func TestProjectPassRecoveryDoesNotTouchOtherProjectsExpiredLease(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	// Expire alpha's lease by hand: the attempt exists and its lease is
	// stale, but the task is still EXECUTING under alpha's pass.
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	attempt, err := execSvc.StartAttempt(ctx, taskAlpha.ID, "shell", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`,
		"2020-01-01T00:00:00Z", attempt.ID); err != nil {
		t.Fatal(err)
	}

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	// Exactly the argv runRound hands to the worker for beta's pass.
	_, _, worker, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	}
	worker = append(worker, "--project-id="+string(beta.ID))

	if err := runWorker(context.Background(), worker); err != nil {
		t.Fatalf("runWorker --once --project-id beta: %v", err)
	}

	if got := attemptLeaseState(t, f, attempt.ID); got != string(domain.LeaseActive) {
		t.Fatalf("alpha attempt lease = %q, want ACTIVE (beta's pass must not recover it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskExecuting) {
		t.Fatalf("alpha task state = %q, want EXECUTING (not requeued by beta's pass)", got)
	}
	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1", got)
	}
}

// Opus re-review of #204 (F05), thread 5: a Project pass still ran an
// unscoped worker through its pipeline stage. runProjectOncePass hands the
// pipeline argv to runGHPipeline, whose worker stage built its own runWorker
// argv without --project-id, so beta's pass leased alpha's task. The same
// pass through the real pipeline must lease only beta's task.
func TestPipelinePassViaProjectIDDoesNotLeaseOtherProjectsTask(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	// Exactly the argv runRound hands to the pipeline for beta's pass:
	// the manifest argv plus --project-id=<beta id>.
	_, pipeline, _, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	}
	pipeline = append(pipeline, "--project-id="+string(beta.ID))

	// Other stages (triage-driver, plan, ...) have no cases and must not
	// stop the pass; only the worker/recover isolation is asserted here.
	if err := runGHPipeline(context.Background(), pipeline); err != nil {
		t.Logf("runGHPipeline --once --project-id beta returned: %v (stages after a failure still run; isolation is asserted below)", err)
	}

	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1 (the pipeline pass must lease it)", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (the pipeline pass must not touch it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskEligible) {
		t.Fatalf("alpha task state = %q, want ELIGIBLE", got)
	}
	if got := taskState(t, f, taskBeta.ID); got == string(domain.TaskEligible) {
		t.Fatalf("beta task state = ELIGIBLE, want it leased and executed, not left eligible")
	}
}

// Opus re-review of #204 (F05), thread 6: the pipeline's first stage,
// recoverExpiredLeases, called unscoped box.Recover in every Project pass,
// so beta's pass expired and requeued alpha's attempt. The same pass
// through the real pipeline must leave alpha's lease alone.
func TestPipelinePassRecoveryDoesNotTouchOtherProjectsExpiredLease(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	// Expire alpha's lease by hand: the attempt exists and its lease is
	// stale, but the task is still EXECUTING under alpha's pass.
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	attempt, err := execSvc.StartAttempt(ctx, taskAlpha.ID, "shell", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`,
		"2020-01-01T00:00:00Z", attempt.ID); err != nil {
		t.Fatal(err)
	}

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	_, pipeline, _, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	}
	pipeline = append(pipeline, "--project-id="+string(beta.ID))

	if err := runGHPipeline(context.Background(), pipeline); err != nil {
		t.Logf("runGHPipeline --once --project-id beta returned: %v (stages after a failure still run; isolation is asserted below)", err)
	}

	if got := attemptLeaseState(t, f, attempt.ID); got != string(domain.LeaseActive) {
		t.Fatalf("alpha attempt lease = %q, want ACTIVE (beta's pipeline pass must not recover it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskExecuting) {
		t.Fatalf("alpha task state = %q, want EXECUTING (not requeued by beta's pipeline pass)", got)
	}
	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1", got)
	}
}

// Opus re-review of #204 (F05), thread 7: single-project serve --project X
// crash-looped the worker while X was PAUSED, because run-worker returned a
// hard error for a non-ACTIVE Project. A PAUSED Project's pass must not
// fail: its own tasks stay held by the scheduler's p.state = 'ACTIVE'
// clause, while project-less collective work still runs.
func TestPausedProjectWorkerRunsProjectlessWork(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)
	taskFree := addProjectlessTriageTask(t, f, 70)

	ctx := context.Background()
	pCmd, err := project.NewTransitionCommand(f.owner, domain.ID(f.collectiveID), beta.ID, beta.Slug, project.ActionPause, "pause beta", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.projects.TransitionSigned(ctx, pCmd); err != nil {
		t.Fatal(err)
	}

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	// Exactly the argv runRound hands to the worker for beta's pass.
	_, _, worker, _, err := manifestArgsForProject(ctx, f.home, f.cfg, "beta", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	}
	worker = append(worker, "--project-id="+string(beta.ID))

	if err := runWorker(ctx, worker); err != nil {
		t.Fatalf("runWorker --once --project-id paused beta: %v (a PAUSED Project must idle, not fail)", err)
	}

	if got := taskAttemptCount(t, f, taskFree.ID); got != 1 {
		t.Fatalf("attempts for project-less task = %d, want exactly 1 (it must still run while beta is paused)", got)
	}
	if got := taskAttemptCount(t, f, taskBeta.ID); got != 0 {
		t.Fatalf("attempts for paused beta task = %d, want 0 (its tasks stay held)", got)
	}
	if got := taskState(t, f, taskBeta.ID); got != string(domain.TaskEligible) {
		t.Fatalf("beta task state = %q, want ELIGIBLE", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (another Project's pass must not touch it)", got)
	}
}

// Opus re-review of #204 (F05), thread 12: run-worker --project <id>
// regressed against main. VerifyActiveManifest resolves an id via its
// GetByID fallback, so flag parsing and manifest expansion pass, but
// runWorker then looked the raw value up by slug only and failed with
// `resolve run-worker project "project_beta": project not found`. The
// pass must resolve the verified id end to end, like --project <slug>.
func TestProjectPassWithProjectIDValueDoesNotLeaseOtherProjectsTask(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	if err := runWorker(context.Background(), []string{"--once", "--project", string(beta.ID)}); err != nil {
		t.Fatalf("runWorker --once --project beta-id: %v", err)
	}

	if got := taskAttemptCount(t, f, taskBeta.ID); got != 1 {
		t.Fatalf("attempts for beta task = %d, want exactly 1 (the pass must lease it)", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (the pass must not touch it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskEligible) {
		t.Fatalf("alpha task state = %q, want ELIGIBLE", got)
	}
	if got := taskState(t, f, taskBeta.ID); got == string(domain.TaskEligible) {
		t.Fatalf("beta task state = ELIGIBLE, want it leased and executed, not left eligible")
	}
}

// Opus re-review of #204 (F05), thread 12: parseWorkerFlagsCtx must carry
// the verified Project id out of the --project manifest expansion, so
// runWorker resolves by id instead of re-looking the raw value up by slug.
func TestParseWorkerFlagsProjectIDValueSetsVerifiedProjectID(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))

	wf, err := parseWorkerFlagsCtx(context.Background(), []string{"--once", "--project", string(beta.ID)})
	if err != nil {
		t.Fatalf("parseWorkerFlagsCtx(--project beta-id): %v", err)
	}
	if wf.projectID != beta.ID {
		t.Fatalf("projectID = %q, want %q (the verified id from the manifest lookup)", wf.projectID, beta.ID)
	}
}

// Opus re-review of #204 (F05), thread 19: VerifyActiveManifest's GetByID
// fallback passed the raw --project value, so an id with surrounding
// whitespace returned ErrProjectNotFound where Get used to resolve it
// (Get trims its ref). The padded id must resolve end to end.
func TestManifestArgsForProjectTrimsPaddedProjectID(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	beta := f.addProjectWithManifest(t, "beta", true)

	_, _, _, projID, err := manifestArgsForProject(context.Background(), f.home, f.cfg, " "+string(beta.ID)+" ", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(padded beta id): %v", err)
	}
	if projID != beta.ID {
		t.Fatalf("manifestArgsForProject(padded beta id) id = %s, want %s", projID, beta.ID)
	}
}

// Opus re-review of #204 (F05), thread 17: --project-id was not validated,
// so an unknown id silently narrowed the recover stage to project-less
// leases while the worker stage failed GetByID on every pass. The
// pipeline must resolve the id against the store at parse time, like
// runWorker does, and fail fast naming the id.
func TestParsePipelineFlagsRejectsUnknownProjectID(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifest(t, "alpha", true)
	gamma := f.addProjectWithManifest(t, "gamma", false) // created, manifest not applied

	_, pipeline, _, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "alpha", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(alpha): %v", err)
	}

	// Thread 24: the id is resolved in runGHPipeline with the caller's
	// ctx, not during flag parsing (which serve's validate also runs).
	bad := append(slices.Clone(pipeline), "--project-id=project_typo")
	p, _, err := parsePipelineFlags(bad)
	if err != nil {
		t.Fatalf("parsePipelineFlags(--project-id=project_typo) = %v, want no store lookup at parse time", err)
	}
	if p.projectID != "project_typo" {
		t.Fatalf("pipeline projectID = %q, want project_typo", p.projectID)
	}
	if err := runGHPipeline(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "project_typo") {
		t.Fatalf("runGHPipeline(--project-id=project_typo) err = %v, want it to name the unknown id", err)
	}

	// A manifest-less Project fails fast too: the pipeline's worker stage
	// would refuse it on every pass, so there is no point starting it.
	manifestless := append(slices.Clone(pipeline), "--project-id="+string(gamma.ID))
	if err := runGHPipeline(context.Background(), manifestless); err == nil || !strings.Contains(strings.ToLower(err.Error()), "manifest") {
		t.Fatalf("runGHPipeline(--project-id gamma, no manifest) err = %v, want it to name the missing manifest", err)
	}

	if err := validatePipelineProjectID(context.Background(), string(alpha.ID)); err != nil {
		t.Fatalf("validatePipelineProjectID(alpha): %v", err)
	}
	// The lookup honours the caller's cancellation (thread 24).
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validatePipelineProjectID(cancelled, string(alpha.ID)); !errors.Is(err, context.Canceled) {
		t.Fatalf("validatePipelineProjectID(cancelled ctx) err = %v, want context.Canceled", err)
	}
}

// Opus re-review of #204 (F05), thread 15: a manifest-less ACTIVE Project
// (the seeded project_default above all) never got a pass, so its tasks
// stayed ELIGIBLE forever. runProjectOncePass with no intake or pipeline
// argv runs just the worker for it; the worker must lease only that
// Project's tasks, never another Project's.
func TestManifestlessWorkerOnlyPassLeasesOnlyItsTasks(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	def := project.Project{ID: project.DefaultProjectID, Slug: project.DefaultProjectSlug}
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskDef := addProjectTriageTask(t, f, def, 90)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")
	t.Setenv("SUMMA42_MODEL_USER", "nobody")

	// Exactly the argv the coordinator builds for a manifest-less
	// Project, except the model binary: the coordinator leaves the
	// default (codex), and the test pins a fake binary instead so the
	// test does not couple to the ambient PATH.
	worker, err := manifestlessWorkerArgs(f.home, def)
	if err != nil {
		t.Fatal(err)
	}
	worker = append(worker, "--model-binary="+usableModelBinary(t))

	// Thread 23: without the coordinator's context opt-in the same argv
	// is refused — no CLI flag can run a manifest-less Project.
	if err := runProjectOncePass(context.Background(), def.Slug, nil, nil, worker); err == nil || !strings.Contains(err.Error(), "no applied manifest") {
		t.Fatalf("runProjectOncePass worker-only without opt-in err = %v, want the manifest refusal", err)
	}
	if got := taskAttemptCount(t, f, taskDef.ID); got != 0 {
		t.Fatalf("attempts for default task without opt-in = %d, want 0", got)
	}

	if err := runProjectOncePass(withManifestlessOptIn(context.Background()), def.Slug, nil, nil, worker); err != nil {
		t.Fatalf("runProjectOncePass worker-only (default): %v", err)
	}

	if got := taskAttemptCount(t, f, taskDef.ID); got != 1 {
		t.Fatalf("attempts for default task = %d, want exactly 1 (the pass must lease it)", got)
	}
	if got := taskAttemptCount(t, f, taskAlpha.ID); got != 0 {
		t.Fatalf("attempts for alpha task = %d, want 0 (the pass must not touch it)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskEligible) {
		t.Fatalf("alpha task state = %q, want ELIGIBLE", got)
	}
	if got := taskState(t, f, taskDef.ID); got == string(domain.TaskEligible) {
		t.Fatalf("default task state = ELIGIBLE, want it leased and executed, not left eligible")
	}
}

// Opus re-review of #204 (F05), thread 9: --project used to accept a
// Project id (Get matched project_id OR slug), but VerifyActiveManifest
// became slug-only, so --project <id> failed with ErrProjectNotFound for
// every run-* command. The id must resolve again via a GetByID fallback.
func TestManifestArgsForProjectAcceptsProjectID(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	beta := f.addProjectWithManifest(t, "beta", true)

	_, _, _, projID, err := manifestArgsForProject(context.Background(), f.home, f.cfg, string(beta.ID), true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(beta id): %v", err)
	}
	if projID != beta.ID {
		t.Fatalf("manifestArgsForProject(beta id) id = %s, want %s", projID, beta.ID)
	}
}

// F06: the fairness cursor survives across passes. Project A has 5 tasks
// and Project B has 1. Two real, unscoped runWorker --once passes must lease
// B's task within 2 passes: each --once pass builds a fresh scheduler whose
// round-robin cursor starts empty, so without a cursor that survives the
// pass every step picks the lowest Project ID first and the quiet Project
// starves behind the busy one (C8.md:18). The busy Project is the one with
// the lower id: ids are random (domain.NewID), so the roles are assigned
// after creation from the id order, which is exactly the order the
// scheduler's round-robin uses. Five tasks on the busy Project mean it
// cannot run out within 2 passes, so only a surviving cursor lets B in.
// The two in-process unscoped passes are the production shape of
// run-gh-pipeline --interval without --project-id, whose worker stage calls
// runWorker --once on every pass (ghpipeline.go: workerArgs, loop in
// runGHPipeline); section-marker serve --pipeline runs it that way.
func TestBusyProjectDoesNotStarveQuietOneAcrossPasses(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	first := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	second := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	busy, quiet := first, second
	if second.ID < first.ID {
		busy, quiet = second, first
	}
	for i := 0; i < 5; i++ {
		addProjectTriageTask(t, f, busy, 50)
	}
	quietTask := addProjectTriageTask(t, f, quiet, 50)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	// A bare --once pass: no --project, no --project-id, so the worker
	// picks from every Project's tasks — the shape C8.md:18 describes.
	// The model binary is only resolved, never invoked: every snapshot
	// resolves in Stage 1 as a duplicate.
	args := []string{
		"--once",
		"--workspace-root=" + t.TempDir(),
		"--model-binary=" + usableModelBinary(t),
		"--model-user=nobody",
	}
	for pass := 1; pass <= 2; pass++ {
		if err := runWorker(context.Background(), args); err != nil {
			t.Fatalf("pass %d: runWorker --once: %v", pass, err)
		}
		if got := taskAttemptCount(t, f, quietTask.ID); got >= 1 {
			return
		}
	}
	t.Fatalf("quiet project %s task was not leased within 2 passes (busy project %s still holds 5 tasks); the fairness cursor did not survive across passes", quiet.Slug, busy.Slug)
}

// Opus re-review of #204 (F05), thread 26: every scoped --once pass builds
// a fresh scheduler, whose round-robin cursor used to start empty, so the
// Project's own task always beat project-less work and the latter could
// starve behind a busy Project. run-worker now carries the cursor across
// passes of one scope: with alpha holding two tasks and one project-less
// task, the second pass must pick the project-less task, not alpha's.
func TestScopedOncePassesAlternateWithProjectlessWork(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	taskAlpha1 := addProjectTriageTask(t, f, alpha, 50)
	taskAlpha2 := addProjectTriageTask(t, f, alpha, 50)
	taskFree := addProjectlessTriageTask(t, f, 50)

	clearPublishEnv(t)
	t.Setenv("SUMMA42_COPILOT_PATH", "")
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", "")
	t.Setenv("SUMMA42_VALIDATION_USER", "")

	_, _, worker, _, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "alpha", true)
	if err != nil {
		t.Fatalf("manifestArgsForProject(alpha): %v", err)
	}
	worker = append(worker, "--project-id="+string(alpha.ID))

	attempts := func() (alphaN, freeN int) {
		return taskAttemptCount(t, f, taskAlpha1.ID) + taskAttemptCount(t, f, taskAlpha2.ID), taskAttemptCount(t, f, taskFree.ID)
	}
	if err := runWorker(context.Background(), worker); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if a, p := attempts(); a != 1 || p != 0 {
		t.Fatalf("after first pass: alpha attempts %d, project-less %d; want 1, 0", a, p)
	}
	if err := runWorker(context.Background(), worker); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if a, p := attempts(); a != 1 || p != 1 {
		t.Fatalf("after second pass: alpha attempts %d, project-less %d; want 1, 1 (the cursor must carry over, so project-less work gets its turn)", a, p)
	}
}

// F61: the recover stage cancels the waiting fan-out children of ended work,
// inside the pass's own Project only.
func TestPipelineRecoverRetiresEndedFanOutChildren(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	parents := []domain.Task{addProjectTriageTask(t, f, alpha, 50), addProjectTriageTask(t, f, beta, 90)}
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	var children []domain.ID
	for _, parent := range parents {
		child, err := execSvc.CreateChildTask(ctx, parent.ID, execution.TaskRequest{
			Objective: "part", AcceptanceCriteria: []string{"done"}, IdempotencyKey: "fanout:" + string(parent.ID) + ":0:0123456789abcdef",
		})
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child.ID)
	}
	recoverBeta := func() {
		t.Helper()
		if err := recoverExpiredLeases(ctx, []string{"--project-id=" + string(beta.ID)}); err != nil {
			t.Fatal(err)
		}
	}
	setParents := func(value domain.TaskState) {
		t.Helper()
		if _, err := store.DB().ExecContext(ctx, `UPDATE tasks SET state = ? WHERE task_id IN (?, ?)`, value, parents[0].ID, parents[1].ID); err != nil {
			t.Fatal(err)
		}
	}
	setParents(domain.TaskExecuting)
	recoverBeta()
	if got := taskState(t, f, children[1]); got != string(domain.TaskEligible) {
		t.Fatalf("child of a running parent is %s", got)
	}
	setParents(domain.TaskBlocked)
	recoverBeta()
	if got := taskState(t, f, children[1]); got != string(domain.TaskCancelled) {
		t.Fatalf("beta child is %s, want CANCELLED", got)
	}
	if got := taskState(t, f, children[0]); got != string(domain.TaskEligible) {
		t.Fatalf("alpha child is %s: beta's pass must not touch it", got)
	}
}
