//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

type multiProjectFixture struct {
	home         string
	cfg          localconfig.Config
	collectiveID string
	missionID    string
	owner        identity.Signer
	projects     *project.Service
}

func setupMultiProjectServeFixture(t *testing.T) multiProjectFixture {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("SUMMA42_HOME", home)
	stateDir := filepath.Join(home, "state")
	evDir := filepath.Join(home, "evidence")
	keysDir := filepath.Join(home, "keys")
	for _, d := range []string{stateDir, evDir, keysDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(stateDir, "summa42.db")
	store, err := state.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.DB().Close() })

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
	mID, err := purpose.New(store, clock.System{}).CreateMission(ctx, "Multi-project mission")
	if err != nil {
		t.Fatal(err)
	}
	return multiProjectFixture{
		home: home, cfg: cfg, collectiveID: string(initRes.CollectiveID),
		missionID: string(mID), owner: owner, projects: project.New(store, clock.System{}),
	}
}

func (f multiProjectFixture) addProjectWithManifest(t *testing.T, slug string, apply bool) project.Project {
	t.Helper()
	return f.addProjectWithManifestBinary(t, slug, apply, "codex")
}

func (f multiProjectFixture) addProjectWithManifestBinary(t *testing.T, slug string, apply bool, modelBinary string) project.Project {
	t.Helper()
	ctx := context.Background()
	cmd, err := project.NewCreateCommand(f.owner, domain.ID(f.collectiveID), slug, slug, "create "+slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	proj, err := f.projects.CreateSigned(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(f.home, "repos", slug)
	wsDir := filepath.Join(f.home, "ws", slug)
	credFile := filepath.Join(f.home, "cred_"+slug)
	for _, d := range []string{repoDir, wsDir, filepath.Join(f.home, "projects", slug)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(credFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	initManifestTestRepo(t, repoDir)
	raw, err := json.MarshalIndent(map[string]any{
		"schema_version":    1,
		"project":           slug,
		"mission_statement": "Serve " + slug,
		"data_class":        "public",
		"workspace_root":    wsDir,
		"repositories": []map[string]any{{
			"id":               "main",
			"host":             "github",
			"repository":       "SofiaFlux/" + slug,
			"local_path":       repoDir,
			"base_branch":      "main",
			"credential_file":  credFile,
			"data_class":       "public",
			"allowed_prefixes": []string{"internal/"},
			"intake":           map[string]any{"maintainers": []string{"owner-login"}, "poll_interval": "15s"},
			"case_grants": map[string]any{
				"capabilities": []string{"github.issue.read", "workspace.repo.write"},
				"actions":      []string{"github.issue.read", "workspace.repo.write"},
			},
		}},
		"models": map[string]any{
			"producer": map[string]any{"binary": modelBinary, "user": "nobody", "timeout": "10m"},
			"reviewer": map[string]any{"binary": "claude", "user": "daemon", "timeout": "10m"},
		},
		"limits": map[string]any{"max_steps": 3, "remaining_budget": 10, "max_repairs": 1},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", slug, "project.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if apply {
		_, digest, err := project.LoadManifestFile(f.home, slug)
		if err != nil {
			t.Fatal(err)
		}
		aCmd, err := project.NewApplyCommand(f.owner, domain.ID(f.collectiveID), proj.ID, slug, digest, "apply "+slug, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if proj, err = f.projects.ApplyManifestSigned(ctx, aCmd); err != nil {
			t.Fatal(err)
		}
	}
	return proj
}

func TestSingleProjectServeScopesWorkerToProject(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	beta := f.addProjectWithManifest(t, "beta", true)

	// The id must come from the manifest verification itself, not a second
	// lookup: a slug colliding with another Project's id would resolve
	// the worker to the wrong Project.
	if _, _, _, projID, err := manifestArgsForProject(context.Background(), f.home, f.cfg, "beta", true); err != nil {
		t.Fatalf("manifestArgsForProject(beta): %v", err)
	} else if projID != beta.ID {
		t.Fatalf("manifestArgsForProject(beta) id = %s, want %s", projID, beta.ID)
	}

	sections, sectionsID, err := singleProjectSections(context.Background(), f.home, f.cfg, "beta")
	if err != nil {
		t.Fatalf("singleProjectSections(beta): %v", err)
	}
	if sectionsID != beta.ID {
		t.Fatalf("singleProjectSections(beta) id = %s, want %s (the collective loop pins it)", sectionsID, beta.ID)
	}
	for _, marker := range []string{"--control", "--intake", "--pipeline", "--worker"} {
		if _, ok := sections[marker]; !ok {
			t.Fatalf("single-project serve sections missing %s: %v", marker, sections)
		}
	}
	worker := sections["--worker"]
	if !slices.Contains(worker, "--project-id="+string(beta.ID)) {
		t.Fatalf("single-project serve worker args missing --project-id=%s: %v", beta.ID, worker)
	}
	// Opus re-review of #204 (F05), thread 20: pipeline scoping was
	// never asserted — only the worker args were. singleProjectSections
	// scopes the pipeline argv too; dropping that line must fail here.
	pipeline := sections["--pipeline"]
	if !slices.Contains(pipeline, "--project-id="+string(beta.ID)) {
		t.Fatalf("single-project serve pipeline args missing --project-id=%s: %v", beta.ID, pipeline)
	}
}

func TestTwoProjectsBothAdvance(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifest(t, "alpha", true)
	beta := f.addProjectWithManifest(t, "beta", true)
	wantWorkerProject := map[string]string{"alpha": string(alpha.ID), "beta": string(beta.ID), "default": string(project.DefaultProjectID)}

	var mu sync.Mutex
	var order []string
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(_ context.Context, slug string, intake, pipeline, worker []string) error {
			if intake == nil || pipeline == nil {
				// Worker-only pass for a manifest-less Project
				// (thread 15): no intake or pipeline, just the
				// scoped worker. Only the seeded default is
				// manifest-less here.
				if slug != "default" {
					t.Errorf("%s has no intake/pipeline, want only the manifest-less default to be worker-only: %v / %v", slug, intake, pipeline)
				}
			} else {
				if !slices.Contains(intake, "--envelope=envelope_project_"+slug) {
					t.Errorf("%s intake missing project envelope: %v", slug, intake)
				}
				if len(pipeline) == 0 || len(worker) == 0 {
					t.Errorf("%s empty pipeline/worker args", slug)
				}
				// Opus re-review of #204 (F05), thread 20: the pipeline
				// argv is scoped the same way, and was never asserted —
				// dropping its --project-id line left both tests green.
				if !slices.Contains(pipeline, "--project-id="+wantWorkerProject[slug]) {
					t.Errorf("%s pipeline missing --project-id=%s: %v", slug, wantWorkerProject[slug], pipeline)
				}
			}
			// F05: each pass scopes its worker to its own Project id.
			if !slices.Contains(worker, "--project-id="+wantWorkerProject[slug]) {
				t.Errorf("%s worker missing --project-id=%s: %v", slug, wantWorkerProject[slug], worker)
			}
			mu.Lock()
			order = append(order, slug)
			mu.Unlock()
			return nil
		},
	}

	if err := coord.runRound(context.Background()); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if err := coord.runRound(context.Background()); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	want := []string{"alpha", "beta", "default", "alpha", "beta", "default"}
	if !slices.Equal(order, want) {
		t.Fatalf("round-robin order = %v, want %v", order, want)
	}
}

func TestBusyProjectDoesNotStarveQuietOne(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	f.addProjectWithManifest(t, "busy", true)
	f.addProjectWithManifest(t, "quiet", true)

	var mu sync.Mutex
	counts := map[string]int{}
	var order []string
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg, passTimeout: 20 * time.Millisecond,
		runner: func(ctx context.Context, slug string, _, _, _ []string) error {
			mu.Lock()
			counts[slug]++
			order = append(order, slug)
			n := counts[slug]
			mu.Unlock()
			if slug == "busy" {
				if n == 2 {
					// Simulate a hung stage: per-project timeout cancels only busy's passCtx.
					<-ctx.Done()
					return ctx.Err()
				}
				return errors.New("busy upstream error")
			}
			return nil
		},
	}

	for i := 0; i < 3; i++ {
		if err := coord.runRound(context.Background()); err != nil {
			t.Fatalf("round %d unexpected err: %v", i, err)
		}
	}
	if counts["busy"] != 3 || counts["quiet"] != 3 {
		t.Fatalf("counts = %v, want busy=3 and quiet=3", counts)
	}
	// Sorted rotation is busy, default, quiet: the seeded default
	// joins every round with its worker-only pass (thread 15).
	want := []string{"busy", "default", "quiet", "busy", "default", "quiet", "busy", "default", "quiet"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestArchivedProjectIsNotServed(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	ctx := context.Background()
	f.addProjectWithManifest(t, "active-proj", true)
	paused := f.addProjectWithManifest(t, "paused-proj", true)
	archived := f.addProjectWithManifest(t, "archived-proj", true)
	f.addProjectWithManifest(t, "unapplied-proj", false)

	pCmd, err := project.NewTransitionCommand(f.owner, domain.ID(f.collectiveID), paused.ID, paused.Slug, project.ActionPause, "pause", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.projects.TransitionSigned(ctx, pCmd); err != nil {
		t.Fatal(err)
	}
	aCmd, err := project.NewTransitionCommand(f.owner, domain.ID(f.collectiveID), archived.ID, archived.Slug, project.ActionArchive, "archive", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.projects.TransitionSigned(ctx, aCmd); err != nil {
		t.Fatal(err)
	}

	var served []string
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(_ context.Context, slug string, _, _, _ []string) error {
			served = append(served, slug)
			return nil
		},
	}
	if err := coord.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	// Paused and archived Projects get no pass. The unapplied one is
	// ACTIVE with no manifest, so it gets a worker-only pass like the
	// seeded default (thread 15); only paused/archived stay out.
	if !slices.Equal(served, []string{"active-proj", "default", "unapplied-proj"}) {
		t.Fatalf("served = %v, want [active-proj default unapplied-proj] (paused and archived must not run)", served)
	}
}

// Opus re-review of #204 (F05), thread 15: a manifest-less ACTIVE Project
// never got a pass — listRunnableProjects only lists Projects with an
// applied manifest — so its tasks stayed ELIGIBLE forever. That includes
// the seeded project_default (migration 00040: ACTIVE, no manifest), which
// owns the collective's own work. The coordinator must give it a
// worker-only pass (no intake or pipeline: both need a manifest), in the
// same round-robin rotation as the manifest Projects.
func TestManifestlessProjectGetsWorkerOnlyPass(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifest(t, "alpha", true)

	ctx := context.Background()
	var def project.Project
	all, err := f.projects.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range all {
		if p.ID == project.DefaultProjectID {
			def = p
		}
	}
	if def.ID == "" {
		t.Fatal("seeded project_default not found in the store")
	}
	if def.State != project.StateActive || strings.TrimSpace(def.ManifestSHA256) != "" {
		t.Fatalf("project_default = state %s manifest %q, want ACTIVE with no manifest", def.State, def.ManifestSHA256)
	}

	type pass struct {
		slug                     string
		intake, pipeline, worker []string
		optIn                    bool
	}
	var mu sync.Mutex
	var passes []pass
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(ctx context.Context, slug string, intake, pipeline, worker []string) error {
			mu.Lock()
			passes = append(passes, pass{slug, intake, pipeline, worker, manifestlessOptIn(ctx)})
			mu.Unlock()
			return nil
		},
	}
	if err := coord.runRound(ctx); err != nil {
		t.Fatalf("runRound: %v", err)
	}
	var order []string
	for _, p := range passes {
		order = append(order, p.slug)
	}
	if !slices.Equal(order, []string{"alpha", "default"}) {
		t.Fatalf("pass order = %v, want [alpha default] (the manifest-less default joins the rotation)", order)
	}
	var defPass pass
	for _, p := range passes {
		if p.slug == "default" {
			defPass = p
		}
	}
	if defPass.intake != nil || defPass.pipeline != nil {
		t.Fatalf("default pass intake/pipeline = %v / %v, want nil (worker-only: both need a manifest)", defPass.intake, defPass.pipeline)
	}
	for _, want := range []string{
		"--once",
		"--project-id=" + string(project.DefaultProjectID),
		"--workspace-root=" + filepath.Join(f.home, "ws", "default"),
		"--model-user=nobody",
	} {
		if !slices.Contains(defPass.worker, want) {
			t.Fatalf("default worker args missing %s: %v", want, defPass.worker)
		}
	}
	// Thread 23: the manifest-less opt-in is on the pass context, never
	// in the argv, and only on the manifest-less pass.
	if slices.ContainsFunc(defPass.worker, func(a string) bool { return strings.Contains(a, "manifest-less") }) {
		t.Fatalf("default worker args carry a manifest-less flag: %v (the opt-in must not be a CLI flag)", defPass.worker)
	}
	if !defPass.optIn {
		t.Fatal("default pass context lacks the manifest-less opt-in")
	}
	var alphaPass pass
	for _, p := range passes {
		if p.slug == "alpha" {
			alphaPass = p
		}
	}
	if alphaPass.intake == nil || alphaPass.pipeline == nil {
		t.Fatalf("alpha pass intake/pipeline = %v / %v, want a full pass (manifest Projects are unchanged)", alphaPass.intake, alphaPass.pipeline)
	}
	if !slices.Contains(alphaPass.worker, "--project-id="+string(alpha.ID)) {
		t.Fatalf("alpha worker args missing --project-id=%s: %v", alpha.ID, alphaPass.worker)
	}
	if alphaPass.optIn {
		t.Fatal("alpha (manifest) pass context carries the manifest-less opt-in")
	}
}

// The manifest-less pass runs as the operator's SUMMA42_MODEL_USER and
// never invents one (thread 21): with it unset there is no pass at all,
// as run-worker itself refuses to start without a model user.
func TestManifestlessWorkerArgsModelUser(t *testing.T) {
	proj := project.Project{ID: project.DefaultProjectID, Slug: project.DefaultProjectSlug}
	t.Setenv("SUMMA42_MODEL_USER", "")
	if args, err := manifestlessWorkerArgs("/home/x", proj); !errors.Is(err, errNoCollectiveModelUser) || args != nil {
		t.Fatalf("manifestlessWorkerArgs with SUMMA42_MODEL_USER unset = %v, %v; want nil, errNoCollectiveModelUser", args, err)
	}
	t.Setenv("SUMMA42_MODEL_USER", "producer1")
	args, err := manifestlessWorkerArgs("/home/x", proj)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--model-user=producer1") {
		t.Fatalf("worker args with SUMMA42_MODEL_USER=producer1 missing --model-user=producer1: %v", args)
	}
	if slices.Contains(args, "--model-user=nobody") {
		t.Fatalf("worker args with SUMMA42_MODEL_USER=producer1 must not fall back to nobody: %v", args)
	}
}

// Thread 21: with SUMMA42_MODEL_USER unset the coordinator skips the
// manifest-less pass (logged at most every skipLogInterval, not every
// round) instead of running the producer model as the shared nobody
// account; manifest Projects still get their passes.
func TestCoordinatorSkipsManifestlessPassWithoutModelUser(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	f.addProjectWithManifest(t, "alpha", true)
	t.Setenv("SUMMA42_MODEL_USER", "")

	var mu sync.Mutex
	var served []string
	var logBuf bytes.Buffer
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg, log: &logBuf,
		runner: func(_ context.Context, slug string, _, _, _ []string) error {
			mu.Lock()
			served = append(served, slug)
			mu.Unlock()
			return nil
		},
	}
	for range 2 {
		if err := coord.runRound(context.Background()); err != nil {
			t.Fatalf("runRound: %v", err)
		}
	}
	if !slices.Equal(served, []string{"alpha", "alpha"}) {
		t.Fatalf("served = %v, want [alpha alpha] (default skipped: no model user)", served)
	}
	if n := strings.Count(logBuf.String(), "skip project default"); n != 1 {
		t.Fatalf("skip log lines for default = %d, want 1:\n%s", n, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "SUMMA42_MODEL_USER") {
		t.Fatalf("skip log does not name SUMMA42_MODEL_USER:\n%s", logBuf.String())
	}
}

// Opus re-review of #204 (F05), thread 16: every serve mode recovers only
// its own Project's expired leases, so a lease belonging to a Project no
// pass serves was never recovered. Here beta's manifest is corrupted after
// applying, so its pass is skipped. One coordinator round must recover
// beta's lease — while leaving the served alpha's expired lease alone
// (its own pass owns it; the stub runner never runs it).
func TestCoordinatorRoundRecoversOrphanLeases(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	// Corrupt beta's manifest file after applying it: same schema, a
	// different digest, so this round's verification fails and beta gets
	// no pass.
	manifestPath := filepath.Join(f.home, "projects", "beta", "project.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("Serve beta"), []byte("Serve beta!"), 1)
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Expire one lease per Project by hand: the attempt exists and its
	// lease is stale, but the task is still EXECUTING under its Project.
	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	expire := func(taskID domain.ID) domain.Attempt {
		t.Helper()
		attempt, err := execSvc.StartAttempt(ctx, taskID, "shell", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`,
			"2020-01-01T00:00:00Z", attempt.ID); err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	attemptAlpha := expire(taskAlpha.ID)
	attemptBeta := expire(taskBeta.ID)

	var mu sync.Mutex
	var served []string
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(_ context.Context, slug string, _, _, _ []string) error {
			mu.Lock()
			served = append(served, slug)
			mu.Unlock()
			return nil
		},
	}
	if err := coord.runRound(ctx); err != nil {
		t.Fatalf("runRound: %v", err)
	}
	if !slices.Equal(served, []string{"alpha", "default"}) {
		t.Fatalf("served = %v, want [alpha default] (beta skipped: bad manifest)", served)
	}
	if got := attemptLeaseState(t, f, attemptAlpha.ID); got != string(domain.LeaseActive) {
		t.Fatalf("alpha attempt lease = %q, want ACTIVE (the sweep must not touch a served Project's lease)", got)
	}
	if got := taskState(t, f, taskAlpha.ID); got != string(domain.TaskExecuting) {
		t.Fatalf("alpha task state = %q, want EXECUTING", got)
	}
	if got := attemptLeaseState(t, f, attemptBeta.ID); got != string(domain.LeaseExpired) {
		t.Fatalf("beta attempt lease = %q, want EXPIRED (no pass served beta, so the sweep must recover it)", got)
	}
	if got := taskState(t, f, taskBeta.ID); got != string(domain.TaskEligible) {
		t.Fatalf("beta task state = %q, want ELIGIBLE (requeued by the sweep)", got)
	}
}

// Opus re-review of #204 (F05), thread 22: single-project serve scopes its
// own loops to its Project, so its collective loop — a coordinator pinned
// to that Project — must cover the rest: a worker-only pass for the
// manifest-less project_default, no pass for any other manifest Project
// (beta's work needs beta's own verified pass), and the orphan sweep for
// every Project except the pinned one, whose own loops recover its leases.
func TestPinnedCoordinatorServesCollectiveWorkAndSweepsOrphans(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	expire := func(taskID domain.ID) domain.Attempt {
		t.Helper()
		attempt, err := execSvc.StartAttempt(ctx, taskID, "shell", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`,
			"2020-01-01T00:00:00Z", attempt.ID); err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	attemptAlpha := expire(taskAlpha.ID)
	attemptBeta := expire(taskBeta.ID)

	type pass struct {
		slug                     string
		intake, pipeline, worker []string
		optIn                    bool
	}
	var mu sync.Mutex
	var passes []pass
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg, pinned: alpha.ID,
		runner: func(ctx context.Context, slug string, intake, pipeline, worker []string) error {
			mu.Lock()
			passes = append(passes, pass{slug, intake, pipeline, worker, manifestlessOptIn(ctx)})
			mu.Unlock()
			return nil
		},
	}
	if err := coord.runRound(ctx); err != nil {
		t.Fatalf("runRound: %v", err)
	}
	if len(passes) != 1 || passes[0].slug != "default" {
		t.Fatalf("passes = %+v, want exactly one worker-only pass for default", passes)
	}
	if passes[0].intake != nil || passes[0].pipeline != nil || !passes[0].optIn {
		t.Fatalf("default pass = %+v, want worker-only with the manifest-less opt-in", passes[0])
	}
	if !slices.Contains(passes[0].worker, "--project-id="+string(project.DefaultProjectID)) {
		t.Fatalf("default worker args missing --project-id=%s: %v", project.DefaultProjectID, passes[0].worker)
	}
	if got := attemptLeaseState(t, f, attemptAlpha.ID); got != string(domain.LeaseActive) {
		t.Fatalf("pinned alpha attempt lease = %q, want ACTIVE (serve's own loops recover it)", got)
	}
	if got := attemptLeaseState(t, f, attemptBeta.ID); got != string(domain.LeaseExpired) {
		t.Fatalf("beta attempt lease = %q, want EXPIRED (no pass serves beta here, so the sweep must recover it)", got)
	}
	if got := taskState(t, f, taskBeta.ID); got != string(domain.TaskEligible) {
		t.Fatalf("beta task state = %q, want ELIGIBLE (requeued by the sweep)", got)
	}
}

// Review of #204: a pass that fails — possibly before run-worker reached
// its own scoped recovery — must not count as served, or its Project's
// expired leases would stay ACTIVE forever and block `project archive`.
// The orphan sweep covers it; a successful pass's leases stay its own.
func TestCoordinatorRoundSweepsLeasesOfFailedPass(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	beta := f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))
	taskAlpha := addProjectTriageTask(t, f, alpha, 50)
	taskBeta := addProjectTriageTask(t, f, beta, 90)

	ctx := context.Background()
	store, err := state.Open(ctx, f.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	clk := clock.System{}
	execSvc := execution.New(store, clk, purpose.New(store, clk))
	expire := func(taskID domain.ID) domain.Attempt {
		t.Helper()
		attempt, err := execSvc.StartAttempt(ctx, taskID, "shell", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`,
			"2020-01-01T00:00:00Z", attempt.ID); err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	attemptAlpha := expire(taskAlpha.ID)
	attemptBeta := expire(taskBeta.ID)

	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg,
		runner: func(_ context.Context, slug string, _, _, _ []string) error {
			if slug == "beta" {
				return errors.New("run-worker: open box: boom")
			}
			return nil
		},
	}
	if err := coord.runRound(ctx); err != nil {
		t.Fatalf("runRound: %v", err)
	}
	if got := attemptLeaseState(t, f, attemptAlpha.ID); got != string(domain.LeaseActive) {
		t.Fatalf("alpha attempt lease = %q, want ACTIVE (alpha's pass succeeded and owns its leases)", got)
	}
	if got := attemptLeaseState(t, f, attemptBeta.ID); got != string(domain.LeaseExpired) {
		t.Fatalf("beta attempt lease = %q, want EXPIRED (beta's pass failed, so the sweep must recover it)", got)
	}
	if got := taskState(t, f, taskBeta.ID); got != string(domain.TaskEligible) {
		t.Fatalf("beta task state = %q, want ELIGIBLE (requeued by the sweep)", got)
	}
}

// Review of #204: single-project serve runs no other manifest Project's
// work, so it must say so once per Project instead of stalling silently.
func TestPinnedCoordinatorLogsUnservedManifestProjectsOnce(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifestBinary(t, "alpha", true, usableModelBinary(t))
	f.addProjectWithManifestBinary(t, "beta", true, usableModelBinary(t))

	var logBuf bytes.Buffer
	coord := &multiProjectCoordinator{
		home: f.home, cfg: f.cfg, pinned: alpha.ID, log: &logBuf,
		runner: func(context.Context, string, []string, []string, []string) error { return nil },
	}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := coord.runRound(ctx); err != nil {
			t.Fatalf("runRound: %v", err)
		}
	}
	if n := strings.Count(logBuf.String(), "project beta is ACTIVE but not served"); n != 1 {
		t.Fatalf("beta unserved notices = %d, want 1; log:\n%s", n, logBuf.String())
	}
	if strings.Contains(logBuf.String(), "project alpha is ACTIVE but not served") {
		t.Fatalf("pinned alpha reported as unserved; log:\n%s", logBuf.String())
	}
}

// Review of #204: serve must not start when an ACTIVE manifest-less
// Project (the seeded project_default) would get no worker pass for want
// of SUMMA42_MODEL_USER — its tasks would stall while serve looks healthy.
func TestCoordinatorPreflightRequiresModelUserForManifestlessProjects(t *testing.T) {
	f := setupMultiProjectServeFixture(t)
	alpha := f.addProjectWithManifest(t, "alpha", true)
	ctx := context.Background()

	t.Setenv("SUMMA42_MODEL_USER", "")
	for _, pinned := range []domain.ID{"", alpha.ID} {
		coord := &multiProjectCoordinator{home: f.home, cfg: f.cfg, pinned: pinned}
		err := coord.preflight(ctx)
		if err == nil || !strings.Contains(err.Error(), "SUMMA42_MODEL_USER") || !strings.Contains(err.Error(), "default") {
			t.Fatalf("preflight (pinned=%q) without SUMMA42_MODEL_USER = %v, want an error naming the variable and project default", pinned, err)
		}
	}

	t.Setenv("SUMMA42_MODEL_USER", "producer1")
	coord := &multiProjectCoordinator{home: f.home, cfg: f.cfg}
	if err := coord.preflight(ctx); err != nil {
		t.Fatalf("preflight with SUMMA42_MODEL_USER set = %v, want nil", err)
	}
}
