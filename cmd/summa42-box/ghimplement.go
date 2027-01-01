package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// parseGHImplementFlags is run-gh-implement's flag parsing, without filesystem checks.
func parseGHImplementFlags(args []string) (caseID, source, root string, modelConfig climodel.Config, validation validationConfig, err error) {
	return parseGHImplementFlagsCtx(context.Background(), args)
}

func parseGHImplementFlagsCtx(ctx context.Context, args []string) (caseID, source, root string, modelConfig climodel.Config, validation validationConfig, err error) {
	flags := flag.NewFlagSet("run-gh-implement", flag.ContinueOnError)
	flags.StringVar(&caseID, "case", "", "active implementation case ID")
	flags.StringVar(&source, "source-repo", "", "absolute local Git repository matching accepted plan")
	flags.StringVar(&root, "workspace-root", "", "existing absolute directory outside source for isolated attempts")
	registerTriageModelFlags(flags, "model binary returning strict complete-file edits for the accepted plan")
	registerValidationFlags(flags)
	if err = flags.Parse(args); err != nil {
		return
	}
	if strings.TrimSpace(caseID) == "" || !filepath.IsAbs(source) || !filepath.IsAbs(root) || flags.NArg() != 0 {
		err = errors.New("run-gh-implement requires --case, absolute --source-repo and --workspace-root, and no positional arguments")
		return
	}
	if modelConfig, err = triageModelConfig(flags); err != nil {
		return
	}
	if err = checkStandaloneRoleDistinct(ctx, "producer", modelConfig.RunAsUser); err != nil {
		return
	}
	validation, err = validationConfigFrom(flags)
	return
}

// One supervised local candidate; completion awaits independent code verification.
func runGHImplement(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	args, projectID, err := takeProjectID("run-gh-implement", args)
	if err != nil {
		return err
	}
	caseID, source, root, modelConfig, validation, err := parseGHImplementFlagsCtx(ctx, args)
	if err != nil {
		return err
	}
	reviewerUser := strings.TrimSpace(os.Getenv("SUMMA42_REVIEW_MODEL_USER"))
	if roles, ok := pipelineRolesFromCtx(ctx); ok && roles.reviewer != "" {
		reviewerUser = roles.reviewer
	}
	defer registerRoleHomesForCommand(ctx, modelConfig.RunAsUser, reviewerUser)()
	for _, path := range []string{source, root} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return errors.New("source and workspace root must be existing regular directories")
		}
	}
	rel, err := filepath.Rel(source, root)
	if err != nil || rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..") {
		return errors.New("workspace root must be outside source")
	}
	adapter, usable := triageModelAdapter(modelConfig, os.Stderr)
	if !usable {
		return errors.New("run-gh-implement requires a usable model")
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return err
	}
	if strings.TrimSpace(validation.LockPath) == "" {
		validation.LockPath = filepath.Join(filepath.Dir(cfg.DatabasePath), "validation.lock")
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath, CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID, PolicyEngine: material.policyEngine})
	if err != nil {
		return err
	}
	defer box.Close()
	if err := requireCaseProject(ctx, box.WorkflowCases(), caseID, projectID); err != nil {
		return err
	}
	validator, err := validatorFor(validation, modelConfig.RunAsUser, reviewerUser)
	if err != nil {
		return err
	}
	adapter = adapter.WithLedger(box.Store, "implement", strings.TrimSpace(caseID))
	impl := ghtriage.NewImplementer(box.WorkflowCases(), box.Execution, box.Verification, box.Evidence, adapter).
		WithModelTimeout(adapter.Timeout()).WithValidator(validator).WithAttention(box.Attention)
	if agCfg, err := projectAgenticImplementConfig(ctx, box, home, source, modelConfig); err != nil {
		return err
	} else if agCfg != nil {
		impl = impl.WithAgentic(*agCfg)
	}
	result, err := impl.Prepare(ctx, domain.ID(strings.TrimSpace(caseID)), source, root)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return err
	}
	return implementOutcome(result)
}

