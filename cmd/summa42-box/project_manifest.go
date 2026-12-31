package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// extractProjectFlag finds --project <slug> or --project=<slug> in args and
// returns the slug plus the remaining arguments in order.
func extractProjectFlag(args []string) (slug string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var val string
		matched := false
		switch {
		case arg == "--project":
			if i+1 >= len(args) {
				return "", nil, errors.New("--project requires a slug value")
			}
			i++
			val = args[i]
			matched = true
		case strings.HasPrefix(arg, "--project="):
			val = strings.TrimPrefix(arg, "--project=")
			matched = true
		}
		if matched {
			val = strings.TrimSpace(val)
			if val == "" {
				return "", nil, errors.New("--project value cannot be blank")
			}
			if slug != "" {
				return "", nil, errors.New("--project may be passed only once")
			}
			slug = val
			continue
		}
		rest = append(rest, arg)
	}
	return slug, rest, nil
}

// manifestArgsForProject verifies slug's signed manifest against disk and DB,
// then builds equivalent run-gh-intake, run-gh-pipeline, and run-worker argv.
// It also returns the verified Project's id, so callers scope the worker to
// exactly the Project whose manifest was verified — no second, independent
// lookup that could resolve the slug to a different Project.
func manifestArgsForProject(ctx context.Context, home string, cfg localconfig.Config, slug string, once bool) (intake, pipeline, worker []string, projID domain.ID, err error) {
	return manifestArgs(ctx, home, cfg, slug, once, true)
}

// manifestArgs is manifestArgsForProject with the base-commit resolution
// switchable: intake and worker argv do not need the clone, so expanding
// --project for those kinds must not fail on a missing base branch. Only
// the pipeline argv carries --source-sha (F62).
func manifestArgs(ctx context.Context, home string, cfg localconfig.Config, slug string, once, resolveBase bool) (intake, pipeline, worker []string, projID domain.ID, err error) {
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return nil, nil, nil, "", err
	}
	defer store.DB().Close()
	eng, _, err := project.LoadActivePolicyEngine(ctx, store)
	if err != nil {
		return nil, nil, nil, "", err
	}
	proj, m, _, err := project.New(store, clock.System{}).VerifyActiveManifest(ctx, home, slug, eng)
	if err != nil {
		return nil, nil, nil, "", err
	}
	missionID, _, err := purpose.New(store, clock.System{}).ActiveMission(ctx)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("read active Mission: %w", err)
	}
	intake, pipeline, worker, err = buildManifestArgs(proj, m, missionID, once)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if resolveBase {
		// F62: the plan stage refuses without a pinned base commit, and
		// the manifest names no commit, only a branch. Resolve the tip of
		// base_branch in the local clone on every expansion, which is
		// once per pass in every manifest loop; no fetch, no HEAD
		// fallback. A missing branch or unreadable clone fails this
		// Project's pass and no other.
		gh := manifestGitHubRepo(m)
		sha, err := resolveManifestBaseCommit(ctx, m.Project, gh)
		if err != nil {
			return nil, nil, nil, "", err
		}
		pipeline = append(pipeline, "--source-sha="+sha)
	}
	return intake, pipeline, worker, proj.ID, nil
}

// manifestGitHubRepo is the manifest's primary GitHub repository entry, the
// one buildManifestArgs maps to the run-* flags, or nil when there is none.
func manifestGitHubRepo(m project.Manifest) *project.RepositorySpec {
	for i := range m.Repositories {
		if m.Repositories[i].Host == project.HostGitHub {
			return &m.Repositories[i]
		}
	}
	return nil
}

// resolveManifestBaseCommit resolves refs/heads/<base_branch>^{commit} in
// the repository's local_path. Keeping that clone's base_branch up to date
// stays the Owner's job; this reads the local ref only.
func resolveManifestBaseCommit(ctx context.Context, slug string, gh *project.RepositorySpec) (string, error) {
	if gh == nil {
		return "", fmt.Errorf("project %s manifest has no GitHub repository entry", slug)
	}
	branch := strings.TrimSpace(gh.BaseBranch)
	ref := "refs/heads/" + branch
	if branch == "" {
		return "", fmt.Errorf("project %s manifest repository has no base_branch", slug)
	}
	if _, err := runManifestGit(ctx, gh.LocalPath, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("project %s base_branch %q is not a valid branch name: %w", slug, branch, err)
	}
	out, err := runManifestGit(ctx, gh.LocalPath, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("project %s base branch %s in %s: %w", slug, branch, gh.LocalPath, err)
	}
	sha := strings.TrimSpace(out)
	if !repoworkspace.FullCommit(sha) {
		return "", fmt.Errorf("project %s base branch %s in %s resolved to %q, not a full commit", slug, branch, gh.LocalPath, sha)
	}
	return sha, nil
}

