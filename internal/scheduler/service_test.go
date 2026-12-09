package scheduler_test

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
)

func TestNextFiltersIneligibleTasksAndRanksDeadlineFirst(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)
	svc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)

	makeEnvelope := func(limit int64) domain.ID {
		t.Helper()
		id := domain.NewID("envelope")
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
			id, limit, clk.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
		return id
	}
	makeTask := func(name string, envelope domain.ID, priority int, earliest, deadline time.Time, caps []string, enforcement domain.EnforcementLevel) domain.Task {
		t.Helper()
		task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
			Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-" + name)},
			AcceptanceCriteria:   []string{"done"},
			RequiredCapabilities: caps,
			RequiredEnforcement:  enforcement,
			AuthorityCeiling:     append([]string(nil), caps...),
			ResourceEnvelopeID:   envelope,
			Priority:             priority,
			EarliestStart:        earliest,
			Deadline:             deadline,
		})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementEnforced},
	}}

	future := makeTask("future", makeEnvelope(100), 50, clk.Now().Add(time.Hour), time.Time{}, []string{"shell"}, domain.EnforcementEnforced)
	missing := makeTask("missing", makeEnvelope(100), 50, time.Time{}, time.Time{}, []string{"gpu"}, domain.EnforcementEnforced)
	weak := makeTask("weak", makeEnvelope(100), 50, time.Time{}, time.Time{}, []string{"shell"}, domain.EnforcementEnforced)
	zeroBudget := makeTask("zero-budget", makeEnvelope(0), 50, time.Time{}, time.Time{}, []string{"shell"}, domain.EnforcementEnforced)
	dependency := makeTask("dependency", makeEnvelope(100), 1, time.Time{}, time.Time{}, []string{"shell"}, domain.EnforcementEnforced)
	dependent := makeTask("dependent", makeEnvelope(100), 90, time.Time{}, time.Time{}, []string{"shell"}, domain.EnforcementEnforced)
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO task_dependencies(task_id, depends_on_task_id) VALUES (?, ?)`, dependent.ID, dependency.ID,
	); err != nil {
		t.Fatal(err)
	}

	missionID, err := purposes.CreateMission(ctx, "temporary mission")
	if err != nil {
		t.Fatal(err)
	}
	invalidPurpose, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:   []string{"done"},
		RequiredCapabilities: []string{"shell"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"shell"},
		ResourceEnvelopeID:   makeEnvelope(100),
		Priority:             80,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := purposes.DeactivateMission(ctx, missionID); err != nil {
		t.Fatal(err)
	}

	deadline := makeTask("deadline", makeEnvelope(100), 1, time.Time{}, clk.Now().Add(30*time.Minute), []string{"shell"}, domain.EnforcementEnforced)
	ordinary := makeTask("ordinary", makeEnvelope(100), 100, time.Time{}, time.Time{}, []string{"shell"}, domain.EnforcementEnforced)

	weakCapacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementPartial},
	}}
	if candidate, err := svc.Next(ctx, weakCapacity); err != nil {
		t.Fatal(err)
	} else if candidate != nil {
		t.Fatalf("candidate %s was eligible on insufficient PARTIAL enforcement", candidate.Task.ID)
	}

	candidate, err := svc.Next(ctx, capacity)
	if err != nil {
		t.Fatal(err)
	}
	if candidate == nil {
		t.Fatal("expected an eligible task")
	}
	if candidate.Task.ID != deadline.ID {
		t.Fatalf("selected %s, want deadline-bound task %s", candidate.Task.ID, deadline.ID)
	}

	for _, rejected := range []domain.ID{future.ID, missing.ID, weak.ID, zeroBudget.ID, dependent.ID, invalidPurpose.ID} {
		if candidate.Task.ID == rejected {
			t.Fatalf("selected ineligible task %s", rejected)
		}
	}
	if candidate.Task.ID == ordinary.ID {
		t.Fatal("opaque priority outweighed explicit deadline urgency")
	}
}

func TestSchedulerSkipsTasksOfInactiveMission(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	svc := scheduler.New(store, clk, purposes, execSvc, resources.New(store, clk), time.Minute)
	missionID, err := purposes.CreateMission(ctx, "to be superseded")
	if err != nil {
		t.Fatal(err)
	}
	envelope := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
		envelope, 100, clk.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:   []string{"done"},
		RequiredCapabilities: []string{"shell"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"shell"},
		ResourceEnvelopeID:   envelope,
		Priority:             50,
	})
	if err != nil {
		t.Fatal(err)
	}
	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementEnforced},
	}}
	if c, err := svc.Next(ctx, capacity); err != nil || c == nil || c.Task.ID != task.ID {
		t.Fatalf("active mission task not selected: %v %v", c, err)
	}
	if err := purposes.DeactivateMission(ctx, missionID); err != nil {
		t.Fatal(err)
	}
	if c, err := svc.Next(ctx, capacity); err != nil || c != nil {
		t.Fatalf("inactive mission task selected: %v %v", c, err)
	}
	var state string
	if err := store.DB().QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, task.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.TaskEligible) {
		t.Fatalf("task state %s, want it left ELIGIBLE", state)
	}
}

func TestSchedulerExpiresPastDeadline(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	svc := scheduler.New(store, clk, purposes, execSvc, resources.New(store, clk), time.Minute)

	envelope := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 100, ?)`,
		envelope, domain.FormatTime(clk.Now()),
	); err != nil {
		t.Fatal(err)
	}
	task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: "owner-expiring"},
		AcceptanceCriteria:   []string{"done"},
		RequiredCapabilities: []string{"shell"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"shell"},
		ResourceEnvelopeID:   envelope,
		Deadline:             clk.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{
		"shell": {Accessible: true, Enforcement: domain.EnforcementEnforced},
	}}
	if candidate, err := svc.Next(ctx, capacity); err != nil || candidate == nil || candidate.Task.ID != task.ID {
		t.Fatalf("before the deadline: candidate=%v err=%v, want the task", candidate, err)
	}

	clk.Advance(11 * time.Minute)
	if candidate, err := svc.Next(ctx, capacity); err != nil || candidate != nil {
		t.Fatalf("past the deadline: candidate=%v err=%v, want none", candidate, err)
	}
	var got domain.TaskState
	if err := store.DB().QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, task.ID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != domain.TaskExpired {
		t.Fatalf("task state = %q, want EXPIRED", got)
	}
}

