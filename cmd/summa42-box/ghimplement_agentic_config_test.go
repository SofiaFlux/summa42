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
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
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

// F55: code review and publish fail closed on agentic config errors too,
// and neither needs the OAuth credential only implement uses. The setup is
// F13's corrupted-manifest Project, with manifest scope, limits and publish
// mode set so the no-credential test can see them survive.
type f55Project struct {
	fixture      multiProjectFixture
	slug         string
	repoDir      string
	credFile     string
	manifestPath string
	rawManifest  []byte
}

func setupF55Project(t *testing.T, slug string, corrupt bool) f55Project {
	t.Helper()
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()

	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	t.Setenv("SUMMA42_MODEL_USER", modelruntest.User)
	t.Setenv("SUMMA42_REVIEW_MODEL_USER", modelruntest.ReviewerUser)
	t.Setenv("SUMMA42_VALIDATION_USER", modelruntest.ValidationUser)
	// No OAuth credential: review and publish never use it (F55), implement
	// still refuses without it (F11).
	t.Setenv(oauthCredFileEnv, "")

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
			"id":               "main",
			"host":             "github",
			"repository":       "SofiaFlux/" + slug,
			"local_path":       repoDir,
			"base_branch":      "main",
			"credential_file":  credFile,
			"allowed_prefixes": []string{"internal/"},
			"sandbox": map[string]any{
				"publish_mode":      "git_push",
				"max_changed_paths": 7,
				"max_diff_bytes":    12345,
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
	if corrupt {
		// As in F13: the file still parses, but its digest no longer
		// matches the signed hash, so VerifyActiveManifest fails.
		if err := os.WriteFile(manifestPath, append(rawManifest, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f55Project{fixture: f, slug: slug, repoDir: repoDir, credFile: credFile, manifestPath: manifestPath, rawManifest: rawManifest}
}

// insertF55Case registers a Case bound to the Project's repository, so
// run-gh-publish gets past its Case lookup to the agentic config.
func insertF55Case(t *testing.T, p f55Project) domain.ID {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, p.fixture.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	caseID := domain.NewID("case")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO workflow_cases(case_id, mission_id, source, object_id, revision_id, observation_evidence_id,
		 initial_request_json, grant_json, state, current_work_id, next_work_json, completed_steps, max_steps,
		 remaining_budget, progress_signature, created_at, updated_at)
		 VALUES (?, ?, 'github', ?, 'r1', 'ev', '{}', '{}', 'ACTIVE', ?, '{}', 0, 3, 10, '', ?, ?)`,
		caseID, p.fixture.missionID, "SofiaFlux/"+p.slug+"#42", domain.NewID("work"), now, now,
	); err != nil {
		t.Fatal(err)
	}
	return caseID
}

func TestCodeReviewFailsClosedOnAgenticConfigError(t *testing.T) {
	p := setupF55Project(t, "reviewproj", true)
	ctx := context.Background()

	// The reviewer binary leaves a marker if replay ever invokes it.
	marker := filepath.Join(p.fixture.home, "reviewer-invoked")
	modelBinary := filepath.Join(p.fixture.home, "reviewer")
	script := "#!/bin/sh\ncat > /dev/null\ntouch " + marker + "\n"
	if err := os.WriteFile(modelBinary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	err := runGHCodeReview(ctx, []string{
		"--case", "missing-case",
		"--source-repo", p.repoDir,
		"--model-binary", modelBinary,
		"--model-user", modelruntest.ReviewerUser,
	})
	if err == nil {
		t.Fatal("run-gh-code-review succeeded despite the broken agentic manifest; want fail-closed config error")
	}
	if !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("run-gh-code-review error = %q, want the manifest config error (fail closed before reviewer replay)", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("reviewer was invoked despite agentic: required and a broken manifest")
	}
}

func TestPublishFailsClosedOnAgenticConfigError(t *testing.T) {
	p := setupF55Project(t, "publishproj", true)
	ctx := context.Background()

	// Publish reads the Case before the agentic config, so give it a Case
	// bound to the Project's repository; publication itself must not run.
	caseID := insertF55Case(t, p)

	err := runGHPublish(ctx, []string{
		"--case", string(caseID),
		"--source-repo", p.repoDir,
		"--base-branch", "main",
		"--repository", "SofiaFlux/" + p.slug,
		"--credential-file", p.credFile,
	})
	if err == nil {
		t.Fatal("run-gh-publish succeeded despite the broken agentic manifest; want fail-closed config error")
	}
	if !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("run-gh-publish error = %q, want the manifest config error (fail closed before publication)", err)
	}
}

func TestReviewAndPublishKeepManifestScopeWithoutOAuthCredential(t *testing.T) {
	p := setupF55Project(t, "scopeproj", false)
	ctx := context.Background()

	material, err := loadStartupMaterial(ctx, p.fixture.cfg)
	if err != nil {
		t.Fatal(err)
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{StatePath: p.fixture.cfg.DatabasePath, EvidencePath: p.fixture.cfg.EvidencePath, CollectiveID: p.fixture.cfg.CollectiveID, OwnerPrincipalID: p.fixture.cfg.OwnerPrincipalID, PolicyEngine: material.policyEngine})
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()

	// The config both review and publish load: manifest scope, limits and
	// publish mode, no provider route, and no error without the credential.
	cfg, err := projectRepoAgenticConfig(ctx, box, p.fixture.home, p.repoDir)
	if err != nil {
		t.Fatalf("projectRepoAgenticConfig without %s: %v", oauthCredFileEnv, err)
	}
	if cfg == nil {
		t.Fatal("projectRepoAgenticConfig returned no config for an agentic: required Project")
	}
	if len(cfg.AllowedPrefixes) != 1 || cfg.AllowedPrefixes[0] != "internal/" {
		t.Fatalf("AllowedPrefixes = %v, want [internal/]", cfg.AllowedPrefixes)
	}
	if cfg.MaxChangedPaths != 7 || cfg.MaxDiffBytes != 12345 {
		t.Fatalf("limits = %d paths / %d bytes, want 7 / 12345", cfg.MaxChangedPaths, cfg.MaxDiffBytes)
	}
	if cfg.PublishMode != "git_push" {
		t.Fatalf("PublishMode = %q, want git_push", cfg.PublishMode)
	}
	if len(cfg.ProviderRoutes) != 0 {
		t.Fatalf("ProviderRoutes = %d, want none outside implement", len(cfg.ProviderRoutes))
	}

	// Both entry points also pass the config without the credential: each
	// gets past it and fails later, on the Case, not on the config.
	reviewErr := runGHCodeReview(ctx, []string{
		"--case", "missing-case",
		"--source-repo", p.repoDir,
		"--model-binary", "codex",
		"--model-user", modelruntest.ReviewerUser,
	})
	if reviewErr == nil || strings.Contains(reviewErr.Error(), "manifest") || strings.Contains(reviewErr.Error(), oauthCredFileEnv) {
		t.Fatalf("run-gh-code-review without %s error = %v, want a Case error past the config", oauthCredFileEnv, reviewErr)
	}
	publishErr := runGHPublish(ctx, []string{
		"--case", string(insertF55Case(t, p)),
		"--source-repo", p.repoDir,
		"--base-branch", "main",
		"--repository", "SofiaFlux/" + p.slug,
		"--credential-file", p.credFile,
	})
	if publishErr == nil || strings.Contains(publishErr.Error(), "manifest") || strings.Contains(publishErr.Error(), oauthCredFileEnv) {
		t.Fatalf("run-gh-publish without %s error = %v, want a Case error past the config", oauthCredFileEnv, publishErr)
	}

	// Implement still refuses without the credential (F11).
	if _, err := projectAgenticImplementConfig(ctx, box, p.fixture.home, p.repoDir, climodel.Config{}); err == nil || !strings.Contains(err.Error(), oauthCredFileEnv) {
		t.Fatalf("projectAgenticImplementConfig without %s error = %v, want the credential refusal", oauthCredFileEnv, err)
	}
}
