package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
)

// F11 (C5.md:25, C4.md:21): the agentic implement route built in cmd/ must
// carry the T8-b OAuth TokenProvider, so the proxy injects the Box-held
// credential (and the oauth beta) instead of forwarding model requests with
// no credential. The route must also allow /v1/messages/count_tokens.
//
// The credential file source is the open design question in
// docs/superpowers/review/handover/F11.md; this test encodes the proposed
// SUMMA42_OAUTH_CRED_FILE env var (same name as the --oauth-cred-file flag
// of agentic-proxy-check/serve, as an env var for the pipeline path).
func TestImplementRouteInjectsOAuth(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()
	slug := "oauthproj"
	digest := strings.Repeat("e", 64)
	wsRoot := filepath.Join(f.home, "ws", slug)
	repoDir := filepath.Join(f.home, "repos", slug)
	credFile := filepath.Join(f.home, "cred_"+slug)
	for _, d := range []string{wsRoot, repoDir, filepath.Join(f.home, "projects", slug)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(credFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	oauthFile := filepath.Join(f.home, "oauth.json")
	oauthJSON := `{"access_token":"box-held-oauth-token","refresh_token":"refresh-1","client_id":"c1","expires_at":"2999-01-01T00:00:00Z"}`
	if err := os.WriteFile(oauthFile, []byte(oauthJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUMMA42_OAUTH_CRED_FILE", oauthFile)

	cmd, err := project.NewCreateCommand(f.owner, domain.ID(f.collectiveID), slug, slug, "create "+slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	proj, err := f.projects.CreateSigned(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	rawManifest, err := json.MarshalIndent(map[string]any{
		"schema_version": 1,
		"project":        slug,
		"agentic":        "required",
		"sandbox_image":  "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		"sandbox_limits": map[string]any{
			"pids":                  128,
			"memory_bytes":          1073741824,
			"cpus":                  1.5,
			"tmpfs_bytes":           268435456,
			"workspace_quota_bytes": 536870912,
			"max_attempt_wall_time": "1h",
		},
		"data_class":     "public",
		"workspace_root": wsRoot,
		"repositories": []map[string]any{{
			"id":              "main",
			"host":            "github",
			"repository":      "SofiaFlux/" + slug,
			"local_path":      repoDir,
			"base_branch":     "main",
			"credential_file": credFile,
		}},
		"models": map[string]any{
			"producer": map[string]any{"binary": "claude", "user": "nobody", "timeout": "10m", "zdr": true},
			"reviewer": map[string]any{"binary": "codex", "user": "daemon", "timeout": "10m", "zdr": true},
		},
		"limits": map[string]any{"max_steps": 3, "remaining_budget": 10, "max_repairs": 1},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", slug, "project.json"), rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	_, mDigest, err := project.LoadManifestFile(f.home, slug)
	if err != nil {
		t.Fatal(err)
	}
	aCmd, err := project.NewApplyCommand(f.owner, domain.ID(f.collectiveID), proj.ID, slug, mDigest, "apply", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.projects.ApplyManifestSigned(ctx, aCmd); err != nil {
		t.Fatal(err)
	}

	material, err := loadStartupMaterial(ctx, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:        f.cfg.DatabasePath,
		EvidencePath:     f.cfg.EvidencePath,
		CollectiveID:     domain.ID(f.collectiveID),
		OwnerPrincipalID: f.cfg.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = box.Close() })

	cfg, err := projectAgenticImplementConfig(ctx, box, f.home, repoDir, climodel.Config{})
	if err != nil {
		t.Fatalf("projectAgenticImplementConfig: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected agentic config for agentic: required project")
	}
	if len(cfg.ProviderRoutes) != 1 {
		t.Fatalf("ProviderRoutes = %d routes, want exactly 1 anthropic route built in cmd/ (no cmd/ caller sets ProviderRoutes today, so the credential-less default route in ghtriage is used)", len(cfg.ProviderRoutes))
	}
	route := cfg.ProviderRoutes[0]
	if route.Prefix != "/provider/anthropic" || route.Provider != "anthropic" {
		t.Fatalf("route = %q/%q, want /provider/anthropic/anthropic", route.Prefix, route.Provider)
	}
	if route.Upstream == nil || route.Upstream.String() != "https://api.anthropic.com" {
		t.Fatalf("route upstream = %v, want https://api.anthropic.com", route.Upstream)
	}
	if route.TokenProvider == nil {
		t.Fatal("route TokenProvider is nil; want the T8-b OAuth provider wired in cmd/ so the proxy injects the Box-held credential")
	}
	tok, err := route.TokenProvider.Token(ctx)
	if err != nil {
		t.Fatalf("route TokenProvider.Token: %v", err)
	}
	if tok != "box-held-oauth-token" {
		t.Fatalf("route TokenProvider.Token = %q, want the access token from the OAuth credential file", tok)
	}
	foundBeta := false
	for _, b := range route.RequiredBetas {
		if b == "oauth-2025-04-20" {
			foundBeta = true
		}
	}
	if !foundBeta {
		t.Fatalf("route RequiredBetas = %v, want oauth-2025-04-20 (spec §2.3)", route.RequiredBetas)
	}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		methods := route.AllowedPaths[path]
		foundPost := false
		for _, m := range methods {
			if m == http.MethodPost {
				foundPost = true
			}
		}
		if !foundPost {
			t.Fatalf("route AllowedPaths[%q] = %v, want POST allowed", path, methods)
		}
	}
}

// F11: with agentic mode on and no OAuth credential file, the implement
// config fails closed (config error) instead of building a route with no
// credential.
func TestAnthropicOAuthRouteRequiresCredentialFile(t *testing.T) {
	t.Setenv(oauthCredFileEnv, "")
	if _, err := anthropicOAuthRoute(); err == nil || !strings.Contains(err.Error(), oauthCredFileEnv) {
		t.Fatalf("anthropicOAuthRoute with no env = %v, want refusal naming %s", err, oauthCredFileEnv)
	}
	loose := filepath.Join(t.TempDir(), "oauth.json")
	if err := os.WriteFile(loose, []byte(`{"access_token":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(oauthCredFileEnv, loose)
	if _, err := anthropicOAuthRoute(); err == nil {
		t.Fatal("anthropicOAuthRoute accepted a group/world-readable credential file")
	}
}
