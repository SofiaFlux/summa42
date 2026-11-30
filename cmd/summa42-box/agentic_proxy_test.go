package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

func TestAgenticProxyCheckCommandExercisesProxyAndUsageSink(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("SUMMA42_HOME", home)
	dbPath := filepath.Join(home, "state.db")
	evDir := filepath.Join(home, "evidence")
	keysDir := filepath.Join(home, "keys")
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}

	store, err := state.Open(ctx, dbPath)
	if err != nil {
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
	initRes, err := bootstrap.New(store, clock.System{}).Init(ctx, bootstrap.InitRequest{
		Constitution: []byte(bootstrap.DefaultConstitution), Owner: owner, Cube: cube, ConstitutionalRoot: rootKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = store.DB().Close()

	cfg := localconfig.Config{
		Version:                       localconfig.CurrentVersion,
		CollectiveID:                  initRes.CollectiveID,
		OwnerPrincipalID:              initRes.OwnerPrincipalID,
		CubePrincipalID:               initRes.CubePrincipalID,
		ConstitutionalRootPrincipalID: initRes.ConstitutionalRootPrincipalID,
		ConstitutionHash:              initRes.ConstitutionHash,
		ActivePolicySetID:             initRes.PolicySetID,
		DatabasePath:                  dbPath,
		EvidencePath:                  evDir,
		ControlToken:                  "0123456789abcdef0123456789abcdef",
	}
	if err := localconfig.Write(home, cfg); err != nil {
		t.Fatal(err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:        dbPath,
		EvidencePath:     evDir,
		CollectiveID:     initRes.CollectiveID,
		OwnerPrincipalID: initRes.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		t.Fatal(err)
	}
	missionID, err := box.Purpose.CreateMission(ctx, "proxy check mission")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-check', NULL, 5, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := box.Execution.CreateTask(ctx, execution.TaskRequest{
		Purpose:             domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:  []string{"ok"},
		RequiredEnforcement: domain.EnforcementEnforced,
		ResourceEnvelopeID:  "env-check",
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := box.Execution.StartAttempt(ctx, task.ID, "agentic", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_ = box.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	var out bytes.Buffer
	err = executeAgenticProxyCheck(ctx, []string{
		"--attempt-id=" + string(attempt.ID),
		"--upstream=" + upstream.URL,
	}, &out)
	if err != nil {
		t.Fatalf("executeAgenticProxyCheck failed: %v", err)
	}
	var report struct {
		AttemptID     string `json:"attempt_id"`
		HygieneStatus int    `json:"hygiene_status"`
		ForwardStatus int    `json:"forward_status"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode output %q: %v", out.String(), err)
	}
	if report.HygieneStatus != http.StatusForbidden || report.ForwardStatus != http.StatusOK {
		t.Fatalf("unexpected report: %+v", report)
	}
}
