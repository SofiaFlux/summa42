package project

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/testutil"
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

func setupCollective(t *testing.T) (*Service, *purpose.Service, domain.ID, identity.Signer, clock.Clock) {
	t.Helper()
	store := testutil.OpenStore(t)
	clk := fixedClock{now: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	keyDir := t.TempDir()
	owner, err := identity.CreateLocalEd25519(filepath.Join(keyDir, "owner.key"), "owner")
	if err != nil {
		t.Fatal(err)
	}
	cube, err := identity.CreateLocalEd25519(filepath.Join(keyDir, "cube.key"), "cube")
	if err != nil {
		t.Fatal(err)
	}
	root, err := identity.CreateLocalEd25519(filepath.Join(keyDir, "root.key"), "root")
	if err != nil {
		t.Fatal(err)
	}
	initRes, err := bootstrap.New(store, clk).Init(context.Background(), bootstrap.InitRequest{
		Constitution:       []byte(bootstrap.DefaultConstitution),
		Owner:              owner,
		Cube:               cube,
		ConstitutionalRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(store, clk), purpose.New(store, clk), initRes.CollectiveID, owner, clk
}

func TestProjectCreateRequiresOwnerSignature(t *testing.T) {
	svc, _, collectiveID, owner, clk := setupCollective(t)
	ctx := context.Background()

	stranger, err := identity.CreateLocalEd25519(filepath.Join(t.TempDir(), "stranger.key"), "stranger")
	if err != nil {
		t.Fatal(err)
	}

	// Non-owner key must be rejected.
	badCmd, err := NewCreateCommand(stranger, collectiveID, "daas", "DaaS Product", "Initial DaaS project", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSigned(ctx, badCmd); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("stranger signature error = %v, want ErrUnauthorized", err)
	}

	// Tampered slug after signing must be rejected.
	validCmd, err := NewCreateCommand(owner, collectiveID, "daas", "DaaS Product", "Initial DaaS project", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	tampered := validCmd
	tampered.Slug = "other"
	if _, err := svc.CreateSigned(ctx, tampered); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("tampered slug error = %v, want ErrUnauthorized", err)
	}

	// Stale issued_at outside replay window must be rejected.
	staleCmd, err := NewCreateCommand(owner, collectiveID, "daas", "DaaS Product", "Stale create", clk.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSigned(ctx, staleCmd); !errors.Is(err, ErrExpired) {
		t.Fatalf("stale command error = %v, want ErrExpired", err)
	}

	// Valid Owner-signed command succeeds, seeds zero-limit child envelope under root, and records event.
	created, err := svc.CreateSigned(ctx, validCmd)
	if err != nil {
		t.Fatalf("CreateSigned failed: %v", err)
	}
	if created.Slug != "daas" || created.State != StateActive || created.EnvelopeID == "" {
		t.Fatalf("created project = %+v", created)
	}

	var hardLimit int64
	var parent, envProject string
	if err := svc.store.DB().QueryRowContext(ctx,
		`SELECT hard_limit, COALESCE(parent_envelope_id, ''), COALESCE(project_id, '') FROM resource_envelopes WHERE envelope_id = ?`,
		created.EnvelopeID,
	).Scan(&hardLimit, &parent, &envProject); err != nil {
		t.Fatal(err)
	}
	if hardLimit != 0 || parent != string(CollectiveRootEnvelopeID) || envProject != string(created.ID) {
		t.Fatalf("project envelope limit=%d parent=%q project_id=%q, want 0, %q, %q", hardLimit, parent, envProject, CollectiveRootEnvelopeID, created.ID)
	}

	// Replay of the exact same signed command must be refused.
	if _, err := svc.CreateSigned(ctx, validCmd); !errors.Is(err, ErrReplayed) {
		t.Fatalf("replayed command error = %v, want ErrReplayed", err)
	}
}

func TestTwoProjectsShareCollectiveActiveMissionWithIsolatedCasesAndBoard(t *testing.T) {
	svc, purposes, collectiveID, owner, clk := setupCollective(t)
	ctx := context.Background()

	daasCmd, err := NewCreateCommand(owner, collectiveID, "daas", "DaaS", "Launch DaaS", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	daas, err := svc.CreateSigned(ctx, daasCmd)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := svc.List(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("List = (%d, %v), want 2 projects (default + daas)", len(listed), err)
	}

	missionID, err := purposes.CreateMission(ctx, "Build technical infrastructure and DaaS product")
	if err != nil {
		t.Fatalf("CreateMission failed: %v", err)
	}

	const ts = "2026-11-27T12:00:00Z"
	for _, tc := range []struct {
		caseID, cardID, projectID, obj string
	}{
		{"case-default", "card-default", string(DefaultProjectID), "SofiaFlux/summa42#1"},
		{"case-daas", "card-daas", string(daas.ID), "daas/api#1"},
	} {
		if _, err := svc.store.DB().ExecContext(ctx, `
			INSERT INTO workflow_cases(case_id, project_id, mission_id, source, object_id, revision_id, observation_evidence_id,
				initial_request_json, grant_json, state, current_work_id, next_work_json, completed_steps, max_steps,
				remaining_budget, progress_signature, created_at, updated_at)
			VALUES (?, ?, ?, 'github', ?, 'r1', 'ev1', '{}', '{"Capabilities":["github.issue.read"],"Actions":null}', 'ACTIVE', 'w1', '{}', 0, 3, 10, 'sig', ?, ?)`,
			tc.caseID, tc.projectID, missionID, tc.obj, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.store.DB().ExecContext(ctx, `
			INSERT INTO board_cards(card_id, project_id, mission_id, source, source_id, revision_id, column_name, title, created_at, updated_at)
			VALUES (?, ?, ?, 'github', ?, 'r1', 'INTAKE', 'Card', ?, ?)`,
			tc.cardID, tc.projectID, missionID, tc.obj, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	var defaultCases, daasCases int
	_ = svc.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM workflow_cases WHERE project_id = ?`, DefaultProjectID).Scan(&defaultCases)
	_ = svc.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM workflow_cases WHERE project_id = ?`, daas.ID).Scan(&daasCases)
	if defaultCases != 1 || daasCases != 1 {
		t.Fatalf("case counts default=%d daas=%d, want 1 and 1", defaultCases, daasCases)
	}
}

// Opus review of #204 (F05): Get matches `project_id = ? OR slug = ?`, so a
// slug that equals another Project's id can resolve to the wrong Project.
// GetByID and GetBySlug must match exactly one column each.
func TestGetByIDAndGetBySlugResolveExactly(t *testing.T) {
	svc, _, _, _, clk := setupCollective(t)
	ctx := context.Background()
	now := clk.Now().UTC().Format(time.RFC3339Nano)
	insert := func(id, slug string) {
		t.Helper()
		if _, err := svc.store.DB().ExecContext(ctx,
			`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, 0, ?)`,
			"envelope_"+slug, now); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.store.DB().ExecContext(ctx,
			`INSERT INTO projects(project_id, slug, name, state, envelope_id, manifest_sha256, autonomy_step, created_at, updated_at)
			 VALUES (?, ?, ?, 'ACTIVE', ?, '', 'A1', ?, ?)`,
			id, slug, slug, "envelope_"+slug, now, now); err != nil {
			t.Fatal(err)
		}
	}
	// Seeded directly: CreateSigned derives the id from the slug
	// ("project_" + slug with "-" as "_"), so it cannot create a slug
	// containing "_". The lookup must still be exact for any stored rows.
	insert("project_alpha", "alpha")
	insert("project_beta", "project_alpha") // slug collides with alpha's id

	if got, err := svc.GetByID(ctx, "project_alpha"); err != nil || got.Slug != "alpha" {
		t.Fatalf("GetByID(project_alpha) = %+v, %v, want slug alpha", got, err)
	}
	if got, err := svc.GetBySlug(ctx, "project_alpha"); err != nil || got.ID != "project_beta" {
		t.Fatalf("GetBySlug(project_alpha) = %+v, %v, want id project_beta", got, err)
	}
	if got, err := svc.GetByID(ctx, "project_beta"); err != nil || got.Slug != "project_alpha" {
		t.Fatalf("GetByID(project_beta) = %+v, %v, want slug project_alpha", got, err)
	}
	if got, err := svc.GetBySlug(ctx, "alpha"); err != nil || got.ID != "project_alpha" {
		t.Fatalf("GetBySlug(alpha) = %+v, %v, want id project_alpha", got, err)
	}
	if got, err := svc.GetByID(ctx, "  project_alpha\t"); err != nil || got.Slug != "alpha" {
		t.Fatalf("GetByID(padded project_alpha) = %+v, %v, want slug alpha", got, err)
	}
	if got, err := svc.GetBySlug(ctx, "  alpha  "); err != nil || got.ID != "project_alpha" {
		t.Fatalf("GetBySlug(padded alpha) = %+v, %v, want id project_alpha", got, err)
	}
	if _, err := svc.GetByID(ctx, ""); err == nil {
		t.Fatal("GetByID(\"\") must fail, not resolve the default Project")
	}
	if _, err := svc.GetBySlug(ctx, ""); err == nil {
		t.Fatal("GetBySlug(\"\") must fail")
	}
	if _, err := svc.GetByID(ctx, "project_missing"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("GetByID(missing) = %v, want ErrProjectNotFound", err)
	}
	if _, err := svc.GetBySlug(ctx, "missing"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("GetBySlug(missing) = %v, want ErrProjectNotFound", err)
	}
}
