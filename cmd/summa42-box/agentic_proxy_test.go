package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

func TestAgenticProxyCheckCommandWithOAuthRefreshAndSSE(t *testing.T) {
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
	missionID, err := box.Purpose.CreateMission(ctx, "oauth sse proxy check")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-oauth', NULL, 5, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := box.Execution.CreateTask(ctx, execution.TaskRequest{
		Purpose:             domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:  []string{"ok"},
		RequiredEnforcement: domain.EnforcementEnforced,
		ResourceEnvelopeID:  "env-oauth",
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := box.Execution.StartAttempt(ctx, task.ID, "agentic", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_ = box.Close()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-tok","refresh_token":"fresh-ref","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	credPath := filepath.Join(home, "oauth.json")
	if err := os.WriteFile(credPath, []byte(`{"access_token":"stale","refresh_token":"old-ref","client_id":"c1","expires_at":"2020-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh-tok" {
			http.Error(w, "missing refreshed bearer", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":88}}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":21}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()

	var out bytes.Buffer
	err = executeAgenticProxyCheck(ctx, []string{
		"--attempt-id=" + string(attempt.ID),
		"--upstream=" + upstream.URL,
		"--oauth-cred-file=" + credPath,
		"--oauth-refresh-url=" + oauthSrv.URL,
	}, &out)
	if err != nil {
		t.Fatalf("executeAgenticProxyCheck failed: %v", err)
	}

	verifyStore, err := state.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer verifyStore.DB().Close()
	var status string
	var inTok, outTok int64
	if err := verifyStore.DB().QueryRowContext(ctx,
		`SELECT status, input_tokens, output_tokens FROM proxy_usage WHERE attempt_id = ?`, attempt.ID,
	).Scan(&status, &inTok, &outTok); err != nil {
		t.Fatal(err)
	}
	if status != "OK" || inTok != 88 || outTok != 21 {
		t.Fatalf("proxy_usage row = status=%q in=%d out=%d, want OK 88 21", status, inTok, outTok)
	}
}

func TestAgenticProxyCheckCommandWithFetchAndRegistry(t *testing.T) {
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
	missionID, err := box.Purpose.CreateMission(ctx, "fetch and registry check")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-fetchreg', NULL, 10, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := box.Execution.CreateTask(ctx, execution.TaskRequest{
		Purpose:             domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:  []string{"ok"},
		RequiredEnforcement: domain.EnforcementEnforced,
		ResourceEnvelopeID:  "env-fetchreg",
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := box.Execution.StartAttempt(ctx, task.ID, "agentic", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_ = box.Close()

	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("v1.0.0\n"))
	}))
	defer regSrv.Close()

	var out bytes.Buffer
	err = executeAgenticProxyCheck(ctx, []string{
		"--attempt-id=" + string(attempt.ID),
		"--data-class=public",
		"--fetch-allowlist=docs.example.com",
		"--registry-mode=prefixes",
		"--registry-prefix=github.com/foo",
		"--registry-go-upstream=" + regSrv.URL,
	}, &out)
	if err != nil {
		t.Fatalf("executeAgenticProxyCheck failed: %v", err)
	}
	var report struct {
		HygieneStatus  int `json:"hygiene_status"`
		RegistryStatus int `json:"registry_status"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.HygieneStatus != http.StatusForbidden || report.RegistryStatus != http.StatusOK {
		t.Fatalf("unexpected report: %+v", report)
	}
}
