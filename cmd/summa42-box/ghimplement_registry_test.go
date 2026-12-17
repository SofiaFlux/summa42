package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
)

// F21 (C4.md:23): the registry proxy was never wired into the production
// path — AgenticConfig.Registry stayed nil, so the manifest
// registry_allowlist was parsed but unused. The implement config built
// from the signed manifest must carry a RegistryConfig built from
// registry_allowlist and the repository's effective data class, and in
// lockfile mode its loader must derive the allowlist from the pinned
// BaseSHA commit, never the working tree.
func TestImplementConfigBuildsRegistryFromManifest(t *testing.T) {
	t.Run("prefixes", func(t *testing.T) {
		cfg, _ := registryConfigFixture(t, "regprefix", map[string]any{
			"mode":     "prefixes",
			"prefixes": []string{"github.com/foo", "@scope"},
		})
		if cfg.Registry == nil {
			t.Fatal("cfg.Registry is nil: manifest registry_allowlist is not wired into the implement config")
		}
		if cfg.Registry.Mode != "prefixes" {
			t.Fatalf("Registry.Mode = %q, want prefixes", cfg.Registry.Mode)
		}
		if len(cfg.Registry.Prefixes) != 2 || cfg.Registry.Prefixes[0] != "github.com/foo" || cfg.Registry.Prefixes[1] != "@scope" {
			t.Fatalf("Registry.Prefixes = %v, want manifest prefixes", cfg.Registry.Prefixes)
		}
		if cfg.Registry.DataClass != "public" {
			t.Fatalf("Registry.DataClass = %q, want the repository effective data class public", cfg.Registry.DataClass)
		}
		if cfg.Registry.MaxRequests <= 0 || cfg.Registry.MaxBytes <= 0 {
			t.Fatalf("Registry caps = %d requests / %d bytes, want positive per-Attempt caps",
				cfg.Registry.MaxRequests, cfg.Registry.MaxBytes)
		}
	})

	t.Run("lockfile loader reads BaseSHA", func(t *testing.T) {
		cfg, repoDir := registryConfigFixture(t, "reglock", map[string]any{
			"mode": "lockfile",
		})
		if cfg.Registry == nil {
			t.Fatal("cfg.Registry is nil: manifest registry_allowlist is not wired into the implement config")
		}
		if cfg.Registry.Mode != "lockfile" {
			t.Fatalf("Registry.Mode = %q, want lockfile", cfg.Registry.Mode)
		}
		if cfg.Registry.ModulesLoader == nil {
			t.Fatal("Registry.ModulesLoader is nil in lockfile mode")
		}

		runGit := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(repoDir, "go.mod"),
			[]byte("module example.com/app\n\ngo 1.27\n\nrequire example.com/foo v1.0.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "go.mod")
		runGit("commit", "-m", "base")
		baseSHA := runGit("rev-parse", "HEAD")
		// Working-tree tamper must not widen the allowlist.
		if err := os.WriteFile(filepath.Join(repoDir, "go.mod"),
			[]byte("module example.com/app\n\ngo 1.27\n\nrequire example.com/attacker v1.0.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		modules, err := cfg.Registry.ModulesLoader(context.Background(), baseSHA)
		if err != nil {
			t.Fatalf("ModulesLoader(BaseSHA): %v", err)
		}
		if !modules["example.com/foo"] {
			t.Fatalf("modules = %v, want example.com/foo from the BaseSHA go.mod", modules)
		}
		if modules["example.com/attacker"] {
			t.Fatalf("modules = %v, working-tree go.mod widened the allowlist", modules)
		}
		if _, err := cfg.Registry.ModulesLoader(context.Background(), ""); err == nil {
			t.Fatal("ModulesLoader with no BaseSHA must fail closed")
		}
	})
}

func registryConfigFixture(t *testing.T, slug string, registryAllowlist map[string]any) (*ghtriage.AgenticConfig, string) {
	t.Helper()
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()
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
	if err := os.WriteFile(oauthFile, []byte(`{"access_token":"t","refresh_token":"r","expires_at":"2999-01-01T00:00:00Z"}`), 0o600); err != nil {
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
			"sandbox": map[string]any{
				"registry_allowlist": registryAllowlist,
			},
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
	return cfg, repoDir
}
