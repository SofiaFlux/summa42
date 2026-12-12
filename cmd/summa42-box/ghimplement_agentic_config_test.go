//go:build unix

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/project"
)

// F13 (C5.md:24): when VerifyActiveManifest fails for a Project that binds
// this repository with agentic: required, run-gh-implement must fail closed
// with the config error instead of silently running the unsandboxed JSON
// stage.
func TestAgenticRequiredFailsClosedOnConfigError(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()

	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	t.Setenv("SUMMA42_MODEL_USER", modelruntest.User)
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", modelruntest.ReviewerUser)
	t.Setenv("SUMMA42_VALIDATION_USER", modelruntest.ValidationUser)

	slug := "reqproj"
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
	manifestPath := filepath.Join(f.home, "projects", slug, "project.json")
	if err := os.WriteFile(manifestPath, rawManifest, 0o600); err != nil {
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

	// Corrupt the applied manifest on disk: the file still parses, but its
	// digest no longer matches the signed hash on record, so
	// VerifyActiveManifest fails for the Project binding this repository.
	if err := os.WriteFile(manifestPath, append(rawManifest, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// The model binary leaves a marker if the JSON stage ever invokes it.
	marker := filepath.Join(f.home, "model-invoked")
	modelBinary := filepath.Join(f.home, "model")
	script := "#!/bin/sh\ncat > /dev/null\ntouch " + marker + "\n"
	if err := os.WriteFile(modelBinary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	attemptRoot := filepath.Join(f.home, "attempts")
	if err := os.MkdirAll(attemptRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	err = runGHImplement(ctx, []string{
		"--case", "missing-case",
		"--source-repo", repoDir,
		"--workspace-root", attemptRoot,
		"--model-binary", modelBinary,
		"--model-user", modelruntest.User,
		"--validation-user", modelruntest.ValidationUser,
	})
	if err == nil {
		t.Fatal("run-gh-implement succeeded despite the broken agentic manifest; want fail-closed config error")
	}
	if !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("run-gh-implement error = %q, want the manifest config error (fail closed before the JSON stage)", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("JSON-stage model was invoked despite agentic: required and a broken manifest")
	}
}
