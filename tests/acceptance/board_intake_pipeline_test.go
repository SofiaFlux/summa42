package acceptance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/executors"
	"github.com/SofiaFlux/summa42/internal/ghissue"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/ghtriage/fakemodel"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	"github.com/SofiaFlux/summa42/internal/testutil"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflow"
)

type fakePlanModel struct{}

func (fakePlanModel) Plan(context.Context, ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	return ghtriage.PlanOutput{
		Summary:      "Small fix",
		Steps:        []ghtriage.PlanStep{{Objective: "Edit main.go", DoneWhen: "Test passes for main.go"}},
		AllowedPaths: []string{"main.go"},
	}, nil
}

type fakePlanReviewModel struct {
	verdict string
	reason  string
}

func (m fakePlanReviewModel) ReviewPlan(context.Context, ghtriage.PlanReviewInput) (ghtriage.PlanReviewOutput, error) {
	return ghtriage.PlanReviewOutput{Verdict: m.verdict, Reason: m.reason}, nil
}

func TestBoardWiredToIntakeAndPipelineAcceptance(t *testing.T) {
	ctx := context.Background()
	clk := testutil.NewClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	root := t.TempDir()

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:        filepath.Join(root, "state.db"),
		EvidencePath:     filepath.Join(root, "evidence"),
		CollectiveID:     "collective-board",
		OwnerPrincipalID: "owner-board",
		Clock:            clk,
		PolicyEngine:     &mutablePolicy{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	if box.Board == nil {
		t.Fatal("Box.Board is nil")
	}

	nowStr := clk.Now().UTC().Format(time.RFC3339Nano)
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES ('env-board', 50, ?)`, nowStr,
	); err != nil {
		t.Fatal(err)
	}
	missionID, err := box.Purpose.CreateMission(ctx, "Issue #124 acceptance")
	if err != nil {
		t.Fatal(err)
	}

	// Prepare a minimal source git repo for grounded planning.
	srcRepo := filepath.Join(root, "repo")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = srcRepo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(srcRepo, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "init")
	baseSHA := runGit("rev-parse", "HEAD")

	// Fake GitHub server tracking read vs write HTTP calls (AC1 & AC4).
	var mu sync.Mutex
	issueTitle := "Fix bug in main"
	issueBody := "Please update main.go to fix nil handling"
	issueUpdated := "2026-11-30T12:00:00Z"
	writeCalls := 0
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			writeCalls++
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/SofiaFlux/summa42/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number": 10, "title": issueTitle, "body": issueBody, "state": "open",
					"updated_at": issueUpdated, "html_url": "https://github.com/SofiaFlux/summa42/issues/10",
					"user": map[string]any{"login": "maintainer1"},
					"labels": []map[string]any{
						{"name": "auto-implement"},
					},
				},
			})
		case "/repos/SofiaFlux/summa42/issues/10/comments":
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghSrv.Close()

	tokenFile := filepath.Join(root, "token")
	if err := os.WriteFile(tokenFile, []byte("ghs_fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	lister, err := ghissue.New(ghissue.Config{
		Repository: "SofiaFlux/summa42", BaseURL: ghSrv.URL, TokenFile: tokenFile,
		Maintainers: []string{"maintainer1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := box.WorkflowCases()
	obsCfg := ghissue.ObserveConfig{
		MissionID:          missionID,
		Repository:         "SofiaFlux/summa42",
		Maintainers:        []string{"maintainer1"},
		Grant:              workflow.Grant{Capabilities: []string{"github.issue.read", "github.issue.triage"}, Actions: []string{"github.issue.read"}},
		WorkCapabilities:   []string{"github.issue.triage"},
		ResourceEnvelopeID: "env-board",
		MaxSteps:           8,
		RemainingBudget:    10,
		AutoGrantLabel:     "auto-implement",
	}

	// AC1: first observe creates 1 card in INTAKE; second read of same revision creates no duplicate.
	if _, err := ghissue.ObserveOnce(ctx, lister, cases, box.Execution, box.Evidence, obsCfg); err != nil {
		t.Fatal(err)
	}
	cards, err := box.Board.ListCards(ctx, missionID, "")
	if err != nil || len(cards) != 1 || cards[0].Column != board.ColumnIntake || cards[0].ProjectID != project.DefaultProjectID {
		t.Fatalf("after first observe cards = %+v (%v), want 1 card in INTAKE", cards, err)
	}
	if _, err := ghissue.ObserveOnce(ctx, lister, cases, box.Execution, box.Evidence, obsCfg); err != nil {
		t.Fatal(err)
	}
	if cards2, err := box.Board.ListCards(ctx, missionID, ""); err != nil || len(cards2) != 1 {
		t.Fatalf("second poll created duplicate cards: %+v (%v)", cards2, err)
	}

	// AC1: new revision updates existing card without creating another card.
	mu.Lock()
	issueTitle = "Fix bug in main (updated)"
	issueUpdated = "2026-11-30T12:05:00Z"
	mu.Unlock()
	if _, err := ghissue.ObserveOnce(ctx, lister, cases, box.Execution, box.Evidence, obsCfg); err != nil {
		t.Fatal(err)
	}
	cards, err = box.Board.ListCards(ctx, missionID, "")
	if err != nil || len(cards) != 1 || cards[0].Title != "Fix bug in main (updated)" || cards[0].RevisionID != "2026-11-30T12:05:00Z" {
		t.Fatalf("after revision update cards = %+v (%v)", cards, err)
	}
	cardID := cards[0].ID

	// AC3: moving a card to IN_PROGRESS without mission or grant capability fails.
	if _, _, err := box.Board.SyncItem(ctx, board.Item{Source: "github", SourceID: "x#1", RevisionID: "r1"}); err == nil {
		t.Fatal("expected SyncItem without mission to fail")
	}
	noCapCard, _, err := box.Board.SyncItem(ctx, board.Item{
		MissionID: missionID, Source: "github", SourceID: "SofiaFlux/summa42#99", RevisionID: "r1",
		RequiredCapabilities: []string{"workspace.repo.write"},
		Grant:                workflow.Grant{Capabilities: []string{"github.issue.read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.Board.MoveCard(ctx, board.MoveRequest{CardID: noCapCard.ID, ToColumn: board.ColumnTriage, Actor: "t", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.Board.MoveCard(ctx, board.MoveRequest{CardID: noCapCard.ID, ToColumn: board.ColumnReady, Actor: "t", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.Board.MoveCard(ctx, board.MoveRequest{CardID: noCapCard.ID, ToColumn: board.ColumnInProgress, Actor: "t", Reason: "t"}); err == nil {
		t.Fatal("expected MoveCard to IN_PROGRESS without capability grant to fail")
	}

	// Drive real pipeline stages (Triage -> Planner -> PlanReview ACCEPT -> IN_PROGRESS)
	triageExec := ghtriage.NewExecutor(box.Evidence, &fakemodel.Fake{
		Scripted: []ghtriage.Stage2Output{{
			IsActionable:  true,
			Scope:         ghtriage.ScopeSmall,
			SuggestedType: ghtriage.SuggestedTypeBug,
			Rationale:     "clear bug fix in main.go",
		}},
	})
	driver := ghtriage.NewDriver(cases, box.Execution, box.Verification, box.RunManifests, box.Evidence, clk)
	caseList, err := cases.ListByObject(ctx, missionID, ghtriage.SourceGitHub, "github:SofiaFlux/summa42#10")
	if err != nil || len(caseList) != 2 {
		t.Fatalf("ListByObject got %d (%v), want 2 revisions", len(caseList), err)
	}
	var latestCase = caseList[0]
	for _, c := range caseList {
		if c.RevisionID == "2026-11-30T12:05:00Z" {
			latestCase = c
			break
		}
	}
	tk, found, err := box.Execution.FindByIdempotencyKey(ctx, string(latestCase.CurrentWorkID))
	if err != nil || !found {
		t.Fatalf("FindByIdempotencyKey(%s): found=%v err=%v", latestCase.CurrentWorkID, found, err)
	}
	att, err := box.Execution.StartAttempt(ctx, tk.ID, ghtriage.ExecutorKind, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	execRes, err := triageExec.Start(ctx, executors.AttemptEnvelope{
		TaskID:              tk.ID,
		AttemptID:           att.ID,
		Objective:           tk.Objective,
		PayloadJSON:         tk.PayloadJSON,
		AcceptanceCriteria:  tk.AcceptanceCriteria,
		VisibleCapabilities: tk.RequiredCapabilities,
		ResourceEnvelopeID:  tk.ResourceEnvelopeID,
	})
	if err != nil {
		t.Fatal(err)
	}
	decObj, err := box.Evidence.Put(ctx, strings.NewReader(execRes.Evidence[0].Content), evidence.Metadata{
		MediaType: "text/plain", Kind: ghtriage.KindDecision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Verification.CompleteAttempt(ctx, att.ID, verification.CompletionManifest{
		EvidenceIDs: []domain.ID{decObj.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.Tick(ctx, missionID); err != nil {
		t.Fatal(err)
	}

	// Planner advances READY -> PlanReviewWorkKind; PlanReview ACCEPT moves card to IN_PROGRESS with evidence IDs (AC2).
	planner := ghtriage.NewPlanner(cases, box.Execution, box.Verification, box.Evidence, fakePlanModel{})
	if err := planner.SetGrounding(ghtriage.GroundingConfig{
		Source:             repoworkspace.Config{LocalPath: srcRepo, Repository: "SofiaFlux/summa42", Commit: baseSHA, Paths: []string{"main.go"}},
		AllowedPaths:       []string{"main.go"},
		ValidationCommands: [][]string{{"go", "version"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.Tick(ctx, missionID); err != nil {
		t.Fatal(err)
	}
	planReviewer := ghtriage.NewPlanReviewer(cases, box.Execution, box.Verification, box.Evidence, fakePlanReviewModel{verdict: "ACCEPT", reason: "grounded"})
	if _, err := planReviewer.Tick(ctx, missionID); err != nil {
		t.Fatal(err)
	}

	card, err := box.Board.GetCard(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	if card.Column != board.ColumnInProgress {
		t.Fatalf("after PlanReview ACCEPT card column = %s, want IN_PROGRESS", card.Column)
	}

	// AC2: every move recorded actor, from/to column, reason, and evidence IDs.
	moves, err := box.Board.ListMoves(ctx, cardID)
	if err != nil || len(moves) < 3 {
		t.Fatalf("expected recorded moves >= 3, got %d (%v)", len(moves), err)
	}
	lastMove := moves[len(moves)-1]
	if lastMove.ToColumn != board.ColumnInProgress || lastMove.Actor == "" || lastMove.Reason == "" || len(lastMove.EvidenceIDs) == 0 {
		t.Fatalf("lastMove missing required fields: %+v", lastMove)
	}

	// AC4: no external write calls and no prepared external operations from card moves.
	mu.Lock()
	wc := writeCalls
	mu.Unlock()
	if wc != 0 {
		t.Fatalf("GitHub server received %d write calls during intake/board moves", wc)
	}
	var opCount int
	if err := box.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM external_operations`).Scan(&opCount); err != nil || opCount != 0 {
		t.Fatalf("external_operations count = %d (%v), want 0", opCount, err)
	}

	// AC5: OwnerSummary matches board state including Held/Blocked card.
	evObj, err := box.Evidence.Put(ctx, strings.NewReader(`{"held":true}`), evidence.Metadata{MediaType: "application/json", Kind: "TEST"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.Board.MoveCard(ctx, board.MoveRequest{
		CardID: noCapCard.ID, ToColumn: board.ColumnHeld, Actor: "system:test", Reason: "missing write grant", EvidenceIDs: []domain.ID{evObj.ID},
	}); err != nil {
		t.Fatal(err)
	}
	summary, err := box.Board.OwnerSummary(ctx, missionID)
	if err != nil {
		t.Fatal(err)
	}
	if summary.TotalCards != 2 || summary.ColumnCounts[board.ColumnInProgress] != 1 || summary.ColumnCounts[board.ColumnHeld] != 1 || len(summary.HeldCards) != 1 || summary.HeldCards[0].Reason != "missing write grant" {
		t.Fatalf("OwnerSummary mismatch: %+v", summary)
	}

	// AC6: second source via Connector without changing the board model.
	adoItem, err := board.NewFakeADOConnector("https://dev.azure.com/org").ToItem(missionID, map[string]any{
		"work_item_id": 42, "rev": 1, "title": "ADO work item", "description": "from ADO",
	})
	if err != nil {
		t.Fatal(err)
	}
	adoCard, created, err := box.Board.SyncItem(ctx, adoItem)
	if err != nil || !created || adoCard.Source != "azure_devops" {
		t.Fatalf("SyncItem ADO = %+v created=%v err=%v", adoCard, created, err)
	}
}
