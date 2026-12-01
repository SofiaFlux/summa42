package project_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/testutil"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

func setupInboxFixture(t *testing.T, slug string) (ctx context.Context, home string, missionID domain.ID, proj project.Project, cases *workflowcase.Service, execSvc *execution.Service, evStore *evidence.Store, boardSvc *board.Service) {
	t.Helper()
	ctx = context.Background()
	home = t.TempDir()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))

	evStore, err := evidence.New(store, t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	purp := purpose.New(store, clk)
	missionID, err = purp.CreateMission(ctx, "Local inbox mission")
	if err != nil {
		t.Fatal(err)
	}

	keysDir := filepath.Join(home, "keys")
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}
	owner, err := identity.CreateLocalEd25519(filepath.Join(keysDir, "owner.key"), "owner")
	if err != nil {
		t.Fatal(err)
	}
	cube, err := identity.CreateLocalEd25519(filepath.Join(keysDir, "cube.key"), "cube")
	if err != nil {
		t.Fatal(err)
	}
	rootKey, err := identity.CreateLocalEd25519(filepath.Join(keysDir, "root.key"), "root")
	if err != nil {
		t.Fatal(err)
	}
	initRes, err := bootstrap.New(store, clk).Init(ctx, bootstrap.InitRequest{
		Constitution:       []byte(bootstrap.DefaultConstitution),
		Owner:              owner,
		Cube:               cube,
		ConstitutionalRoot: rootKey,
	})
	if err != nil {
		t.Fatal(err)
	}

	projSvc := project.New(store, clk)
	cmd, err := project.NewCreateCommand(owner, initRes.CollectiveID, slug, slug, "create "+slug, clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	proj, err = projSvc.CreateSigned(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}

	boardSvc = board.NewService(store, clk, purp, evStore)
	cases = workflowcase.New(store, clk, purp).WithBoard(boardSvc)
	execSvc = execution.New(store, clk, purp, nil, nil, nil)
	return ctx, home, missionID, proj, cases, execSvc, evStore, boardSvc
}

func TestObserveInboxCreatesCardAndCaseFromMarkdownFile(t *testing.T) {
	ctx, home, missionID, proj, cases, execSvc, evStore, boardSvc := setupInboxFixture(t, "alpha")

	// Missing inbox directory is valid and produces zero items.
	emptyRes, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	})
	if err != nil {
		t.Fatalf("ObserveInbox on missing inbox dir failed: %v", err)
	}
	if emptyRes.Scanned != 0 || len(emptyRes.Ensured) != 0 {
		t.Fatalf("unexpected result on empty inbox: %+v", emptyRes)
	}

	inboxDir := project.InboxDir(home, proj.Slug)
	if err := os.MkdirAll(inboxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	taskFile := filepath.Join(inboxDir, "write-runbook.md")
	if err := os.WriteFile(taskFile, []byte("# Document backup restore steps\n\nPlease verify systemd restore instructions.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	})
	if err != nil {
		t.Fatalf("ObserveInbox failed: %v", err)
	}
	if res.Scanned != 1 || len(res.Ensured) != 1 || len(res.Materialized) != 1 || len(res.Cards) != 1 {
		t.Fatalf("unexpected ObserveInbox result: %+v", res)
	}

	cards, err := boardSvc.ListCardsByProject(ctx, proj.ID, "")
	if err != nil || len(cards) != 1 {
		t.Fatalf("ListCardsByProject = %+v (%v), want 1 card", cards, err)
	}
	if cards[0].Source != board.SourceLocalInbox || cards[0].SourceID != "alpha/write-runbook.md" ||
		cards[0].Column != board.ColumnIntake || cards[0].Title != "Document backup restore steps" {
		t.Fatalf("unexpected board card: %+v", cards[0])
	}

	caseList, err := cases.ListByObject(ctx, missionID, board.SourceLocalInbox, "local_inbox:alpha/write-runbook.md")
	if err != nil || len(caseList) != 1 {
		t.Fatalf("ListByObject = %+v (%v), want 1 case", caseList, err)
	}
	tk, found, err := execSvc.FindByIdempotencyKey(ctx, string(caseList[0].CurrentWorkID))
	if err != nil || !found || tk.ResourceEnvelopeID != proj.EnvelopeID {
		t.Fatalf("materialized task = (%+v, found=%v, err=%v), want envelope %s", tk, found, err, proj.EnvelopeID)
	}

	// Polling unchanged file must be an idempotent no-op.
	res2, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	})
	if err != nil {
		t.Fatalf("second ObserveInbox failed: %v", err)
	}
	if res2.Scanned != 1 || len(res2.Cards) != 1 {
		t.Fatalf("unexpected second ObserveInbox result: %+v", res2)
	}
	cards2, err := boardSvc.ListCardsByProject(ctx, proj.ID, "")
	if err != nil || len(cards2) != 1 {
		t.Fatalf("expected still 1 card after replay, got %d (%v)", len(cards2), err)
	}

	// Updating Markdown file creates a new revision and updates existing card without duplicating it.
	if err := os.WriteFile(taskFile, []byte("# Document backup restore steps (v2)\n\nInclude SHA verification.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	}); err != nil {
		t.Fatalf("third ObserveInbox (updated file) failed: %v", err)
	}
	cards3, err := boardSvc.ListCardsByProject(ctx, proj.ID, "")
	if err != nil || len(cards3) != 1 || cards3[0].Title != "Document backup restore steps (v2)" || cards3[0].RevisionID == cards[0].RevisionID {
		t.Fatalf("after update expected 1 updated card, got %+v (%v)", cards3, err)
	}
	casesUpdated, err := cases.ListByObject(ctx, missionID, board.SourceLocalInbox, "local_inbox:alpha/write-runbook.md")
	if err != nil || len(casesUpdated) != 2 {
		t.Fatalf("expected 2 case revisions after edit, got %d (%v)", len(casesUpdated), err)
	}
}

func TestObserveInboxIgnoresNonMarkdownAndRejectsSymlinks(t *testing.T) {
	ctx, home, missionID, proj, cases, execSvc, evStore, boardSvc := setupInboxFixture(t, "beta")

	inboxDir := project.InboxDir(home, proj.Slug)
	if err := os.MkdirAll(filepath.Join(inboxDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inboxDir, ".hidden.md"), []byte("# Hidden"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inboxDir, "notes.txt"), []byte("not markdown"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inboxDir, "real-task.md"), []byte("# Valid Task\n\nDetails.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	})
	if err != nil {
		t.Fatalf("ObserveInbox with ignored entries failed: %v", err)
	}
	if res.Scanned != 1 {
		t.Fatalf("Scanned = %d, want 1", res.Scanned)
	}

	secretTarget := filepath.Join(home, "outside-secret.txt")
	if err := os.WriteFile(secretTarget, []byte("# Leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretTarget, filepath.Join(inboxDir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := project.ObserveInbox(ctx, cases, execSvc, evStore, project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          missionID,
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
	}); err == nil {
		t.Fatal("expected ObserveInbox to reject symlink inside inbox")
	}
	cards, err := boardSvc.ListCardsByProject(ctx, proj.ID, "")
	if err != nil || len(cards) != 1 || cards[0].SourceID != "beta/real-task.md" {
		t.Fatalf("symlink should not produce a card; cards = %+v (%v)", cards, err)
	}
}
