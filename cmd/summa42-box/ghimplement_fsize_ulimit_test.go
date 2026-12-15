package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// F16 (C5.md:29): workspace_quota_bytes was parsed and defaulted but never
// enforced, and the implement path set no FileSizeBytes or NoFile ulimit, so
// an agent could fill the host disk through the rw /workspace bind mount.
// The config built in cmd/ from the signed manifest must carry the quota as
// the fsize ulimit (and a nofile cap), and the docker argv built from those
// limits must include --ulimit fsize=<workspace_quota_bytes>. A real
// quota-backed volume (aggregate bound) is left to F12; fsize bounds any
// single file.
func TestDockerArgsCarryFsizeUlimit(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()
	slug := "quotaproj"
	digest := strings.Repeat("e", 64)
	const workspaceQuotaBytes = 536870912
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
			"workspace_quota_bytes": workspaceQuotaBytes,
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
	if cfg.Limits.FileSizeBytes != workspaceQuotaBytes {
		t.Fatalf("cfg.Limits.FileSizeBytes = %d, want manifest workspace_quota_bytes %d (quota parsed but never enforced)",
			cfg.Limits.FileSizeBytes, workspaceQuotaBytes)
	}
	if cfg.Limits.NoFile <= 0 {
		t.Fatalf("cfg.Limits.NoFile = %d, want a positive nofile cap", cfg.Limits.NoFile)
	}

	args, err := teb.DockerArgs(teb.OCIRequest{
		Image:     cfg.Image,
		Workspace: t.TempDir(),
		Profile:   teb.EnforcedOfflineProfile(),
		Limits:    cfg.Limits,
	})
	if err != nil {
		t.Fatalf("DockerArgs: %v", err)
	}
	for _, want := range []string{
		fmt.Sprintf("fsize=%d", workspaceQuotaBytes),
		fmt.Sprintf("nofile=%d", cfg.Limits.NoFile),
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--ulimit" && args[i+1] == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("docker argv missing --ulimit %s: %v", want, args)
		}
	}
}
