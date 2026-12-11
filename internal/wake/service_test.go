package wake_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/scheduler"
	"github.com/SofiaFlux/summa42/internal/testutil"
	"github.com/SofiaFlux/summa42/internal/wake"
)

type staleCounter int

func (c staleCounter) StaleCapabilityAssessments(context.Context) (int, error) { return int(c), nil }

func TestDurableWakeupsSurviveServiceRestartAndFireOnce(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC))

	first := wake.New(store, clk, nil)
	dueAt := clk.Now().Add(5 * time.Minute)
	created, err := first.Schedule(ctx, wake.KindTaskReevaluation, "", dueAt)
	if err != nil {
		t.Fatal(err)
	}

	restarted := wake.New(store, clk, nil)
	next, err := restarted.NextDeadline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next == nil || !next.Equal(dueAt) {
		t.Fatalf("next deadline = %v, want %v", next, dueAt)
	}

	clk.Advance(5 * time.Minute)
	due, err := restarted.Due(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != created.ID {
		t.Fatalf("due = %#v, want wakeup %s", due, created.ID)
	}
	if err := restarted.Acknowledge(ctx, created.ID); err != nil {
		t.Fatal(err)
	}

	again, err := restarted.Due(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("wakeup fired more than once after acknowledgement: %#v", again)
	}
	if next, err := restarted.NextDeadline(ctx); err != nil {
		t.Fatal(err)
	} else if next != nil {
		t.Fatalf("next deadline after firing = %v, want nil", next)
	}
}

func TestRecoverExpiredLeasesRevokesAuthorityAndMakesTaskSchedulableAgain(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc)

	envelopeID := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 100, ?)`,
		envelopeID, clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: "owner-retry"},
		AcceptanceCriteria:   []string{"done"},
		RequiredCapabilities: []string{"shell"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"shell"},
		ResourceEnvelopeID:   envelopeID,
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := execSvc.StartAttempt(ctx, task.ID, "shell", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(2 * time.Minute)

	recovered, err := wakeSvc.RecoverExpiredLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1", recovered)
	}

	var leaseState domain.LeaseState
	var attemptState domain.AttemptState
	if err := store.DB().QueryRowContext(ctx,
		`SELECT lease_state, state FROM attempts WHERE attempt_id = ?`, attempt.ID,
	).Scan(&leaseState, &attemptState); err != nil {
		t.Fatal(err)
	}
	if leaseState != domain.LeaseExpired || attemptState != domain.AttemptExpired {
		t.Fatalf("attempt after recovery = lease %s state %s", leaseState, attemptState)
	}

	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementEnforced},
	}}
	candidate, err := schedulerSvc.Next(ctx, capacity)
	if err != nil {
		t.Fatal(err)
	}
	if candidate == nil || candidate.Task.ID != task.ID {
		t.Fatalf("candidate after expiry recovery = %#v, want task %s", candidate, task.ID)
	}
	replacement, err := schedulerSvc.Lease(ctx, task.ID, "shell")
	if err != nil {
		t.Fatal(err)
	}
	if replacement.FenceGeneration <= attempt.FenceGeneration {
		t.Fatalf("replacement fence = %d, stale fence = %d", replacement.FenceGeneration, attempt.FenceGeneration)
	}
}

func TestStrategicPulseKeepsEmptyCollectiveDormantAndSchedulesOneNextPulse(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 11, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc)
	interval := 15 * time.Minute

	result, err := wakeSvc.StrategicPulse(ctx, scheduler.CapacitySnapshot{}, interval)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Dormant || result.AuthorizedWork || result.BlockedTasks != 0 || result.DueObligations != 0 || result.KnownUnknowns != 0 {
		t.Fatalf("empty Collective should remain dormant, got %#v", result)
	}
	if !result.NextPulseAt.Equal(clk.Now().Add(interval)) {
		t.Fatalf("next pulse = %v, want %v", result.NextPulseAt, clk.Now().Add(interval))
	}

	if _, err := wakeSvc.StrategicPulse(ctx, scheduler.CapacitySnapshot{}, interval); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM scheduled_wakeups WHERE kind = ? AND state = 'PENDING'`, wake.KindStrategicPulse,
	).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending strategic pulses = %d, want exactly 1", pending)
	}
}

func TestStrategicPulseSeesBlockedWorkAsMeaningfulSignal(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc)

	envelopeID := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 100, ?)`,
		envelopeID, clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: "owner-blocked"},
		AcceptanceCriteria:   []string{"done"},
		RequiredCapabilities: []string{"shell"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"shell"},
		ResourceEnvelopeID:   envelopeID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE tasks SET state = ? WHERE task_id = ?`, domain.TaskBlocked, task.ID,
	); err != nil {
		t.Fatal(err)
	}

	result, err := wakeSvc.StrategicPulse(ctx, scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementEnforced},
	}}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if result.Dormant {
		t.Fatal("blocked work should wake Strategic Pulse orientation")
	}
	if result.BlockedTasks != 1 {
		t.Fatalf("blocked tasks = %d, want 1", result.BlockedTasks)
	}
	if result.AuthorizedWork {
		t.Fatal("BLOCKED work must not be reported as directly schedulable authorized work")
	}
}

