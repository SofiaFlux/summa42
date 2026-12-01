//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
)

func TestRunInboxIntakeCreatesCardAndCaseFromCommand(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	proj := f.addProjectWithManifest(t, "inbox-proj", true)

	inboxDir := project.InboxDir(f.home, proj.Slug)
	if err := os.MkdirAll(inboxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inboxDir, "audit-logs.md"), []byte("# Audit rotation check\n\nCheck disk usage.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := runInboxIntake(ctx, []string{"--project", proj.Slug, "--once"}); err != nil {
		t.Fatalf("runInboxIntake failed: %v", err)
	}

	box, err := openGHIntakeBox(ctx, summa42runtime.Config{
		StatePath:        f.cfg.DatabasePath,
		EvidencePath:     f.cfg.EvidencePath,
		CollectiveID:     f.cfg.CollectiveID,
		OwnerPrincipalID: f.cfg.OwnerPrincipalID,
		PolicyEngine:     intakePolicy{},
	})
	if err != nil {
		t.Fatalf("openGHIntakeBox failed: %v", err)
	}
	defer box.Close()

	cards, err := box.Board.ListCardsByProject(ctx, proj.ID, board.ColumnIntake)
	if err != nil || len(cards) != 1 || cards[0].SourceID != "inbox-proj/audit-logs.md" || cards[0].Title != "Audit rotation check" {
		t.Fatalf("cards = %+v (%v), want 1 local_inbox card in INTAKE", cards, err)
	}
	mID, _, err := purpose.New(box.Store, clock.System{}).ActiveMission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	caseList, err := box.WorkflowCases().ListByObject(ctx, domain.ID(mID), board.SourceLocalInbox, "local_inbox:inbox-proj/audit-logs.md")
	if err != nil || len(caseList) != 1 {
		t.Fatalf("cases = %+v (%v), want 1 workflow case", caseList, err)
	}
}

func TestObserveProjectInboxOnceFastPathWithoutInboxDir(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	proj := f.addProjectWithManifest(t, "no-inbox-proj", true)

	if err := observeProjectInboxOnce(context.Background(), proj.Slug); err != nil {
		t.Fatalf("observeProjectInboxOnce on project without inbox/ dir failed: %v", err)
	}
}