// projectRepoAgenticConfig is the manifest part of the agentic config:
// scope, limits, publish mode and greenfield, without the provider route.
// Code review and publish load it (F55): they need the manifest bounds but
// never call the model, so a missing OAuth credential must not refuse them
// or silently drop the bounds. Only implement builds the route.
func projectRepoAgenticConfig(ctx context.Context, box *summa42runtime.Box, home, sourceRepo string) (*ghtriage.AgenticConfig, error) {
	cfg, _, err := projectManifestAgenticConfig(ctx, box, home, sourceRepo)
	return cfg, err
}

// oauthCredFileEnv names the private OAuth credential JSON file the Box
// injects into agentic model requests (same JSON as the --oauth-cred-file
// flag of agentic-proxy-check and agentic-proxy-serve). The file is
// host-deployment state, held outside every sandbox, so it is not part of
// the signed per-Project manifest.
const oauthCredFileEnv = "SUMMA42_OAUTH_CRED_FILE"

// anthropicOAuthRoute builds the agentic implement path's only provider
// route: api.anthropic.com with the T8-b file OAuth TokenProvider, the oauth
// beta, and POST on /v1/messages and /v1/messages/count_tokens.
func anthropicOAuthRoute() (teb.ProxyRoute, error) {
	credFile := strings.TrimSpace(os.Getenv(oauthCredFileEnv))
	if credFile == "" {
		return teb.ProxyRoute{}, fmt.Errorf("agentic mode requires %s (private OAuth credential file, mode 0600)", oauthCredFileEnv)
	}
	tp, err := teb.NewFileOAuthTokenProvider(teb.OAuthProviderConfig{CredentialFile: credFile})
	if err != nil {
		return teb.ProxyRoute{}, fmt.Errorf("%s: %w", oauthCredFileEnv, err)
	}
	upstream, err := url.Parse("https://api.anthropic.com")
	if err != nil {
		return teb.ProxyRoute{}, err
	}
	return teb.ProxyRoute{
		Prefix:        "/provider/anthropic",
		Provider:      "anthropic",
		Upstream:      upstream,
		TokenProvider: tp,
		RequiredBetas: []string{"oauth-2025-04-20"},
		AllowedPaths: map[string][]string{
			"/v1/messages":              {http.MethodPost},
			"/v1/messages/count_tokens": {http.MethodPost},
		},
	}, nil
}

// projectAgenticImplementConfig adds what only implement needs on top of
// the manifest part: the provider route with the Box-held OAuth credential
// (F11), the usage sink with its fetch evidence recorder (F20), the model
// profile's cost control and the sandbox watcher registry.
func projectAgenticImplementConfig(ctx context.Context, box *summa42runtime.Box, home, sourceRepo string, mc climodel.Config) (*ghtriage.AgenticConfig, error) {
	cfg, slug, err := projectManifestAgenticConfig(ctx, box, home, sourceRepo)
	if err != nil || cfg == nil {
		return cfg, err
	}
	// F11 (C5.md:25, C4.md:21): the model route carries the Box-held OAuth
	// credential, or the command refuses to start. Missing or unreadable
	// credentials are a config error in required and preferred mode alike
	// (F13).
	route, err := anthropicOAuthRoute()
	if err != nil {
		return nil, fmt.Errorf("agentic project %s: %w", slug, err)
	}
	sink := box.ProxyUsageSink()
	// F20 (C4.md:22): the evidence recorder is required; a sink that cannot
	// record fetch evidence is a config error, not a silent nil.
	evRec, ok := sink.(teb.FetchEvidenceRecorder)
	if !ok {
		return nil, fmt.Errorf("agentic project %s: proxy usage sink cannot record fetch evidence", slug)
	}
	cfg.Model = mc.ProfileModel
	cfg.Fetch.EvidenceRecorder = evRec
	cfg.ProviderRoutes = []teb.ProxyRoute{route}
	cfg.UsageSink = sink
	cfg.WatchRegistry = sharedSandboxWatcherRegistry
	if profName := strings.TrimSpace(mc.Profile); profName != "" {
		prof, pErr := climodel.FindProfile(profName, mc.ProfileDir)
		if pErr != nil {
			return nil, pErr
		}
		cfg.CostControl = prof.CostControl
		cfg.ResolveWriteArgs = prof.AgenticWriteArgs
	}
	return cfg, nil
}

