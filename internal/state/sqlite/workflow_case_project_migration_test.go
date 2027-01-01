package sqlite_test

import (
	"context"
	"os"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/SofiaFlux/summa42/internal/testutil"
)

// F50, decision 4: one row per way a case's Tasks can name its Project.
func TestBackfillUsesTaskProject(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenStore(t).DB()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const at = "2026-12-01T10:00:00Z"
	exec(`INSERT INTO missions(mission_id, statement, active, created_at) VALUES ('m', 'o', 0, ?)`, at)
	exec(`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES ('env_none', 1, ?)`, at)
	for _, p := range []string{"a", "b"} {
		exec(`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 1, ?)`, "env_"+p, at)
		exec(`INSERT INTO projects(project_id, slug, name, state, envelope_id, created_at, updated_at) VALUES (?, ?, ?, 'ACTIVE', ?, ?, ?)`, "project_"+p, p, p, "env_"+p, at, at)
		exec(`UPDATE resource_envelopes SET project_id = ? WHERE envelope_id = ?`, "project_"+p, "env_"+p)
	}
	task := func(work, envelope string, project any) {
		t.Helper()
		exec(`INSERT INTO tasks(task_id, purpose_kind, purpose_id, objective, idempotency_key, request_hash, state, resource_envelope_id, project_id, created_at, updated_at,
			acceptance_criteria_json, required_capabilities_json, required_enforcement, authority_ceiling_json)
			VALUES (?, 'MISSION', 'm', 'o', ?, 'h', 'ELIGIBLE', ?, ?, ?, ?, '[]', '[]', 'ENFORCED', '[]')`, "task-"+work, work, envelope, project, at, at)
	}
	workCase := func(id, current string, assessed ...string) {
		t.Helper()
		exec(`INSERT INTO workflow_cases(case_id, mission_id, source, object_id, revision_id, observation_evidence_id, initial_request_json, grant_json, state,
			current_work_id, next_work_json, completed_steps, max_steps, remaining_budget, progress_signature, created_at, updated_at)
			VALUES (?, 'm', 'github', ?, 'r', 'ev', '{}', '{}', 'ACTIVE', ?, '{}', 0, 3, 10, '', ?, ?)`, id, id, current, at, at)
		for _, work := range assessed {
			exec(`INSERT INTO workflow_assessments(assessment_id, case_id, work_id, request_json, result_json, created_at) VALUES (?, ?, ?, '{}', '{}', ?)`, "as-"+id+work, id, work, at)
		}
	}
	task("w-envelope", "env_a", nil)
	workCase("current work, envelope's Project", "w-envelope")
	task("w-own", "env_a", "project_b")
	workCase("Task's own Project wins over the envelope's", "w-own")
	task("w-done", "env_b", nil)
	workCase("assessed work only", "", "w-done")
	task("w-agree1", "env_a", nil)
	task("w-agree2", "env_a", nil)
	task("w-silent", "env_none", nil)
	workCase("several works, one Project", "w-agree1", "w-agree2", "w-silent")
	task("w-mix1", "env_a", nil)
	task("w-mix2", "env_b", nil)
	workCase("two Projects", "w-mix1", "w-mix2")
	workCase("no Task yet", "w-unmaterialized")
	task("w-nameless", "env_none", nil)
	workCase("Task without a Project", "w-nameless")

	provider, err := goose.NewProvider(goose.DialectSQLite3, db, os.DirFS("migrations"), goose.WithTableName("schema_migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 43); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"current work, envelope's Project":            "project_a",
		"Task's own Project wins over the envelope's": "project_b",
		"assessed work only":                          "project_b",
		"several works, one Project":                  "project_a",
		"two Projects":                                "project_default",
		"no Task yet":                                 "project_default",
		"Task without a Project":                      "project_default",
	} {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT project_id FROM workflow_cases WHERE case_id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: project_id = %q, want %q", id, got, want)
		}
	}
}
