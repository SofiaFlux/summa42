//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	_, _, worker, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true)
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