// runManifestGit runs one read-only git command in dir with the same
// hardening as internal/repoworkspace's git calls: no hooks, no user or
// system config, no replace objects, bounded time.
func runManifestGit(ctx context.Context, dir string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	full := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-C", dir,
	}, args...)
	cmd := exec.CommandContext(runCtx, "git", full...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if i := strings.IndexByte(detail, '\n'); i >= 0 {
			detail = detail[:i]
		}
		if detail != "" {
			return "", fmt.Errorf("git %s: %s", args[0], detail)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.String(), nil
}

// resolveManifestFlagArgs expands --project <slug> into the argv for kind
// ("intake", "pipeline", or "worker"), rejecting conflicting manual flags.
func resolveManifestFlagArgs(ctx context.Context, slug string, rest []string, kind string) ([]string, error) {
	once := false
	var interval string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--once":
			once = true
		case strings.HasPrefix(a, "--interval="), strings.HasPrefix(a, "--poll-interval="):
			_, val, _ := strings.Cut(a, "=")
			interval = strings.TrimSpace(val)
		case a == "--interval", a == "--poll-interval":
			if i+1 >= len(rest) {
				return nil, fmt.Errorf("%s requires a duration value", a)
			}
			i++
			interval = strings.TrimSpace(rest[i])
		default:
			// Name the flag specifically: the generic message would
			// render "-project-id=..." without the double dash, and
			// this combination is the one callers hit most often.
			if name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); name == "project-id" {
				return nil, errors.New("--project cannot be combined with --project-id")
			}
			return nil, fmt.Errorf("--project cannot be combined with flag %q", a)
		}
	}
	if once && interval != "" {
		return nil, errors.New("--project: --once cannot be combined with an explicit interval")
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return nil, err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return nil, fmt.Errorf("load initialized Collective: %w", err)
	}
	intake, pipeline, worker, projID, err := manifestArgs(ctx, home, cfg, slug, once, kind == "pipeline")
	if err != nil {
		return nil, err
	}
	var argv []string
	intervalFlag := "--poll-interval"
	switch kind {
	case "intake":
		argv = intake
	case "pipeline":
		argv = pipeline
		// The pipeline's worker and recovery stages run as separate
		// invocations without the slug, so carry the verified id
		// explicitly (F05): without it the pipeline would lease and
		// recover across Projects.
		argv = append(argv, "--project-id="+string(projID))
		intervalFlag = "--interval"
	case "worker":
		argv = worker
		// The worker argv carries no Project scope of its own, so carry
		// the verified id explicitly (F05): without it runWorker would
		// re-look the raw --project value up by slug, which fails when
		// --project names an id and could resolve to a different
		// Project than the manifest was verified for. Same pattern as
		// the pipeline kind above and serve's single-project sections.
		argv = append(argv, "--project-id="+string(projID))
	default:
		return nil, fmt.Errorf("unsupported project manifest loop kind %q", kind)
	}
	if interval != "" {
		argv = setFlagValue(argv, intervalFlag, interval)
	}
	return argv, nil
}