func TestStrategicPulseConsumesCapabilityFreshnessSignal(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 13, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc, staleCounter(2))

	result, err := wakeSvc.StrategicPulse(ctx, scheduler.CapacitySnapshot{}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if result.StaleCapabilityAssessments != 2 {
		t.Fatalf("stale capability assessments = %d, want 2", result.StaleCapabilityAssessments)
	}
	if result.Dormant {
		t.Fatal("stale capability assessments are a meaningful orientation signal")
	}
}

// Opus review of #204 (F05): startup recovery ran across the whole store, so
// a scoped pass could expire and requeue another Project's attempt. Scoped
// recovery must touch only its own Project's leases plus project-less work —
// the same scope a project-filtered worker leases.
func TestRecoverExpiredLeasesForProjectScopesToProjectAndProjectless(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc)

	makeProject := func(id, slug string) {
		t.Helper()
		env := domain.ID("envelope_" + slug)
		now := clk.Now().UTC().Format(time.RFC3339Nano)
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
			env, 0, now,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO projects(project_id, slug, name, state, envelope_id, manifest_sha256, autonomy_step, created_at, updated_at)
			 VALUES (?, ?, ?, 'ACTIVE', ?, '', 'A1', ?, ?)`,
			id, slug, slug, env, now, now,
		); err != nil {
			t.Fatal(err)
		}
	}
	makeProject("project_a", "a")
	makeProject("project_b", "b")

	makeLeasedTask := func(name, projectID, envelopeProject string) (domain.Task, domain.Attempt) {
		t.Helper()
		env := domain.NewID("envelope")
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, project_id, hard_limit, created_at) VALUES (?, ?, 100, ?)`,
			env, sql.NullString{String: envelopeProject, Valid: envelopeProject != ""}, clk.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
			Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-" + name)},
			AcceptanceCriteria:   []string{"done"},
			RequiredCapabilities: []string{"shell"},
			RequiredEnforcement:  domain.EnforcementEnforced,
			AuthorityCeiling:     []string{"shell"},
			ResourceEnvelopeID:   env,
			ProjectID:            domain.ID(projectID),
		})
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := execSvc.StartAttempt(ctx, task.ID, "shell", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return task, attempt
	}
	taskA, attemptA := makeLeasedTask("a", "project_a", "")
	taskB, attemptB := makeLeasedTask("b", "project_b", "")
	taskLess, attemptLess := makeLeasedTask("less", "", "")
	taskLessEnv, attemptLessEnv := makeLeasedTask("less-env", "", "project_a")
	clk.Advance(2 * time.Minute)

	if _, err := wakeSvc.RecoverExpiredLeasesForProject(ctx, ""); err == nil {
		t.Fatal("RecoverExpiredLeasesForProject(\"\") must fail, not recover everything")
	}
	recovered, err := wakeSvc.RecoverExpiredLeasesForProject(ctx, "project_a")
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 3 {
		t.Fatalf("scoped recovery = %d, want 3 (project_a, project-less, envelope project_a)", recovered)
	}
	check := func(task domain.Task, attempt domain.Attempt, wantLease domain.LeaseState, wantTask domain.TaskState) {
		t.Helper()
		var leaseState domain.LeaseState
		var attemptState domain.AttemptState
		if err := store.DB().QueryRowContext(ctx,
			`SELECT lease_state, state FROM attempts WHERE attempt_id = ?`, attempt.ID,
		).Scan(&leaseState, &attemptState); err != nil {
			t.Fatal(err)
		}
		if leaseState != wantLease {
			t.Fatalf("task %s attempt lease = %s, want %s", task.ID, leaseState, wantLease)
		}
		var state domain.TaskState
		if err := store.DB().QueryRowContext(ctx,
			`SELECT state FROM tasks WHERE task_id = ?`, task.ID,
		).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != wantTask {
			t.Fatalf("task %s state = %s, want %s", task.ID, state, wantTask)
		}
	}
	check(taskA, attemptA, domain.LeaseExpired, domain.TaskEligible)
	check(taskLess, attemptLess, domain.LeaseExpired, domain.TaskEligible)
	check(taskLessEnv, attemptLessEnv, domain.LeaseExpired, domain.TaskEligible)
	check(taskB, attemptB, domain.LeaseActive, domain.TaskExecuting)

	recovered, err = wakeSvc.RecoverExpiredLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("unscoped recovery after scoped = %d, want 1 (project_b)", recovered)
	}
	check(taskB, attemptB, domain.LeaseExpired, domain.TaskEligible)
}

