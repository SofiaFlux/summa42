package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/adomcp"
	"github.com/SofiaFlux/summa42/internal/capabilities"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
)

type lifecycleControlServer struct {
	served chan struct{}
	closed chan struct{}
	once   sync.Once
}

func newLifecycleControlServer() *lifecycleControlServer {
	return &lifecycleControlServer{
		served: make(chan struct{}),
		closed: make(chan struct{}),
	}
}

func (s *lifecycleControlServer) Serve(net.Listener) error {
	close(s.served)
	<-s.closed
	return nil
}

func (s *lifecycleControlServer) Close(context.Context) error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func TestRunRefusesUninitializedHome(t *testing.T) {
	t.Setenv("SUMMA42_HOME", t.TempDir())
	if err := run(t.Context()); err == nil {
		t.Fatal("run succeeded without an initialized Collective")
	}
}

func TestServeControlClosesServerWhenContextIsCancelled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	server := newLifecycleControlServer()

	done := make(chan error, 1)
	go func() {
		done <- serveControl(ctx, listener, server)
	}()

	select {
	case <-server.served:
	case <-time.After(time.Second):
		t.Fatal("control server did not start serving")
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveControl returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("serveControl did not stop after context cancellation")
	}

	select {
	case <-server.closed:
	default:
		t.Fatal("control server was not closed")
	}
}