// projectManifestAgenticConfig resolves the manifest part for the active
// Project binding sourceRepo, with the Project slug for error messages. A
// repository no agentic Project binds is legitimately absent: nil, "", nil.
func projectManifestAgenticConfig(ctx context.Context, box *summa42runtime.Box, home, sourceRepo string) (*ghtriage.AgenticConfig, string, error) {
	// F13 (C5.md:24): config errors fail closed. Returning nil, nil here
	// would silently downgrade a Project whose manifest says
	// agentic: required to the unsandboxed JSON stage, with no fallback
	// evidence. A broken active manifest therefore stops the command,
	// even before it is known whether that Project binds this repository:
	// the binding itself comes from the manifest that failed to verify.
	projects, err := project.New(box.Store, clock.System{}).List(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("list projects for agentic config: %w", err)
	}
	eng, _, err := project.LoadActivePolicyEngine(ctx, box.Store)
	if err != nil {
		return nil, "", fmt.Errorf("load active policy engine for agentic config: %w", err)
	}
	srcAbs, _ := filepath.Abs(sourceRepo)
	for _, p := range projects {
		if p.State != project.StateActive || strings.TrimSpace(p.ManifestSHA256) == "" {
			continue
		}
		_, m, _, err := project.New(box.Store, clock.System{}).VerifyActiveManifest(ctx, home, p.Slug, eng)
		if err != nil {
			return nil, "", fmt.Errorf("verify active manifest for project %s: %w", p.Slug, err)
		}
		for _, r := range m.Repositories {
			if abs, _ := filepath.Abs(r.LocalPath); abs == srcAbs && m.EffectiveAgenticMode() != project.AgenticOff {
				lim := m.EffectiveSandboxLimits()
				cfg := &ghtriage.AgenticConfig{
					Mode:                 m.EffectiveAgenticMode(),
					DockerBinary:         "docker",
					Image:                m.SandboxImage,
					AllowedPaths:         append([]string(nil), r.AllowedPaths...),
					AllowedPrefixes:      append([]string(nil), r.AllowedPrefixes...),
					PipelinePaths:        append([]string(nil), r.PipelinePaths...),
					AllowExecutableEdits: r.AllowExecutableEdits,
					Greenfield:           r.Sandbox.Greenfield,
					Limits: teb.ResourceLimits{
						PIDs:        lim.PIDs,
						MemoryBytes: lim.MemoryBytes,
						CPUs:        lim.CPUs,
						TmpfsBytes:  lim.TmpfsBytes,
						// F16 (C5.md:29): enforce the manifest's
						// workspace_quota_bytes as --ulimit fsize and
						// cap open files with --ulimit nofile. fsize
						// bounds any single file, not the aggregate
						// workspace; a real quota-backed volume is
						// left to F12.
						FileSizeBytes: lim.WorkspaceQuotaBytes,
						NoFile:        teb.DefaultNoFileLimit,
					},
					WallTime:             lim.WallDuration,
					CheckpointInterval:   2 * time.Minute,
					PublishMode:          r.Sandbox.PublishMode,
					MaxChangedPaths:      r.Sandbox.MaxChangedPaths,
					MaxDiffBytes:         r.Sandbox.MaxDiffBytes,
					MaxParallelSandboxes: r.Sandbox.MaxParallelSandboxes,
					Fetch: &teb.MediatedFetchConfig{
						DataClass: r.EffectiveDataClass(m.DataClass),
						Allowlist: append([]string(nil), r.Sandbox.FetchAllowlist...),
					},
					// F21 (C4.md:23): wire the registry proxy from
					// the manifest. Mode/prefixes come from
					// registry_allowlist, the data class is the
					// repository's effective class (private stays
					// cache-only), and in lockfile mode the
					// allowlist is derived from the pinned BaseSHA
					// commit objects, never the agent workspace.
					// BaseSHA itself is filled in per Attempt by
					// the implement path, which knows the accepted
					// plan's base; the loader fails closed without
					// it. Caps are the teb defaults (F00(c): own
					// per-Attempt budgets, not the model envelope).
					Registry: &teb.RegistryConfig{
						DataClass:   r.EffectiveDataClass(m.DataClass),
						Mode:        r.Sandbox.RegistryAllowlist.Mode,
						Prefixes:    append([]string(nil), r.Sandbox.RegistryAllowlist.Prefixes...),
						MaxRequests: teb.DefaultRegistryMaxRequests,
						MaxBytes:    teb.DefaultRegistryMaxBytes,
						ModulesLoader: func(loadCtx context.Context, baseSHA string) (map[string]bool, error) {
							if strings.TrimSpace(baseSHA) == "" {
								return nil, errors.New("registry lockfile allowlist requires the pinned BaseSHA")
							}
							return summa42runtime.LoadBaseRegistryAllowlist(loadCtx, srcAbs, strings.TrimSpace(baseSHA))
						},
					},
				}
				return cfg, p.Slug, nil
			}
		}
	}
	return nil, "", nil
}