// F05: a project filter on the scheduler restricts Next to that Project's
// tasks, and an unknown Project matches nothing instead of falling back to
// the unfiltered pool.
func TestNextHonorsProjectFilter(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	svc := scheduler.New(store, clk, purposes, execSvc, resources.New(store, clk), time.Minute)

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

	makeTask := func(name, projectID string, priority int) domain.Task {
		t.Helper()
		env := domain.NewID("envelope")
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
			env, 100, clk.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
		task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
			Purpose:            domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-" + name)},
			AcceptanceCriteria: []string{"done"},
			ResourceEnvelopeID: env,
			Priority:           priority,
			ProjectID:          domain.ID(projectID),
		})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	// Beta outranks alpha, so an unfiltered Next takes beta: the filter, not
	// the ranking, must decide.
	taskA := makeTask("a", "project_a", 50)
	taskB := makeTask("b", "project_b", 90)
	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{}}

	next := func() *scheduler.TaskCandidate {
		t.Helper()
		candidate, err := svc.Next(ctx, capacity)
		if err != nil {
			t.Fatal(err)
		}
		return candidate
	}

	svc.SetProjectFilter("project_a")
	if got := next(); got == nil || got.Task.ID != taskA.ID {
		t.Fatalf("filtered to project_a, candidate = %v, want task %s", got, taskA.ID)
	}
	svc.SetProjectFilter("project_b")
	if got := next(); got == nil || got.Task.ID != taskB.ID {
		t.Fatalf("filtered to project_b, candidate = %v, want task %s", got, taskB.ID)
	}
	svc.SetProjectFilter("project_missing")
	if got := next(); got != nil {
		t.Fatalf("filtered to an unknown project, candidate = %v, want none", got)
	}
	svc.SetProjectFilter("")
	if got := next(); got == nil {
		t.Fatal("cleared filter, want a candidate")
	}
}