func TestBuildFeedbackSinkDoesNotRequireCredentialWhenDisabled(t *testing.T) {
	t.Setenv("SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE", "")
	cfg := localconfig.Config{FieldFeedback: localconfig.FieldFeedbackConfig{Enabled: false, Mode: localconfig.FeedbackModeLocalOnly}}
	sink, err := buildFeedbackSink(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if sink != nil {
		t.Fatal("disabled feedback unexpectedly created sink")
	}
}

func TestBuildFeedbackSinkFailsClosedWhenGitHubExportEnabledWithoutCredentialFile(t *testing.T) {
	t.Setenv("SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE", "")
	cfg := localconfig.Config{FieldFeedback: localconfig.FieldFeedbackConfig{
		Enabled: true, Mode: localconfig.FeedbackModeAutoIfAllowed, Provider: "github", Destination: "owner/repo",
	}}
	if _, err := buildFeedbackSink(cfg, ""); err == nil {
		t.Fatal("GitHub export started without credential file")
	}
}

func TestBuildADOProviderIsOptInAndRequiresCompleteConfig(t *testing.T) {
	t.Setenv("SUMMA42_ADO_MCP_COMMAND", "")
	t.Setenv("SUMMA42_ADO_ORGANIZATION", "")
	provider, err := buildADOProviderFromEnv()
	if err != nil || provider != nil {
		t.Fatalf("disabled ADO provider = %v, %v", provider, err)
	}
	t.Setenv("SUMMA42_ADO_MCP_COMMAND", "npx")
	if _, err := buildADOProviderFromEnv(); err == nil {
		t.Fatal("accepted missing ADO organization")
	}
	t.Setenv("SUMMA42_ADO_ORGANIZATION", "Contoso")
	provider, err = buildADOProviderFromEnv()
	if err != nil || provider == nil || provider.Name() != "ado-mcp" {
		t.Fatalf("configured ADO provider = %v, %v", provider, err)
	}
}

type fakeCapabilityAssessor struct{ names []string }

func (a *fakeCapabilityAssessor) AssessProvider(_ context.Context, name string) ([]capabilities.Assessment, error) {
	a.names = append(a.names, name)
	return nil, nil
}

func TestAssessConfiguredProviders(t *testing.T) {
	provider, err := adomcp.New(adomcp.Config{Command: "npx", Organization: "Contoso"})
	if err != nil {
		t.Fatal(err)
	}
	assessor := &fakeCapabilityAssessor{}
	if err := assessConfiguredProviders(t.Context(), assessor, provider); err != nil {
		t.Fatal(err)
	}
	if len(assessor.names) != 1 || assessor.names[0] != "ado-mcp" {
		t.Fatalf("assessed providers: %v", assessor.names)
	}
	assessor.names = nil
	if err := assessConfiguredProviders(t.Context(), assessor, nil); err != nil || len(assessor.names) != 0 {
		t.Fatalf("assessed disabled provider: %v, %v", assessor.names, err)
	}
}

// applyManifestScopeFixture creates one active Project with a signed
// manifest in the given agentic mode and returns the fixture, an open
// Box over it, and the manifest file the Project applied.
func applyManifestScopeFixture(t *testing.T, slug, agentic string) (multiProjectFixture, *summa42runtime.Box, string, []byte) {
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
		"agentic":        agentic,
		"sandbox_image":  "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		"sandbox_limits": map[string]any{
			"pids": 128, "memory_bytes": 1073741824, "cpus": 1.5,
			"tmpfs_bytes": 268435456, "workspace_quota_bytes": 536870912,
			"max_attempt_wall_time": "1h",
		},
		"data_class":     "public",
		"workspace_root": wsRoot,
		"repositories": []map[string]any{{
			"id": "main", "host": "github", "repository": "SofiaFlux/" + slug,
			"local_path": repoDir, "base_branch": "main", "credential_file": credFile,
			"allowed_prefixes": []string{"internal/"},
			"pipeline_paths":   []string{"ci.yml"},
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
	material, err := loadStartupMaterial(ctx, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath: f.cfg.DatabasePath, EvidencePath: f.cfg.EvidencePath,
		CollectiveID: domain.ID(f.collectiveID), OwnerPrincipalID: f.cfg.OwnerPrincipalID,
		PolicyEngine: material.policyEngine,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = box.Close() })

	return f, box, manifestPath, rawManifest
}

// TestManifestScopeResolverVerifiedManifest (F51): the planner/plan-review
// wiring resolves a repository to its signed manifest's scope fields, an
// unbound repository to nil, and a manifest that no longer verifies to an
// error (fail closed, F13) instead of a silent nil.
func TestManifestScopeResolverVerifiedManifest(t *testing.T) {
	slug := "scopeproj"
	f, box, manifestPath, rawManifest := applyManifestScopeFixture(t, slug, "required")
	ctx := context.Background()

	resolve := manifestScopeResolver(box, f.home)
	scope, err := resolve(ctx, "SofiaFlux/"+slug)
	if err != nil {
		t.Fatal(err)
	}
	if scope == nil || scope.Mode != "required" ||
		!slices.Equal(scope.AllowedPrefixes, []string{"internal/"}) ||
		!slices.Equal(scope.PipelinePaths, []string{"ci.yml"}) ||
		scope.Registry == nil || scope.Registry.DataClass != "public" {
		t.Fatalf("resolved scope = %+v", scope)
	}
	// GitHub repository identity is case-insensitive: a lookup with
	// different case and surrounding whitespace resolves the same scope.
	if variant, err := resolve(ctx, "  sofiaflux/SCOPEPROJ\t"); err != nil || variant != scope {
		t.Fatalf("case/whitespace variant = %+v, %v; want same scope as canonical lookup", variant, err)
	}
	if scope, err := resolve(ctx, "SofiaFlux/unbound"); err != nil || scope != nil {
		t.Fatalf("unbound repository = %+v, %v; want nil, nil", scope, err)
	}

	// Corrupt the applied manifest: a fresh resolver must error, not
	// report the repository as unbound.
	if err := os.WriteFile(manifestPath, append(rawManifest, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := manifestScopeResolver(box, f.home)(ctx, "SofiaFlux/"+slug); err == nil {
		t.Fatal("unverifiable manifest resolved without error; want fail closed")
	}
}

// TestEstimateUsesManifestScopeWhenAgenticOff (F64): a Project with
// agentic: off still has a signed manifest scope, and the shadow
// estimator must measure against it instead of recording the same
// signals as "no manifest". The planner/plan-review resolver keeps
// answering nil for the same repository, so no gate changes (S8).
func TestEstimateUsesManifestScopeWhenAgenticOff(t *testing.T) {
	slug := "offproj"
	f, box, _, _ := applyManifestScopeFixture(t, slug, "off")
	ctx := context.Background()

	resolve, resolveEstimate := manifestScopeResolvers(box, f.home)
	if scope, err := resolve(ctx, "SofiaFlux/"+slug); err != nil || scope != nil {
		t.Fatalf("gate scope for agentic: off = %+v, %v; want nil, nil (gates unchanged)", scope, err)
	}
	// Plan review gets its lookup from manifestScopeResolver alone;
	// it must keep answering nil for the same repository.
	if scope, err := manifestScopeResolver(box, f.home)(ctx, "SofiaFlux/"+slug); err != nil || scope != nil {
		t.Fatalf("plan-review scope for agentic: off = %+v, %v; want nil, nil (gates unchanged)", scope, err)
	}
	scope, err := resolveEstimate(ctx, "SofiaFlux/"+slug)
	if err != nil {
		t.Fatal(err)
	}
	if scope == nil || scope.Mode != "off" ||
		!slices.Equal(scope.AllowedPrefixes, []string{"internal/"}) ||
		!slices.Equal(scope.PipelinePaths, []string{"ci.yml"}) ||
		scope.Registry == nil || scope.Registry.DataClass != "public" ||
		scope.Registry.EffectiveMode() != "lockfile" {
		t.Fatalf("estimate scope for agentic: off = %+v, want the manifest scope with registry mode lockfile", scope)
	}
	if scope, err := resolveEstimate(ctx, "SofiaFlux/unbound"); err != nil || scope != nil {
		t.Fatalf("unbound repository estimate scope = %+v, %v; want nil, nil", scope, err)
	}
}

// TestManifestScopeResolverDoesNotCacheContextError: the shadow
// estimator resolves the manifest under its own short timeout (F58a
// review minor 2); that timeout must not poison the resolver cache
// for the planning call that follows on a live context.
func TestManifestScopeResolverDoesNotCacheContextError(t *testing.T) {
	cfg := initializedCollective(t)
	ctx := context.Background()
	home, err := localconfig.ResolveHome("")
	if err != nil {
		t.Fatal(err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{
		StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath,
		CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine: material.policyEngine,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	resolve := manifestScopeResolver(box, home)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := resolve(cancelled, "o/r"); err == nil {
		t.Fatal("cancelled resolve succeeded, want a context error")
	}
	scope, err := resolve(ctx, "o/r")
	if err != nil || scope != nil {
		t.Fatalf("resolve after cancelled attempt = %+v, %v; want nil, nil (cache must not keep the context error)", scope, err)
	}
}