// validationToolchainEnv names the colon-separated, absolute directories put in
// front of the validation user's fixed PATH when validation commands run (for
// example a Go toolchain's bin directory that the validation user can
// execute). The Box's own PATH is never used.
const validationToolchainEnv = "SUMMA42_VALIDATION_TOOLCHAIN_DIRS"

// validationConfig is the validation user and the per-command time limit.
type validationConfig struct {
	User     string
	Timeout  time.Duration
	LockPath string
}

// registerValidationFlags puts the validation flags on a flag set. The user
// is required (empty fails closed when the validator is built) and must be a
// dedicated account with no credentials, different from the model user.
func registerValidationFlags(flags *flag.FlagSet) {
	flags.String("validation-user", os.Getenv("SUMMA42_VALIDATION_USER"),
		"dedicated OS user validation commands (candidate code) run as via sudo -n -u (required; env SUMMA42_VALIDATION_USER; "+
			"must have no credentials and differ from the model user, the Box user and root; see scripts/setup-model-user.sh)")
	timeout := os.Getenv("SUMMA42_VALIDATION_TIMEOUT")
	if timeout == "" {
		timeout = repoworkspace.DefaultCommandTimeout.String()
	}
	flags.String("validation-timeout", timeout,
		"per-command validation time limit (env SUMMA42_VALIDATION_TIMEOUT; generous by default)")
	lock := os.Getenv("SUMMA42_VALIDATION_LOCK")
	flags.String("validation-lock", lock,
		"OS file lock serializing validation across Box processes (default: <state-dir>/validation.lock)")
}

func validationConfigFrom(flags *flag.FlagSet) (validationConfig, error) {
	cfg := validationConfig{User: strings.TrimSpace(flags.Lookup("validation-user").Value.String())}
	timeout, err := time.ParseDuration(flags.Lookup("validation-timeout").Value.String())
	if err != nil {
		return cfg, fmt.Errorf("--validation-timeout: %w", err)
	}
	if timeout <= 0 {
		return cfg, errors.New("--validation-timeout must be positive")
	}
	cfg.Timeout = timeout
	cfg.LockPath = strings.TrimSpace(flags.Lookup("validation-lock").Value.String())
	return cfg, nil
}

// validatorFor builds the validator that runs the validation commands as the
// validation user. It fails closed when no validation or reviewer user is configured.
func validatorFor(cfg validationConfig, modelUser, reviewerUser string) (*repoworkspace.Validator, error) {
	if strings.TrimSpace(reviewerUser) == "" {
		return nil, errors.New("validation: SUMMA42_REVIEW_MODEL_USER is required")
	}
	return repoworkspace.NewValidatorWithReviewer(cfg.User, modelUser, reviewerUser, splitPathList(os.Getenv(validationToolchainEnv)), cfg.Timeout, cfg.LockPath)
}

func splitPathList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ":") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// implementOutcome is the command's error for a Prepare result: busy when
// another claimant holds the implementation task, held (exit 4) when a
// candidate waits for the Owner's dependency decision (F24b).
func implementOutcome(result ghtriage.ImplementationResult) error {
	if result.Busy {
		return errBusy
	}
	if result.Held {
		return fmt.Errorf("%w: %s", errHeld, result.HeldReason)
	}
	if result.Record != nil && !result.Record.AllPassed {
		return fmt.Errorf("candidate %s recorded failing validation; independent acceptance remains pending", result.Record.CandidateSHA)
	}
	return nil
}
