package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/workflow"
)

func TestBoardCommandPrintsColumnsAndFiltersByProject(t *testing.T) {
	home, cfg := emergencyCollective(t)
	ctx := context.Background()
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()

	clk := clock.System{}
	purposes := purpose.New(store, clk)
	missionID, err := purposes.CreateMission(ctx, "Board CLI mission")
	if err != nil {
		t.Fatal(err)
	}
	evStore, err := evidence.New(store, cfg.EvidencePath, clk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-daas', 'envelope_collective_root', 10, ?)`,
		domain.FormatTime(time.Now()),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO projects(project_id, slug, name, state, envelope_id, manifest_sha256, autonomy_step, created_at, updated_at)
		 VALUES ('proj-daas', 'daas', 'DaaS', 'ACTIVE', 'env-daas', '', 'A1', ?, ?)`,
		domain.FormatTime(time.Now()), domain.FormatTime(time.Now()),
	); err != nil {
		t.Fatal(err)
	}

	b := board.NewService(store, clk, purposes, evStore)
	c1, _, err := b.SyncItem(ctx, board.Item{
		MissionID: missionID, ProjectID: project.DefaultProjectID, Source: "github", SourceID: "SofiaFlux/summa42#1", RevisionID: "r1",
		Title: "Default card", Grant: workflow.Grant{Capabilities: []string{"github.issue.read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.MoveCard(ctx, board.MoveRequest{CardID: c1.ID, ToColumn: board.ColumnTriage, Actor: "system:triage", Reason: "triaging"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.SyncItem(ctx, board.Item{
		MissionID: missionID, ProjectID: "proj-daas", Source: "github", SourceID: "daas/api#2", RevisionID: "r1",
		Title: "DaaS card", Grant: workflow.Grant{Capabilities: []string{"github.issue.read"}},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := runCLIOutput(t, "board", "--home", home)
	if err != nil {
		t.Fatalf("summa42 board failed: %v\n%s", err, out)
	}
	for _, want := range []string{"INTAKE (1)", "TRIAGE (1)", "Default card", "DaaS card"} {
		if !strings.Contains(out, want) {
			t.Fatalf("board output missing %q:\n%s", want, out)
		}
	}

	filtered, err := runCLIOutput(t, "board", "--home", home, "--project", "daas", "--json")
	if err != nil {
		t.Fatalf("summa42 board --project daas --json failed: %v\n%s", err, filtered)
	}
	var payload struct {
		Total int          `json:"total"`
		Cards []board.Card `json:"cards"`
	}
	if err := json.Unmarshal([]byte(filtered), &payload); err != nil {
		t.Fatalf("decode board json: %v\n%s", err, filtered)
	}
	if payload.Total != 1 || len(payload.Cards) != 1 || payload.Cards[0].Title != "DaaS card" {
		t.Fatalf("unexpected filtered board json: %+v", payload)
	}

	if _, err := runCLIOutput(t, "board", "--home", home, "--project", "nonexistent"); err == nil {
		t.Fatal("expected error for unknown --project")
	}
}