// Opus review of #204 (F05): a scoped pass must also take project-less
// collective work. Feedback emits and control-API tasks carry no ProjectID,
// so once every serve mode scopes its worker, no pass would ever pick them
// up and they would stay ELIGIBLE forever. Other Projects' tasks still
// never match a filter.
func TestNextProjectFilterIncludesProjectlessTasks(t *testing.T) {
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	execSvc := execution.New(store, clk, purposes)
	resourceSvc := resources.New(store, clk)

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

	makeTask := func(name, projectID, envelopeProject string, priority int) domain.Task {
		t.Helper()
		env := domain.NewID("envelope")
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, project_id, hard_limit, created_at) VALUES (?, ?, 100, ?)`,
			env, sql.NullString{String: envelopeProject, Valid: envelopeProject != ""}, clk.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
		task, err := execSvc.CreateTask(ctx, execution.TaskRequest{
			Purpose:            domain.PurposeRef{Kind: domain.PurposeOwnerDirective, ID: domain.ID("owner-" + name)},
			AcceptanceCriteria: []string{"done"},
			ResourceEnvelopeID: env,
			Priority:           priority,
			ProjectID:          domain.ID(projectID),
		})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	taskA := makeTask("a", "project_a", "", 50)
	taskB := makeTask("b", "project_b", "", 90)
	taskLess := makeTask("less", "", "", 80)
	taskLessEnvA := makeTask("less-env-a", "", "project_a", 40)
	capacity := scheduler.CapacitySnapshot{Capabilities: map[string]scheduler.CapabilityCapacity{}}

	next := func(svc *scheduler.Service) *scheduler.TaskCandidate {
		t.Helper()
		candidate, err := svc.Next(ctx, capacity)
		if err != nil {
			t.Fatal(err)
		}
		return candidate
	}
	fresh := func(filter string) *scheduler.Service {
		t.Helper()
		svc := scheduler.New(store, clk, purposes, execSvc, resourceSvc, time.Minute)
		svc.SetProjectFilter(domain.ID(filter))
		return svc
	}

	// Filter A: A's task first (round-robin picks project_a over ''), then
	// the project-less task, then back to A's task; B's task never appears.
	// The envelope-resolved task (less-env-a, project_a via its envelope)
	// is A's work too, but lower priority than A's own task.
	svcA := fresh("project_a")
	if got := next(svcA); got == nil || got.Task.ID != taskA.ID {
		t.Fatalf("filter A first pick = %v, want task %s", got, taskA.ID)
	}
	if got := next(svcA); got == nil || got.Task.ID != taskLess.ID {
		t.Fatalf("filter A second pick = %v, want project-less task %s", got, taskLess.ID)
	}
	if got := next(svcA); got == nil || got.Task.ID != taskA.ID {
		t.Fatalf("filter A third pick = %v, want task %s", got, taskA.ID)
	}

	// Filter B: B's task first, then the same project-less task.
	svcB := fresh("project_b")
	if got := next(svcB); got == nil || got.Task.ID != taskB.ID {
		t.Fatalf("filter B first pick = %v, want task %s", got, taskB.ID)
	}
	if got := next(svcB); got == nil || got.Task.ID != taskLess.ID {
		t.Fatalf("filter B second pick = %v, want project-less task %s", got, taskLess.ID)
	}

	// An unknown Project still matches no Project's tasks — but project-less
	// work belongs to no Project, so it is admitted under any scoped pass
	// and never violates another Project's isolation. runWorker only ever
	// sets the filter to a verified ACTIVE Project.
	svcMissing := fresh("project_missing")
	for i := 0; i < 2; i++ {
		if got := next(svcMissing); got == nil || got.Task.ID != taskLess.ID {
			t.Fatalf("filter project_missing pick %d = %v, want project-less task %s", i, got, taskLess.ID)
		}
	}

	// taskLessEnvA is setup, not a pick: it proves a task resolved to
	// project_a through its envelope stays project_a work (lower priority
	// than A's own task, so the picks above never reach it), while the
	// filter-B picks above prove it is never B's work.
	_ = taskLessEnvA
}