func setFlagValue(argv []string, flagName, value string) []string {
	prefix := flagName + "="
	out := make([]string, 0, len(argv)+1)
	replaced := false
	for _, a := range argv {
		if strings.HasPrefix(a, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, a)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func buildManifestArgs(proj project.Project, m project.Manifest, missionID domain.ID, once bool) (intake, pipeline, worker []string, err error) {
	// M2-T3 maps the primary GitHub repository entry to single-repo run-* flags;
	// ADO worker wiring (M2-T4) and multi-repo serve loops (M2-T5) extend this.
	gh := manifestGitHubRepo(m)
	if gh == nil {
		return nil, nil, nil, fmt.Errorf("project %s manifest has no GitHub repository entry", m.Project)
	}
	modeFlag := func(poll string) []string {
		if once {
			return []string{"--once"}
		}
		return []string{"--interval=" + poll}
	}
	poll := strings.TrimSpace(gh.Intake.PollInterval)
	if poll == "" {
		poll = "30s"
	}
	intake = []string{
		"--mission=" + string(missionID),
		"--envelope=" + string(proj.EnvelopeID),
		"--repo=" + gh.Repository,
	}
	for _, login := range gh.Intake.Maintainers {
		intake = append(intake, "--maintainer="+login)
	}
	for _, c := range gh.CaseGrants.Capabilities {
		intake = append(intake, "--grant-capability="+c)
	}
	for _, a := range gh.CaseGrants.Actions {
		intake = append(intake, "--grant-action="+a)
	}
	for _, wc := range gh.CaseGrants.WorkCapabilities {
		intake = append(intake, "--work-capability="+wc)
	}
	if gh.Intake.BotLogin != "" {
		intake = append(intake, "--bot-login="+gh.Intake.BotLogin)
	}
	if gh.Intake.AutoGrantLabel != "" {
		intake = append(intake, "--auto-grant-label="+gh.Intake.AutoGrantLabel)
	}
	intake = append(intake,
		"--credential-file="+gh.CredentialFile,
		fmt.Sprintf("--max-steps=%d", m.Limits.MaxSteps),
		fmt.Sprintf("--remaining-budget=%d", m.Limits.RemainingBudget),
		"--poll-interval="+poll,
	)
	if once {
		intake = append(intake, "--once")
	}

	prodArgs := manifestModelArgv("model", m.Models.Producer)
	revArgs := manifestModelArgv("review-model", m.Models.Reviewer)
	pipeline = slices.Concat([]string{
		"--mission=" + string(missionID),
		"--source-repo=" + gh.LocalPath,
		"--source-repository=" + gh.Repository,
		"--repository=" + gh.Repository,
		"--base-branch=" + gh.BaseBranch,
		"--workspace-root=" + m.WorkspaceRoot,
		"--credential-file=" + gh.CredentialFile,
		fmt.Sprintf("--max-repairs=%d", m.Limits.MaxRepairs),
	}, prodArgs, revArgs, modeFlag(poll))
	for _, p := range gh.AllowedPrefixes {
		pipeline = append(pipeline, "--allowed-prefix="+p)
	}
	for _, p := range gh.AllowedPaths {
		pipeline = append(pipeline, "--allowed-path="+p)
	}
	for _, cf := range gh.ContextFiles {
		pipeline = append(pipeline, "--context-file="+cf)
	}
	if gh.ContextMaxBytes > 0 {
		pipeline = append(pipeline, fmt.Sprintf("--context-max-bytes=%d", gh.ContextMaxBytes))
	}
	if gh.PlanReadMode {
		pipeline = append(pipeline, "--plan-read-mode")
	}
	if gh.Sandbox.Greenfield {
		pipeline = append(pipeline, "--greenfield")
	}
	for _, cmdArgv := range gh.Validation.Commands {
		rawCmd, _ := json.Marshal(cmdArgv)
		pipeline = append(pipeline, "--validation-command-json="+string(rawCmd))
	}
	if gh.Validation.User != "" {
		pipeline = append(pipeline, "--validation-user="+gh.Validation.User)
	}
	if gh.Validation.Timeout != "" {
		pipeline = append(pipeline, "--validation-timeout="+gh.Validation.Timeout)
	}
	// F07: manifest mode never falls back to the ~/.summa42/fallback-reviewers.json
	// default. An empty value means no fallback list; loadFallbackReviewers
	// treats a missing file as none, and an empty path as missing.
	pipeline = append(pipeline, "--fallback-reviewers="+m.Models.FallbackReviewersFile)

	worker = slices.Concat([]string{
		"--workspace-root=" + m.WorkspaceRoot,
		"--poll-interval=" + poll,
		"--credential-file=" + gh.CredentialFile,
	}, prodArgs)
	if m.Limits.LeaseDuration != "" {
		worker = append(worker, "--lease-duration="+m.Limits.LeaseDuration)
	}
	if m.Limits.HeartbeatInterval != "" {
		worker = append(worker, "--heartbeat-interval="+m.Limits.HeartbeatInterval)
	}
	if m.Limits.MaxWallTime != "" {
		worker = append(worker, "--max-wall-time="+m.Limits.MaxWallTime)
	}
	if once {
		worker = append(worker, "--once")
	}
	return intake, pipeline, worker, nil
}

func manifestModelArgv(prefix string, m project.ModelSpec) []string {
	var out []string
	if m.Binary != "" {
		out = append(out, fmt.Sprintf("--%s-binary=%s", prefix, m.Binary))
	}
	if m.Timeout != "" {
		out = append(out, fmt.Sprintf("--%s-timeout=%s", prefix, m.Timeout))
	}
	if m.User != "" {
		out = append(out, fmt.Sprintf("--%s-user=%s", prefix, m.User))
	}
	for _, a := range m.Args {
		out = append(out, fmt.Sprintf("--%s-arg=%s", prefix, a))
	}
	for _, e := range m.EnvAllowlist {
		out = append(out, fmt.Sprintf("--%s-env=%s", prefix, e))
	}
	if m.CommandCodeModel != "" {
		out = append(out, fmt.Sprintf("--%s-commandcode=%s", prefix, m.CommandCodeModel))
	}
	if m.Profile != "" {
		out = append(out, fmt.Sprintf("--%s-profile=%s", prefix, m.Profile))
	}
	if m.Model != "" {
		out = append(out, fmt.Sprintf("--%s-name=%s", prefix, m.Model))
	}
	if m.ProfileDir != "" {
		out = append(out, fmt.Sprintf("--%s-profile-dir=%s", prefix, m.ProfileDir))
	}
	if m.AllowPaid {
		out = append(out, fmt.Sprintf("--%s-allow-paid", prefix))
	}
	if m.ZDR {
		out = append(out, fmt.Sprintf("--%s-zdr", prefix))
	}
	return out
}