// Opus re-review of #204 (F05), thread 16: every serve mode recovers only
// its own Project's leases, so expired leases of Projects no pass serves
// — manifest-less, failed manifest verification, or a project_id with no
// Project row — were never recovered, and ensureArchiveSafeTx then refuses
// the archive while an ACTIVE lease remains. The coordinator's orphan
// sweep must recover exactly those leases: never a served Project's,
// never project-less work (every pass already recovers that).
func TestRecoverExpiredLeasesForUnservedRecoversOnlyUnserved(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	schedulerSvc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
	wakeSvc := wake.New(store, clk, schedulerSvc)

	makeProject := func(id, slug string) {
		t.Helper()
		env := domain.ID("envelope_" + slug)
		now := clk.Now().UTC().Format(time.RFC3339Nano)
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
			env, 0, now,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO projects(project_id, slug, name, state, envelope_id, manifest_sha256, autonomy_step, created_at, updated_at)
			 VALUES (?, ?, ?, 'ACTIVE', ?, '', 'A1', ?, ?)`,
			id, slug, slug, env, now, now,
		); err != nil {
			t.Fatal(err)
		}
	}
	makeProject("project_a", "a")
	makeProject("project_b", "b")

	makeLeasedTask := func(name, projectID, envelopeProject string) (domain.Task, domain.Attempt) {
		t.Helper()
		env := domain.NewID("envelope")
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, project_id, hard_limit, created_at) VALUES (?, ?, 100, ?)`,
			env, sql.NullString{String: envelopeProject, Valid: envelopeProject != ""}, clk.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
			Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-" + name)},
			AcceptanceCriteria:   []string{"done"},
			RequiredCapabilities: []string{"shell"},
			RequiredEnforcement:  domain.EnforcementEnforced,
			AuthorityCeiling:     []string{"shell"},
			ResourceEnvelopeID:   env,
			ProjectID:            domain.ID(projectID),
		})
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := execSvc.StartAttempt(ctx, task.ID, "shell", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return task, attempt
	}
	taskA, attemptA := makeLeasedTask("a", "project_a", "")
	taskB, attemptB := makeLeasedTask("b", "project_b", "")
	// A task whose project_id names no Project row cannot be built
	// here: tasks.project_id has a FOREIGN KEY and there is no project
	// deletion, so no current code path can dangle it. The sweep still
	// covers that case by construction (its query never joins
	// projects, so a dangling id is simply "not in served"); only the
	// reachable orphan — a Project no pass served — is pinned here.
	taskLess, attemptLess := makeLeasedTask("less", "", "")
	clk.Advance(2 * time.Minute)

	check := func(task domain.Task, attempt domain.Attempt, wantLease domain.LeaseState, wantTask domain.TaskState) {
		t.Helper()
		var leaseState domain.LeaseState
		var attemptState domain.AttemptState
		if err := store.DB().QueryRowContext(ctx,
			`SELECT lease_state, state FROM attempts WHERE attempt_id = ?`, attempt.ID,
		).Scan(&leaseState, &attemptState); err != nil {
			t.Fatal(err)
		}
		if leaseState != wantLease {
			t.Fatalf("task %s attempt lease = %s, want %s", task.ID, leaseState, wantLease)
		}
		var state domain.TaskState
		if err := store.DB().QueryRowContext(ctx,
			`SELECT state FROM tasks WHERE task_id = ?`, task.ID,
		).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != wantTask {
			t.Fatalf("task %s state = %s, want %s", task.ID, state, wantTask)
		}
	}

	recovered, err := wakeSvc.RecoverExpiredLeasesForUnserved(ctx, []domain.ID{"project_a"})
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("unserved recovery = %d, want 1 (project_b)", recovered)
	}
	check(taskA, attemptA, domain.LeaseActive, domain.TaskExecuting)
	check(taskLess, attemptLess, domain.LeaseActive, domain.TaskExecuting)
	check(taskB, attemptB, domain.LeaseExpired, domain.TaskEligible)

	// A second sweep finds nothing left for the unserved Projects.
	recovered, err = wakeSvc.RecoverExpiredLeasesForUnserved(ctx, []domain.ID{"project_a"})
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 0 {
		t.Fatalf("second unserved recovery = %d, want 0", recovered)
	}

	// The served Project's own scoped recovery still picks up its lease
	// plus the project-less one the sweep deliberately left alone.
	recovered, err = wakeSvc.RecoverExpiredLeasesForProject(ctx, "project_a")
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 2 {
		t.Fatalf("scoped recovery after sweep = %d, want 2 (project_a and project-less)", recovered)
	}
	check(taskA, attemptA, domain.LeaseExpired, domain.TaskEligible)
	check(taskLess, attemptLess, domain.LeaseExpired, domain.TaskEligible)
}
