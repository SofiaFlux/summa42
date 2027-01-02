package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SofiaFlux/summa42/internal/adoeffects"
	"github.com/SofiaFlux/summa42/internal/adomcp"
	"github.com/SofiaFlux/summa42/internal/adoreview"
	"github.com/SofiaFlux/summa42/internal/bootstrap"
	"github.com/SofiaFlux/summa42/internal/capabilities"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/control"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/executors"
	"github.com/SofiaFlux/summa42/internal/feedbackgithub"
	"github.com/SofiaFlux/summa42/internal/fieldfeedback"
	"github.com/SofiaFlux/summa42/internal/ghissue"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/modelrun"
	"github.com/SofiaFlux/summa42/internal/notify"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/policy"
	"github.com/SofiaFlux/summa42/internal/project"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	"github.com/SofiaFlux/summa42/internal/scheduler"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflow"
)

const controlShutdownTimeout = 5 * time.Second

const (
	publishExecutorKind      = "ado-publish"
	publishCommentCapability = "ado.pr.comment"
	publishApproveCapability = "ado.pr.approve"
)

type controlLifecycle interface {
	Serve(net.Listener) error
	Close(context.Context) error
}

type startupMaterial struct {
	policyEngine   *policy.OPAEngine
	ownerPublicKey ed25519.PublicKey
}

type boxStatusProvider struct {
	box *summa42runtime.Box
}

func (p boxStatusProvider) Status(ctx context.Context) (control.StatusDTO, error) {
	if p.box == nil || p.box.Store == nil {
		return control.StatusDTO{}, errors.New("Box status provider is not configured")
	}
	var activeTasks, activeAttempts int
	if err := p.box.Store.DB().QueryRowContext(ctx,
		"SELECT count(*) FROM tasks WHERE state NOT IN ('SUCCEEDED', 'FAILED', 'CANCELLED', 'EXPIRED')",
	).Scan(&activeTasks); err != nil {
		return control.StatusDTO{}, err
	}
	if err := p.box.Store.DB().QueryRowContext(ctx,
		"SELECT count(*) FROM attempts WHERE lease_state = 'ACTIVE'",
	).Scan(&activeAttempts); err != nil {
		return control.StatusDTO{}, err
	}
	stateName := "DORMANT"
	if activeTasks != 0 || activeAttempts != 0 {
		stateName = "ACTIVE"
	}
	messages, undeliveredCount, err := notify.Undelivered(ctx, p.box.Store)
	if err != nil {
		return control.StatusDTO{}, err
	}
	var undelivered []control.UndeliveredNotificationDTO
	for _, m := range messages {
		undelivered = append(undelivered, control.UndeliveredNotificationDTO{EventKey: m.Key, Kind: m.Kind, State: m.State, UpdatedAt: m.UpdatedAt, LastError: m.LastError})
	}
	return control.StatusDTO{
		CollectiveID:     p.box.CollectiveID,
		State:            stateName,
		ActiveTasks:      activeTasks,
		ActiveAttempts:   activeAttempts,
		UndeliveredCount: undeliveredCount,
		Undelivered:      undelivered,
	}, nil
}

func serveControl(ctx context.Context, listener net.Listener, server controlLifecycle) error {
	if ctx == nil {
		return errors.New("control context is required")
	}
	if listener == nil {
		return errors.New("control listener is required")
	}
	if server == nil {
		return errors.New("control server is required")
	}
	defer listener.Close()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), controlShutdownTimeout)
		defer cancel()
		if err := server.Close(shutdownCtx); err != nil {
			return err
		}
		select {
		case err := <-serveErr:
			return err
		case <-shutdownCtx.Done():
			return shutdownCtx.Err()
		}
	}
}

func run(ctx context.Context) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	feedbackSink, err := buildFeedbackSink(cfg, "")
	if err != nil {
		return err
	}
	adoProvider, err := buildADOProviderFromEnv()
	if err != nil {
		return err
	}
	var capabilityProviders []capabilities.Provider
	if adoProvider != nil {
		capabilityProviders = append(capabilityProviders, adoProvider)
	}

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:           cfg.DatabasePath,
		EvidencePath:        cfg.EvidencePath,
		CollectiveID:        cfg.CollectiveID,
		OwnerPrincipalID:    cfg.OwnerPrincipalID,
		FieldFeedback:       cfg.FieldFeedback,
		FeedbackSink:        feedbackSink,
		PolicyEngine:        material.policyEngine,
		CapabilityProviders: capabilityProviders,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	if err := assessConfiguredProviders(ctx, box.Capabilities, adoProvider); err != nil {
		return fmt.Errorf("assess configured ADO capability provider: %w", err)
	}

	server, err := control.NewServer(control.ServerConfig{
		AuthToken:        cfg.ControlToken,
		OwnerPrincipalID: cfg.OwnerPrincipalID,
		OwnerPublicKey:   material.ownerPublicKey,
		ChallengeTTL:     2 * time.Minute,
	}, control.Dependencies{
		Status:        boxStatusProvider{box: box},
		Projects:      box.Projects,
		Envelopes:     box.Resources,
		Tasks:         box.Execution,
		Missions:      box.Purpose,
		Approvals:     box.Approvals,
		Feedback:      box.Feedback,
		Sanitizer:     box.Sanitizer,
		FieldObserver: box.FieldObserver,
		Experience:    box.Experience,
		Attempts:      box.Execution,
		Operations:    box.Operations,
		Shutdown:      box,
		Notifications: notify.Settler{Store: box.Store, Clock: box.Clock, Execution: box.Execution, Operations: box.Operations},
	})
	if err != nil {
		return fmt.Errorf("create control server: %w", err)
	}

	endpoint := strings.TrimSpace(os.Getenv("SUMMA42_CONTROL_ENDPOINT"))
	listener, err := control.ListenLocal(endpoint)
	if err != nil {
		return fmt.Errorf("listen on local control endpoint: %w", err)
	}

	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-box.ShutdownRequested():
			cancel()
		case <-serveCtx.Done():
		}
	}()
	return serveControl(serveCtx, listener, server)
}

func buildADOProviderFromEnv() (*adomcp.Provider, error) {
	command := strings.TrimSpace(os.Getenv("SUMMA42_ADO_MCP_COMMAND"))
	organization := strings.TrimSpace(os.Getenv("SUMMA42_ADO_ORGANIZATION"))
	if command == "" && organization == "" {
		return nil, nil
	}
	if command == "" || organization == "" {
		return nil, errors.New("ADO MCP requires both SUMMA42_ADO_MCP_COMMAND and SUMMA42_ADO_ORGANIZATION")
	}
	defaultProject := strings.TrimSpace(os.Getenv("SUMMA42_ADO_DEFAULT_PROJECT"))
	return adomcp.New(adomcp.Config{Command: command, Organization: organization, DefaultProject: defaultProject})
}

type publishSettings struct {
	mode        adoreview.PublishMode
	approvers   []domain.ID
	riskComment string
	riskApprove string
}

func publishSettingsFromEnv() (publishSettings, error) {
	mode := strings.TrimSpace(os.Getenv("SUMMA42_PUBLISH_MODE"))
	if mode == "" {
		mode = string(adoreview.PublishNone)
	}
	settings := publishSettings{mode: adoreview.PublishMode(mode)}
	switch settings.mode {
	case adoreview.PublishNone, adoreview.PublishComments, adoreview.PublishAll:
	default:
		return publishSettings{}, fmt.Errorf("unknown publish mode %q", mode)
	}
	for _, approver := range splitCSV(os.Getenv("SUMMA42_PUBLISH_APPROVERS")) {
		settings.approvers = append(settings.approvers, domain.ID(approver))
	}
	settings.riskComment = strings.TrimSpace(os.Getenv("SUMMA42_PUBLISH_RISK_COMMENT"))
	if settings.riskComment == "" {
		settings.riskComment = "LOW"
	}
	settings.riskApprove = strings.TrimSpace(os.Getenv("SUMMA42_PUBLISH_RISK_APPROVE"))
	if settings.mode == adoreview.PublishAll && settings.riskApprove == "" {
		return publishSettings{}, errors.New("publish-all mode requires an explicit approve risk")
	}
	return settings, nil
}

func buildAdoEffectProviders(adoProvider *adomcp.Provider) ([]operations.Provider, error) {
	if adoProvider == nil {
		return nil, nil
	}
	config := adoeffects.Config{
		Command:      strings.TrimSpace(os.Getenv("SUMMA42_ADO_MCP_COMMAND")),
		Organization: strings.TrimSpace(os.Getenv("SUMMA42_ADO_ORGANIZATION")),
	}
	read := adoeffects.ReadFunc(adoProvider.Call)
	commentProvider, err := adoeffects.NewCommentProvider(config, read)
	if err != nil {
		return nil, fmt.Errorf("construct ADO comment provider: %w", err)
	}
	voteProvider, err := adoeffects.NewVoteProvider(config, read)
	if err != nil {
		return nil, fmt.Errorf("construct ADO vote provider: %w", err)
	}
	return []operations.Provider{commentProvider, voteProvider}, nil
}

func buildPublishFromEnv(adoProvider *adomcp.Provider) (publishSettings, []operations.Provider, error) {
	settings, err := publishSettingsFromEnv()
	if err != nil {
		return publishSettings{}, nil, err
	}
	if adoProvider == nil {
		return publishSettings{}, nil, nil
	}
	providers, err := buildAdoEffectProviders(adoProvider)
	if err != nil {
		return publishSettings{}, nil, err
	}
	return settings, providers, nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func buildCopilotExecutorFromEnv(runAsUser string) (map[string]executors.Executor, error) {
	path := strings.TrimSpace(os.Getenv("SUMMA42_COPILOT_PATH"))
	if path == "" {
		return nil, nil
	}
	server := strings.TrimSpace(os.Getenv("SUMMA42_COPILOT_MCP_SERVER"))
	tools := splitCSV(os.Getenv("SUMMA42_COPILOT_TOOLS"))
	if len(tools) == 0 {
		tools = []string{"repo_pull_request", "repo_pull_request_org", "repo_pull_request_thread", "repo_file", "pipelines_build", "core_list_projects", "wit_work_item"}
	}
	timeout := 5 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("SUMMA42_COPILOT_TIMEOUT")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			return nil, fmt.Errorf("invalid SUMMA42_COPILOT_TIMEOUT %q", raw)
		}
		timeout = parsed
	}
	executor, err := executors.NewCopilotExecutor(executors.CopilotConfig{
		Path: path, RunAsUser: runAsUser, Model: strings.TrimSpace(os.Getenv("SUMMA42_COPILOT_MODEL")),
		MCPServer: server, AllowedTools: tools, Timeout: timeout,
		Environment: copilotEnvironmentFromOS(),
	})
	if err != nil {
		return nil, err
	}
	return map[string]executors.Executor{"copilot": executor}, nil
}

// copilotEnvAllowlist deliberately omits GH_TOKEN and GITHUB_TOKEN: the agentic
// Copilot child must not hold GitHub write credentials. PATH, TMPDIR, TMP and
// TEMP are omitted too: the launcher fixes the model's PATH and gives it its own
// tmp, and the Box's values point at directories the model user cannot use.
var copilotEnvAllowlist = []string{
	"COPILOT_MODEL", "COPILOT_GITHUB_TOKEN",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// copilotEnvironmentFromOS snapshots the allowlisted OS vars into the child
// environment at build time. Absent vars are omitted, never empty-string injected.
func copilotEnvironmentFromOS() map[string]string {
	env := make(map[string]string, len(copilotEnvAllowlist))
	for _, key := range copilotEnvAllowlist {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	return env
}

type capabilityAssessor interface {
	AssessProvider(context.Context, string) ([]capabilities.Assessment, error)
}

func assessConfiguredProviders(ctx context.Context, assessor capabilityAssessor, provider *adomcp.Provider) error {
	if provider == nil {
		return nil
	}
	if assessor == nil {
		return errors.New("capability assessor is required")
	}
	_, err := assessor.AssessProvider(ctx, provider.Name())
	return err
}

var (
	deprecationNotices sync.Map // env var name -> logged
	feedbackWarnOnce   sync.Once
	diagWriter         io.Writer = os.Stderr
)

// tokenFileFromFlagOrEnv prefers --credential-file; envName is a deprecated
// alias that logs once.
func tokenFileFromFlagOrEnv(credentialFile, envName string) string {
	if file := strings.TrimSpace(credentialFile); file != "" {
		return file
	}
	file := strings.TrimSpace(os.Getenv(envName))
	if file != "" {
		if _, logged := deprecationNotices.LoadOrStore(envName, true); !logged {
			fmt.Fprintf(diagWriter, "%s is deprecated: use --credential-file\n", envName)
		}
	}
	return file
}

func feedbackTokenFile(credentialFile string) string {
	return tokenFileFromFlagOrEnv(credentialFile, "SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE")
}

func buildFeedbackSink(cfg localconfig.Config, credentialFile string) (fieldfeedback.Sink, error) {
	if !cfg.FieldFeedback.Enabled || cfg.FieldFeedback.Mode == localconfig.FeedbackModeLocalOnly {
		return nil, nil
	}
	switch cfg.FieldFeedback.Provider {
	case "github":
		tokenFile := feedbackTokenFile(credentialFile)
		if tokenFile == "" {
			return nil, errors.New("GitHub feedback export requires --credential-file (or the deprecated SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE)")
		}
		botLogin := strings.TrimSpace(os.Getenv("SUMMA42_FEEDBACK_GITHUB_BOT_LOGIN"))
		if botLogin == "" {
			feedbackWarnOnce.Do(func() {
				fmt.Fprintln(diagWriter, "SUMMA42_FEEDBACK_GITHUB_BOT_LOGIN is not set: feedback marker reconciliation accepts issues from any author")
			})
		}
		apiBaseURL := strings.TrimSpace(os.Getenv("SUMMA42_FEEDBACK_GITHUB_API_BASE_URL"))
		sink, err := feedbackgithub.NewSink(feedbackgithub.Config{
			APIBaseURL:       apiBaseURL,
			Repository:       cfg.FieldFeedback.Destination,
			BotLogin:         botLogin,
			CredentialSource: feedbackgithub.FileCredentialSource{Path: tokenFile},
		})
		if err != nil {
			return nil, fmt.Errorf("configure GitHub feedback sink: %w", err)
		}
		return sink, nil
	default:
		return nil, fmt.Errorf("unsupported field feedback provider %q", cfg.FieldFeedback.Provider)
	}
}

func loadStartupMaterial(ctx context.Context, cfg localconfig.Config) (startupMaterial, error) {
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return startupMaterial{}, fmt.Errorf("open canonical state for startup: %w", err)
	}
	defer store.DB().Close()

	var (
		policySetID      domain.ID
		moduleName       string
		module           []byte
		policyHash       string
		capabilitiesHash string
		policySigner     sql.NullString
		policySignature  []byte
	)
	if err := store.DB().QueryRowContext(ctx,
		"SELECT policy_set_id, module_name, module, policy_hash, capabilities_hash, signer_principal_id, signature FROM policy_sets WHERE active = 1",
	).Scan(&policySetID, &moduleName, &module, &policyHash, &capabilitiesHash, &policySigner, &policySignature); err != nil {
		return startupMaterial{}, fmt.Errorf("load active policy set: %w", err)
	}
	if err := verifyConstitutionSignature(ctx, store.DB()); err != nil {
		return startupMaterial{}, err
	}
	// Bootstrap-created sets are unsigned (v1, and v2 at init); only a set
	// activated by `summa42 policy upgrade` carries an Owner signature.
	if len(policySignature) > 0 {
		if err := verifyPolicySetSignature(ctx, store.DB(), cfg.OwnerPrincipalID, policySigner.String, policySignature, policySetID, policyHash, capabilitiesHash); err != nil {
			return startupMaterial{}, err
		}
	}
	if policySetID != cfg.ActivePolicySetID {
		return startupMaterial{}, fmt.Errorf("active policy set %s does not match config %s", policySetID, cfg.ActivePolicySetID)
	}
	engine := policy.NewOPAEngine(policy.OPAConfig{
		ModuleName:    moduleName,
		Module:        string(module),
		PolicySetID:   policySetID,
		PolicySetHash: policyHash,
	})
	metadata, err := engine.Metadata()
	if err != nil {
		return startupMaterial{}, fmt.Errorf("validate active policy set: %w", err)
	}
	if metadata.PolicyCapabilitiesHash != capabilitiesHash {
		return startupMaterial{}, errors.New("active policy capability profile does not match the runtime safe profile")
	}

	var publicKey []byte
	if err := store.DB().QueryRowContext(ctx,
		"SELECT public_key FROM principals WHERE principal_id = ? AND principal_kind = 'OWNER'",
		cfg.OwnerPrincipalID,
	).Scan(&publicKey); err != nil {
		return startupMaterial{}, fmt.Errorf("load Owner public key: %w", err)
	}
	if len(publicKey) != ed25519.PublicKeySize {
		return startupMaterial{}, fmt.Errorf("Owner public key has invalid size %d", len(publicKey))
	}
	return startupMaterial{
		policyEngine:   engine,
		ownerPublicKey: append(ed25519.PublicKey(nil), publicKey...),
	}, nil
}

// verifyConstitutionSignature checks that the active constitution's bytes hash
// to its recorded content hash and carry a valid signature by the Constitutional
// Root principal recorded in collective_metadata.
func verifyConstitutionSignature(ctx context.Context, db *sql.DB) error {
	var (
		content, signature, rootKey []byte
		contentHash                 string
		signerID, rootID            domain.ID
	)
	if err := db.QueryRowContext(ctx, `
		SELECT c.content, c.content_hash, c.signature, c.signer_principal_id, m.constitutional_root_principal_id, p.public_key
		FROM constitutions c
		JOIN collective_metadata m ON m.active_constitution_version = c.version
		JOIN principals p ON p.principal_id = m.constitutional_root_principal_id
		WHERE c.active = 1`,
	).Scan(&content, &contentHash, &signature, &signerID, &rootID, &rootKey); err != nil {
		return fmt.Errorf("load active constitution: %w", err)
	}
	digest := sha256.Sum256(content)
	if hex.EncodeToString(digest[:]) != contentHash {
		return errors.New("active constitution content does not match its recorded hash")
	}
	if signerID != rootID || len(rootKey) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(rootKey), digest[:], signature) {
		return errors.New("active constitution signature is not a valid Constitutional Root signature")
	}
	return nil
}

// verifyPolicySetSignature checks an Owner-signed policy set against the
// Collective Owner's public key.
func verifyPolicySetSignature(ctx context.Context, db *sql.DB, ownerID domain.ID, signerID string, signature []byte, policySetID domain.ID, policyHash, capabilitiesHash string) error {
	if domain.ID(signerID) != ownerID {
		return fmt.Errorf("active policy set %s is signed by %q, not the Collective Owner", policySetID, signerID)
	}
	var ownerKey []byte
	if err := db.QueryRowContext(ctx,
		"SELECT public_key FROM principals WHERE principal_id = ? AND principal_kind = 'OWNER'", ownerID,
	).Scan(&ownerKey); err != nil {
		return fmt.Errorf("load Owner public key for policy set signature: %w", err)
	}
	digest := bootstrap.PolicySetSigningDigest(policy.Profile{PolicySetID: policySetID, PolicyHash: policyHash, CapabilitiesHash: capabilitiesHash})
	if len(ownerKey) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(ownerKey), digest, signature) {
		return fmt.Errorf("active policy set %s signature is invalid", policySetID)
	}
	return nil
}

// subcommands maps each run-* name (and its run-repo-* alias) to its command.
var subcommands = map[string]func(context.Context, []string) error{
	"serve":                  runServe,
	"run-notifier":           runNotifier,
	"run-worker":             runWorker,
	"run-observer":           runObserver,
	"run-inbox-intake":       runInboxIntake,
	"run-gh-intake":          runGHIntake,
	"run-repo-intake":        runGHIntake,
	"run-driver":             runDriver,
	"run-gh-triage-driver":   runGHTriageDriver,
	"run-repo-triage-driver": runGHTriageDriver,
	"run-gh-triage-review":   runGHTriageReview,
	"run-repo-triage-review": runGHTriageReview,
	"run-gh-plan":            runGHPlan,
	"run-repo-plan":          runGHPlan,
	"run-gh-plan-review":     runGHPlanReview,
	"run-repo-plan-review":   runGHPlanReview,
	"run-gh-implement":       runGHImplement,
	"run-repo-implement":     runGHImplement,
	"block-cases":            runBlockCases,
	"cancel-tasks":           runCancelTasks,
	"run-gh-publish":         runGHPublish,
	"run-repo-publish":       runGHPublish,
	"run-gh-code-review":     runGHCodeReview,
	"run-repo-code-review":   runGHCodeReview,
	"run-gh-pipeline":        runGHPipeline,
	"run-repo-pipeline":      runGHPipeline,
	"run-final-verifier":     runFinalVerifier,
	"large-work-report":      runLargeWorkReport,
}

// registerIsolationProbe makes the first launch for each dedicated user (model
// and validation) check, as that user, that the Box's secrets are unreadable.
// Best effort only in the sense that a Box that cannot load its configuration
// cannot run a model either (every command loads it again and fails).
func registerIsolationProbe() {
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return
	}
	boxHome, _ := os.UserHomeDir()
	required, optional := isolationProbePaths(home, cfg, boxHome)
	modelrun.RegisterProbe(required, optional)
}

// isolationProbePaths lists the secret files by full path, because `test -r
// DIR` only reads the directory's own bit and says nothing about the files
// inside. Required paths must exist; optional ones are only checked when
// present.
func isolationProbePaths(home string, cfg localconfig.Config, boxHome string) (required, optional []string) {
	keys := filepath.Join(home, "keys")
	required = []string{home, keys, cfg.DatabasePath, cfg.EvidencePath, filepath.Join(home, "config.json")}
	if entries, err := os.ReadDir(keys); err == nil {
		for _, entry := range entries {
			required = append(required, filepath.Join(keys, entry.Name()))
		}
	}
	optional = []string{filepath.Join(keys, "owner.key"), cfg.DatabasePath + "-wal", cfg.DatabasePath + "-shm"}
	for _, name := range []string{"github_token", "gh-app.pem", "gh-app.json", "discord_auth.json", "discord_webhook", "openrouter_key"} {
		optional = append(optional, filepath.Join(home, name))
	}
	if boxHome != "" {
		optional = append(optional, filepath.Join(boxHome, ".config", "gh"), filepath.Join(boxHome, ".config", "gh", "hosts.yml"))
	}
	return required, optional
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	registerIsolationProbe()
	registerEmergencyGate()
	if len(os.Args) > 1 {
		if command, ok := subcommands[os.Args[1]]; ok {
			code := exitStatus(command(ctx, os.Args[2:]), os.Stderr)
			stop()
			os.Exit(code)
		}
		if strings.HasPrefix(os.Args[1], "run-") {
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
			os.Exit(1)
		}
	}
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type workerFlags struct {
	once              bool
	workspaceRoot     string
	credentialFile    string
	pollInterval      time.Duration
	leaseDuration     time.Duration
	heartbeatInterval time.Duration
	maxWallTime       time.Duration
	modelConfig       climodel.Config
	// projectSlug is the raw --project value whose signed manifest the argv
	// was expanded from, if any (a slug or, since thread 9, an id).
	// projectID is the verified id of that Project, carried out of the
	// manifest expansion as --project-id, or the --project-id passed by
	// multi-project serve. runWorker resolves projectID to a Project and
	// scopes the scheduler to it (F05); there is no second lookup by
	// slug, which could resolve the raw value to a different Project
	// than the manifest was verified for. Running a manifest-less
	// Project is not a flag: only the coordinator can opt in, through
	// withManifestlessOptIn on the pass context (thread 23).
	projectSlug string
	projectID   domain.ID
}

// manifestlessOptInKey marks a context whose run-worker pass may run a
// Project with no applied manifest (thread 15). It is deliberately not a
// CLI flag (thread 23): an operator's run-worker --project-id of a
// manifest-less Project always fails closed, and only the serve
// coordinator — which lists the Project from the store itself — can set
// it, for its worker-only pass under the collective defaults.
type manifestlessOptInKey struct{}

// withManifestlessOptIn returns ctx with the manifest-less opt-in set.
func withManifestlessOptIn(ctx context.Context) context.Context {
	return context.WithValue(ctx, manifestlessOptInKey{}, true)
}

// manifestlessOptIn reports whether ctx carries the coordinator's opt-in.
func manifestlessOptIn(ctx context.Context) bool {
	v, _ := ctx.Value(manifestlessOptInKey{}).(bool)
	return v
}

// scopedCursors keeps each scope's round-robin cursor across run-worker
// --once passes in this process (thread 26). Serve's coordinator runs every
// pass in-process with a fresh scheduler, whose cursor would start empty
// and always favour the Project's own task over project-less work, so
// project-less work (feedback emits, control-API tasks) could wait
// indefinitely behind a busy Project. Keyed by the state database and the
// scope's Project id, so two Collectives in one process never share one.
// An unscoped pass uses scope "" (F06), so a quiet Project is not starved
// by a busy one across unscoped passes either: run-gh-pipeline --interval
// without --project-id (as section-marker serve --pipeline runs it, the
// deploy/summa42-serve.sh setup) calls an unscoped run-worker --once in
// this process on every pass.
type scopedCursorKey struct {
	statePath string
	scope     domain.ID
}

var scopedCursors = struct {
	sync.Mutex
	m map[scopedCursorKey]domain.ID
}{m: map[scopedCursorKey]domain.ID{}}

func loadScopedCursor(key scopedCursorKey) domain.ID {
	scopedCursors.Lock()
	defer scopedCursors.Unlock()
	return scopedCursors.m[key]
}

func saveScopedCursor(key scopedCursorKey, cursor domain.ID) {
	scopedCursors.Lock()
	defer scopedCursors.Unlock()
	scopedCursors.m[key] = cursor
}

func parseWorkerArgs(args []string) (once bool, workspaceRoot, credentialFile string, pollInterval, leaseDuration time.Duration, modelConfig climodel.Config, err error) {
	wf, err := parseWorkerFlagsCtx(context.Background(), args)
	return wf.once, wf.workspaceRoot, wf.credentialFile, wf.pollInterval, wf.leaseDuration, wf.modelConfig, err
}

func parseWorkerFlagsCtx(ctx context.Context, args []string) (workerFlags, error) {
	slug, rest, err := extractProjectFlag(args)
	if err != nil {
		return workerFlags{}, err
	}
	if slug != "" {
		// --project expands through the signed manifest, which rewrites
		// the argv and appends --project-id=<verified id>, parsed into
		// wf.projectID below; a --project-id in the same invocation is
		// refused by resolveManifestFlagArgs instead of being silently
		// dropped by that rewrite.
		args, err = resolveManifestFlagArgs(ctx, slug, rest, "worker")
		if err != nil {
			return workerFlags{}, err
		}
	}
	var wf workerFlags
	wf.projectSlug = slug
	var projectID string
	flags := flag.NewFlagSet("run-worker", flag.ContinueOnError)
	flags.BoolVar(&wf.once, "once", false, "run one scheduler pass and exit")
	flags.StringVar(&wf.workspaceRoot, "workspace-root", "", "absolute directory for attempt workspaces")
	flags.StringVar(&wf.credentialFile, "credential-file", "", "private GitHub token file for feedback export (preferred over SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE)")
	flags.StringVar(&projectID, "project-id", "", "restrict this worker to one Project id (set by multi-project serve; cannot be combined with --project)")
	flags.DurationVar(&wf.pollInterval, "poll-interval", 30*time.Second, "interval between scheduler polls")
	flags.DurationVar(&wf.leaseDuration, "lease-duration", 0, "attempt lease duration (0 uses Box default)")
	flags.DurationVar(&wf.heartbeatInterval, "heartbeat-interval", 0, "attempt lease-renewal heartbeat interval (0 disables renewal)")
	flags.DurationVar(&wf.maxWallTime, "max-wall-time", 0, "maximum wall time for a heartbeat-renewed attempt (0 keeps no separate wall-time cap)")
	registerTriageModelFlags(flags, "model binary classifying a triage issue")
	if err := flags.Parse(args); err != nil {
		return workerFlags{}, err
	}
	// A set-but-blank --project-id must not silently un-scope the
	// worker (F05 review): --project-id= or --project-id "  " would
	// otherwise leave wf.projectID empty and lease every Project's
	// tasks. flags.Visit reports only flags that were actually set.
	projectIDSet := false
	flags.Visit(func(fl *flag.Flag) {
		if fl.Name == "project-id" {
			projectIDSet = true
		}
	})
	if projectIDSet && strings.TrimSpace(projectID) == "" {
		return workerFlags{}, errors.New("run-worker --project-id cannot be blank")
	}
	if strings.TrimSpace(projectID) != "" {
		wf.projectID = domain.ID(strings.TrimSpace(projectID))
	}
	if wf.pollInterval <= 0 {
		return workerFlags{}, errors.New("run-worker requires a positive --poll-interval")
	}
	if wf.leaseDuration < 0 {
		return workerFlags{}, errors.New("run-worker requires a non-negative --lease-duration")
	}
	if wf.heartbeatInterval < 0 || wf.maxWallTime < 0 {
		return workerFlags{}, errors.New("run-worker requires non-negative --heartbeat-interval and --max-wall-time")
	}
	if (wf.heartbeatInterval > 0) != (wf.maxWallTime > 0) {
		return workerFlags{}, errors.New("run-worker requires both --heartbeat-interval and --max-wall-time together")
	}
	if strings.TrimSpace(wf.workspaceRoot) == "" {
		return workerFlags{}, errors.New("run-worker requires --workspace-root")
	}
	if wf.modelConfig, err = triageModelConfig(flags); err != nil {
		return workerFlags{}, err
	}
	if wf.heartbeatInterval > 0 {
		effectiveLease := wf.leaseDuration
		if effectiveLease == 0 {
			if wf.modelConfig.Timeout > 0 {
				effectiveLease = wf.modelConfig.Timeout + 5*time.Minute
			} else {
				effectiveLease = summa42runtime.DefaultLeaseDuration
			}
		}
		if wf.heartbeatInterval > effectiveLease/2 {
			return workerFlags{}, fmt.Errorf("run-worker --heartbeat-interval (%s) must be at most half the effective lease duration (%s)", wf.heartbeatInterval, effectiveLease)
		}
	}
	if err := checkStandaloneRoleDistinct(ctx, "producer", wf.modelConfig.RunAsUser); err != nil {
		return workerFlags{}, err
	}
	return wf, nil
}

// registerTriageModelFlags puts the three model flags on a flag set, so the
// worker and the review subcommand take the same one and cannot drift onto
// different models. binaryUse names what the binary is for, because it is the
// only part of the default that differs between them.
//
// The defaults are codex-shaped: binary codex with args ["exec"], the prompt on
// stdin and nothing else. Bare codex with a piped stdin exits immediately
// demanding a terminal (it launches the interactive TUI), while codex exec
// with no prompt argument reads the instructions from stdin per its own help,
// so the adapter's stdin contract reaches a working invocation only with the
// exec default in place. A binary that is not codex gets no default arguments:
// anyone pointing --model-binary at something else must set --model-arg
// explicitly, and whatever was explicitly passed is used exactly as passed,
// with nothing prepended.
func registerTriageModelFlags(flags *flag.FlagSet, binaryUse string) {
	registerModelFlagsWithEnv(flags, "model", binaryUse, "SUMMA42_MODEL_USER")
}

// registerReviewModelFlags configures a single-stage review subcommand whose
// --model-user defaults to SUMMA42_REVIEW_MODEL_USER.
func registerReviewModelFlags(flags *flag.FlagSet, binaryUse string) {
	registerModelFlagsWithEnv(flags, "model", binaryUse, "SUMMA42_REVIEW_MODEL_USER")
}

// registerModelFlags is registerTriageModelFlags under another flag prefix, so
// run-gh-pipeline can take a second model (--review-model-*) with the same
// types, defaults and credential checks.
func registerModelFlags(flags *flag.FlagSet, prefix, binaryUse string) {
	envName := "SUMMA42_MODEL_USER"
	if prefix == "review-model" {
		envName = "SUMMA42_REVIEW_MODEL_USER"
	}
	registerModelFlagsWithEnv(flags, prefix, binaryUse, envName)
}

func registerModelFlagsWithEnv(flags *flag.FlagSet, prefix, binaryUse, userEnv string) {
	flags.String(prefix+"-binary", "codex", binaryUse+", which must read the prompt on stdin (defaults are codex-shaped: codex + exec)")
	flags.String(prefix+"-timeout", "30m", "per-invocation model timeout (model answers can take minutes; leases are derived from it)")
	flags.String(prefix+"-user", os.Getenv(userEnv),
		"dedicated OS user model processes run as via sudo -n -u (required; env "+userEnv+"; "+
			"must not be root or the Box user; see scripts/setup-model-user.sh)")
	flags.Var(&modelArgs{}, prefix+"-arg",
		"argument passed to the model binary before the prompt, repeatable and in order "+
			"(the prompt is on stdin; when unset and the binary is codex this defaults to \"exec\"; "+
			"a binary that is not codex takes no default arguments, so set this flag explicitly)")
	flags.Var(&modelEnv{}, prefix+"-env",
		"name of a Box environment variable forwarded to the model process, repeatable "+
			"(the model otherwise gets only PATH, LANG and its own HOME and TMPDIR; GitHub and Box credentials are rejected)")
	flags.String(prefix+"-commandcode", "",
		"Command Code model id: runs the cmd binary with arguments the Box builds (plan mode, no session; --"+prefix+"-arg is refused)")
	flags.String(prefix+"-profile", "",
		"harness profile name (agy, claude, codex, gemini, qwen, copilot, opencode, ollama, or one in --"+prefix+"-profile-dir): the Box builds the "+
			"whole argv, prompt delivery and answer parsing; --"+prefix+"-arg, --"+prefix+"-commandcode, --"+prefix+"-zdr and --"+prefix+"-allow-paid are refused with it")
	flags.String(prefix+"-name", "", "model id passed to the --"+prefix+"-profile harness")
	flags.String(prefix+"-profile-dir", "", "directory of owner-added harness profiles (default: SUMMA42_HOME/model-profiles)")
	flags.Bool(prefix+"-allow-paid", os.Getenv("SUMMA42_ALLOW_PAID_MODELS") == "1",
		"allow a Command Code model that is not free (env SUMMA42_ALLOW_PAID_MODELS=1; free models only by default)")
	flags.Bool(prefix+"-zdr", os.Getenv("SUMMA42_MODEL_ZDR") == "1",
		"Command Code zero data retention, CMD_ZDR=1 (env SUMMA42_MODEL_ZDR=1; free models do not offer it)")
}

// modelEnv collects the repeatable --model-env names and rejects credentials
// at parse time.
type modelEnv struct{ names []string }

func (m *modelEnv) String() string { return strings.Join(m.names, ",") }

func (m *modelEnv) Set(value string) error {
	if value == "GITHUB_TOKEN" || value == "GH_TOKEN" || strings.Contains(value, "SUMMA42_") {
		return errors.New("model environment may not carry GitHub or Box credentials")
	}
	m.names = append(m.names, value)
	return nil
}

func (m *modelEnv) Get() any { return append([]string(nil), m.names...) }

// modelArgs collects a repeatable string flag, so --model-arg exec --model-arg -
// reaches the binary as two arguments in the order they were written. flag's own
// String collects only the last occurrence, which is the wrong answer for a
// subcommand plus its arguments. Set records that the flag was passed at all,
// so triageModelConfig can tell "the user passed arguments" apart from "the
// default empty": the codex exec default applies only to the latter, and an
// explicit argument list is used exactly as passed, with nothing prepended.
type modelArgs struct {
	args []string
	set  bool
}

func (m *modelArgs) String() string { return strings.Join(m.args, " ") }

func (m *modelArgs) Set(value string) error {
	m.set = true
	m.args = append(m.args, value)
	return nil
}

// Get is what triageModelConfig reads: the flag package hands a Getter its
// underlying value, so a []string reaches the config without a second parse of
// the argument list.
func (m *modelArgs) Get() any { return append([]string(nil), m.args...) }

// triageModelConfig reads the model flags off any flag set, so run-worker,
// run-gh-triage-driver and run-gh-triage-review agree on the model; the flag
// set must have registered all of them. A flag value that cannot be honoured
// is a configuration mistake and stays a startup error: the degradation in
// triageModelAdapter covers a model binary that is not on PATH, never an
// unparseable or blank value. The errors name the flag rather than the
// command, because the flag sets that call this are not all run-worker's and
// a rejected value must not be reported against the wrong subcommand.
func triageModelConfig(flags *flag.FlagSet) (climodel.Config, error) {
	return prefixedModelConfigWithEnv(flags, "model", "SUMMA42_MODEL_USER")
}

func reviewModelConfig(ctx context.Context, flags *flag.FlagSet) (climodel.Config, error) {
	cfg, err := prefixedModelConfigWithEnv(flags, "model", "SUMMA42_REVIEW_MODEL_USER")
	if err != nil {
		return climodel.Config{}, err
	}
	if err := checkStandaloneRoleDistinct(ctx, "reviewer", cfg.RunAsUser); err != nil {
		return climodel.Config{}, err
	}
	return cfg, nil
}

// prefixedModelConfig is triageModelConfig for the flags registerModelFlags put under prefix.
func prefixedModelConfig(flags *flag.FlagSet, prefix string) (climodel.Config, error) {
	envName := "SUMMA42_MODEL_USER"
	if prefix == "review-model" {
		envName = "SUMMA42_REVIEW_MODEL_USER"
	}
	return prefixedModelConfigWithEnv(flags, prefix, envName)
}

func prefixedModelConfigWithEnv(flags *flag.FlagSet, prefix, userEnv string) (climodel.Config, error) {
	binaryFlag := flags.Lookup(prefix + "-binary")
	if binaryFlag == nil {
		return climodel.Config{}, errors.New("model flags are not registered: --" + prefix + "-binary is missing from the flag set")
	}
	timeoutFlag := flags.Lookup(prefix + "-timeout")
	if timeoutFlag == nil {
		return climodel.Config{}, errors.New("model flags are not registered: --" + prefix + "-timeout is missing from the flag set")
	}
	argsFlag := flags.Lookup(prefix + "-arg")
	if argsFlag == nil {
		return climodel.Config{}, errors.New("model flags are not registered: --" + prefix + "-arg is missing from the flag set")
	}
	binary := binaryFlag.Value.String()
	timeout := timeoutFlag.Value.String()
	if strings.TrimSpace(binary) == "" {
		return climodel.Config{}, fmt.Errorf("--%s-binary must not be blank, got %q", prefix, binary)
	}
	duration, err := time.ParseDuration(timeout)
	if err != nil {
		return climodel.Config{}, fmt.Errorf("parse --%s-timeout: %w", prefix, err)
	}
	if duration <= 0 {
		return climodel.Config{}, fmt.Errorf("--%s-timeout must be positive, got %q", prefix, timeout)
	}
	getter, ok := argsFlag.Value.(flag.Getter)
	if !ok {
		return climodel.Config{}, fmt.Errorf("--%s-arg does not collect values from the flag set", prefix)
	}
	args, ok := getter.Get().([]string)
	if !ok {
		return climodel.Config{}, fmt.Errorf("--%s-arg does not collect values from the flag set", prefix)
	}
	// Bare codex with a piped stdin exits immediately demanding a terminal,
	// while codex exec reads the prompt from stdin, so the default invocation
	// has to be codex + exec for the adapter's stdin contract to work. The
	// default applies only when no --model-arg was explicitly passed and the
	// binary resolves to codex: anything explicitly passed is used exactly as
	// passed, and a binary that is not codex gets no injected arguments.
	explicit := false
	if collected, ok := argsFlag.Value.(*modelArgs); ok {
		explicit = collected.set
	}
	commandCode := strings.TrimSpace(flags.Lookup(prefix + "-commandcode").Value.String())
	if commandCode != "" && !explicitBinary(flags, prefix) {
		binary = "cmd"
	}
	profile := strings.TrimSpace(flags.Lookup(prefix + "-profile").Value.String())
	profileDir := strings.TrimSpace(flags.Lookup(prefix + "-profile-dir").Value.String())
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return climodel.Config{}, fmt.Errorf("--%s-profile-dir: %w", prefix, err)
	}
	if profileDir == "" {
		profileDir = filepath.Join(home, "model-profiles")
	}
	if profile != "" && !explicitBinary(flags, prefix) {
		defaultBinary, err := climodel.ProfileBinary(profile, profileDir)
		if err != nil {
			return climodel.Config{}, fmt.Errorf("--%s-profile: %w", prefix, err)
		}
		binary = defaultBinary
	}
	if !explicit && commandCode == "" && profile == "" && filepath.Base(binary) == "codex" {
		args = []string{"exec"}
	}
	userFlag := flags.Lookup(prefix + "-user")
	if userFlag == nil {
		return climodel.Config{}, errors.New("model flags are not registered: --" + prefix + "-user is missing from the flag set")
	}
	runAs := strings.TrimSpace(userFlag.Value.String())
	if runAs == "" {
		return climodel.Config{}, fmt.Errorf("--%s-user is required (set --%s-user or %s)", prefix, prefix, userEnv)
	}
	if _, err := climodel.ResolveRunAsUser(runAs); err != nil {
		return climodel.Config{}, fmt.Errorf("--%s-user: %w", prefix, err)
	}
	var envNames []string
	if envFlag := flags.Lookup(prefix + "-env"); envFlag != nil {
		envNames, _ = envFlag.Value.(flag.Getter).Get().([]string)
	}
	allowPaid, _ := flags.Lookup(prefix + "-allow-paid").Value.(flag.Getter).Get().(bool)
	zdr, _ := flags.Lookup(prefix + "-zdr").Value.(flag.Getter).Get().(bool)
	return climodel.Config{RunAsUser: runAs, Binary: binary, Args: args, Timeout: duration, EnvAllowlist: envNames, CommandCodeModel: commandCode, AllowPaid: allowPaid, ZDR: zdr,
		Profile: profile, ProfileModel: strings.TrimSpace(flags.Lookup(prefix + "-name").Value.String()), ProfileDir: profileDir,
		RejectedDir: filepath.Join(home, "logs", "rejected")}, nil
}

// triageModelAdapter builds the classifier the triage executor needs and reports
// whether that executor can run here at all. A model binary that is not on PATH
// is a missing optional dependency, not a misconfiguration: the box keeps
// starting and keeps serving every other task, exactly as it does when
// SUMMA42_COPILOT_PATH is unset. The caller registers no executor and no routing
// entry in that case, so github.issue.read is never advertised and triage Tasks
// stay unclaimed rather than being claimed by an executor that cannot run.
func triageModelAdapter(modelConfig climodel.Config, stderr io.Writer) (*climodel.Adapter, bool) {
	adapter, err := climodel.New(modelConfig)
	if err != nil {
		fmt.Fprintf(stderr, "executor kind %s is not registered: %v\n", ghtriage.ExecutorKind, err)
		return nil, false
	}
	return adapter, true
}

// installTriageExecutor puts the triage executor in registry when adapter is a
// model that can actually be invoked, and reports whether it did. A nil adapter
// leaves the registry untouched: no executor means no github.issue.read in the
// capacity derived from that registry, so triage Tasks stay unclaimed rather
// than being claimed by an executor whose classifier is nil and fails every
// attempt. The adapter is the one triageModelAdapter already built, so
// installing never resolves the binary a second time, and a degraded box has
// already printed its single notice.
func installTriageExecutor(registry map[string]executors.Executor, evidenceStore *evidence.Store, adapter *climodel.Adapter) bool {
	if adapter == nil {
		return false
	}
	registry[ghtriage.ExecutorKind] = ghtriage.NewExecutor(evidenceStore, adapter).WithModelTimeout(adapter.Timeout())
	return true
}

// workerTriageVerdict is what startup decided about the triage model: whether
// the executor can run here at all, and the TaskClassRouting that answer put in
// front of the Box.
type workerTriageVerdict struct {
	usable  bool
	routing map[string]string
}

// openWorkerBox is the worker composition: it takes the triage model verdict,
// gates the TaskClassRouting on it, opens the Box and installs the triage
// executor into the opened registry. The verdict has to be taken before Open,
// because the scheduler is constructed inside it and holds the routing chain,
// while only the evidence store exists after it; the adapter that verdict built
// is therefore carried across the two steps, so a startup resolves the model
// binary exactly once and a degraded box prints exactly one notice. The
// verdict is returned so a caller can see the routing the Box consumed without
// reaching into the scheduler.
func openWorkerBox(ctx context.Context, runtimeCfg summa42runtime.Config, modelConfig climodel.Config, stderr io.Writer) (*summa42runtime.Box, workerTriageVerdict, error) {
	var verdict workerTriageVerdict
	adapter, usable := triageModelAdapter(modelConfig, stderr)
	if usable {
		verdict = workerTriageVerdict{
			usable:  true,
			routing: map[string]string{ghtriage.TaskClass: ghtriage.ExecutorKind},
		}
		runtimeCfg.TaskClassRouting = verdict.routing
	}
	box, err := summa42runtime.Open(ctx, runtimeCfg)
	if err != nil {
		return nil, verdict, fmt.Errorf("open Box runtime: %w", err)
	}
	adapter = adapter.WithLedger(box.Store, "worker", "")
	if installTriageExecutor(box.Executors, box.Evidence, adapter) {
		box.Executors[ghtriage.ExecutorKind] = caseScopedExecutor{box.Executors[ghtriage.ExecutorKind], box.Store.DB()}
	}
	return box, verdict, nil
}

func workerCapacity(box *summa42runtime.Box) (scheduler.CapacitySnapshot, error) {
	capacity := scheduler.CapacityForExecutors(box.Executors)
	if len(capacity.Executors) == 0 {
		return scheduler.CapacitySnapshot{}, errors.New("run-worker has no schedulable capabilities: the Box executor registry is empty, so there is no capability source to advertise")
	}
	return capacity, nil
}

type pipelineContextKey struct{}
type pipelineRoleUsers struct{ producer, reviewer string }

func withPipelineValidatedUsers(ctx context.Context) context.Context {
	return withPipelineRoles(ctx, "", "")
}

func withPipelineRoles(ctx context.Context, producer, reviewer string) context.Context {
	return context.WithValue(ctx, pipelineContextKey{}, pipelineRoleUsers{producer: producer, reviewer: reviewer})
}

func pipelineRolesFromCtx(ctx context.Context) (pipelineRoleUsers, bool) {
	if ctx == nil {
		return pipelineRoleUsers{}, false
	}
	roles, ok := ctx.Value(pipelineContextKey{}).(pipelineRoleUsers)
	return roles, ok
}

func resolveOptionalRoleUser(name string) (*user.User, error) {
	if name == "" {
		return nil, nil
	}
	return modelrun.ResolveRunAsUser(name)
}

func checkStandaloneRoleDistinct(ctx context.Context, role, runAs string) error {
	if _, inPipeline := pipelineRolesFromCtx(ctx); inPipeline {
		return nil
	}
	siblingEnv, siblingLabel := "SUMMA42_REVIEW_MODEL_USER", "reviewer"
	if role == "reviewer" {
		siblingEnv, siblingLabel = "SUMMA42_MODEL_USER", "producer"
	}
	otherName := strings.TrimSpace(os.Getenv(siblingEnv))
	valName := strings.TrimSpace(os.Getenv("SUMMA42_VALIDATION_USER"))
	if otherName != "" && otherName == runAs {
		return fmt.Errorf("%s user %q must differ from %s user %s (%q)", role, runAs, siblingLabel, siblingEnv, otherName)
	}
	if valName != "" && valName == runAs {
		return fmt.Errorf("%s user %q must differ from validation user SUMMA42_VALIDATION_USER (%q)", role, runAs, valName)
	}
	var blockers []*user.User
	for _, candidate := range []string{otherName, valName} {
		if u, err := resolveOptionalRoleUser(candidate); err == nil && u != nil {
			blockers = append(blockers, u)
		}
	}
	if len(blockers) > 0 {
		selfU, err := modelrun.ResolveRunAsUser(runAs)
		if err != nil {
			return fmt.Errorf("%s user: %w", role, err)
		}
		for _, b := range blockers {
			if b == nil {
				continue
			}
			if selfU.Username == b.Username || selfU.Uid == b.Uid || (selfU.HomeDir != "" && selfU.HomeDir == b.HomeDir) {
				return fmt.Errorf("%s user %q must differ from %q (same username, uid, or home)", role, runAs, b.Username)
			}
		}
	}
	return nil
}

func registerRoleHomesForCommand(ctx context.Context, producerUser, reviewerUser string) func() {
	if _, inPipeline := pipelineRolesFromCtx(ctx); inPipeline {
		return func() {}
	}
	var prodHome, revHome string
	if u, err := resolveOptionalRoleUser(strings.TrimSpace(producerUser)); err == nil && u != nil {
		prodHome = u.HomeDir
	}
	if u, err := resolveOptionalRoleUser(strings.TrimSpace(reviewerUser)); err == nil && u != nil {
		revHome = u.HomeDir
	}
	modelrun.RegisterRoleHomes(prodHome, revHome)
	return func() { modelrun.RegisterRoleHomes("", "") }
}

func workerCopilotReviewerUser(ctx context.Context, producerUser string) (string, error) {
	copilotUser := strings.TrimSpace(os.Getenv("SUMMA42_REVIEW_MODEL_USER"))
	if roles, ok := pipelineRolesFromCtx(ctx); ok && roles.reviewer != "" {
		copilotUser = roles.reviewer
	}
	if strings.TrimSpace(os.Getenv("SUMMA42_COPILOT_PATH")) == "" {
		return copilotUser, nil
	}
	prodU, err := modelrun.ResolveRunAsUser(producerUser)
	if err != nil {
		return "", err
	}
	others := []*user.User{prodU}
	if valName := strings.TrimSpace(os.Getenv("SUMMA42_VALIDATION_USER")); valName != "" {
		if valName == copilotUser {
			return "", fmt.Errorf("SUMMA42_REVIEW_MODEL_USER for copilot (%q) must differ from validation user SUMMA42_VALIDATION_USER", copilotUser)
		}
		if valU, err := resolveOptionalRoleUser(valName); err == nil && valU != nil {
			others = append(others, valU)
		}
	}
	if _, err := modelrun.ResolveReviewerUser(copilotUser, others...); err != nil {
		return "", fmt.Errorf("SUMMA42_REVIEW_MODEL_USER for copilot: %w", err)
	}
	return copilotUser, nil
}

func runWorker(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	wf, err := parseWorkerFlagsCtx(ctx, args)
	if err != nil {
		return err
	}
	once, workspaceRoot, credentialFile, pollInterval, leaseDuration, modelConfig := wf.once, wf.workspaceRoot, wf.credentialFile, wf.pollInterval, wf.leaseDuration, wf.modelConfig
	copilotUser, err := workerCopilotReviewerUser(ctx, modelConfig.RunAsUser)
	if err != nil {
		return err
	}
	defer registerRoleHomesForCommand(ctx, modelConfig.RunAsUser, copilotUser)()
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	feedbackSink, err := buildFeedbackSink(cfg, credentialFile)
	if err != nil {
		return err
	}
	adoProvider, err := buildADOProviderFromEnv()
	if err != nil {
		return err
	}
	var capabilityProviders []capabilities.Provider
	if adoProvider != nil {
		capabilityProviders = append(capabilityProviders, adoProvider)
	}
	publishCfg, operationProviders, err := buildPublishFromEnv(adoProvider)
	if err != nil {
		return err
	}
	if adoProvider == nil {
		fmt.Fprintln(os.Stderr, "executor kind ado-publish is not registered: SUMMA42_ADO_MCP_COMMAND and SUMMA42_ADO_ORGANIZATION are not set")
	}

	runtimeCfg := summa42runtime.Config{
		StatePath:           cfg.DatabasePath,
		EvidencePath:        cfg.EvidencePath,
		CollectiveID:        cfg.CollectiveID,
		OwnerPrincipalID:    cfg.OwnerPrincipalID,
		FieldFeedback:       cfg.FieldFeedback,
		FeedbackSink:        feedbackSink,
		PolicyEngine:        material.policyEngine,
		OperationProviders:  operationProviders,
		CapabilityProviders: capabilityProviders,
	}
	copilotExecutors, err := buildCopilotExecutorFromEnv(copilotUser)
	if err != nil {
		return err
	}
	if copilotExecutors == nil {
		fmt.Fprintln(os.Stderr, "executor kind copilot is not registered: SUMMA42_COPILOT_PATH is not set")
	} else {
		if runtimeCfg.Executors == nil {
			runtimeCfg.Executors = make(map[string]executors.Executor, len(copilotExecutors))
		}
		for kind, executor := range copilotExecutors {
			runtimeCfg.Executors[kind] = executor
		}
	}
	if leaseDuration > 0 {
		runtimeCfg.LeaseDuration = leaseDuration
	} else if modelConfig.Timeout > 0 {
		// The default 5m Box lease would cut off a slow model call.
		runtimeCfg.LeaseDuration = modelConfig.Timeout + 5*time.Minute
	}
	box, _, err := openWorkerBox(ctx, runtimeCfg, modelConfig, os.Stderr)
	if err != nil {
		return err
	}
	defer box.Close()
	var scopedProject domain.ID
	if wf.projectSlug != "" || wf.projectID != "" {
		// Scope this worker to one Project: resolve the id against the
		// store and refuse a missing or manifest-less Project rather
		// than running unfiltered (F05). The id is always the verified
		// id from the manifest lookup (--project) or the coordinator
		// (--project-id): there is no second lookup by slug, which
		// failed outright when --project named an id and could resolve
		// the raw value to a different Project than the manifest was
		// verified for. The manifest was already verified during flag
		// parsing; this re-checks the live Project state at the moment
		// the pass runs, and the --project-id path now requires an
		// applied manifest too, like --project and
		// listServableProjects — unless the coordinator explicitly
		// opted in through the pass context (withManifestlessOptIn)
		// for its worker-only pass of a manifest-less ACTIVE Project
		// (threads 15 and 23). The opt-in is not reachable from the
		// CLI: the coordinator lists the Project from the store
		// itself, so no operator typo can smuggle a mistyped id into
		// it, while any --project-id from an operator fails closed.
		proj, err := box.Projects.GetByID(ctx, wf.projectID)
		if err != nil {
			return fmt.Errorf("resolve run-worker project id %q: %w", wf.projectID, err)
		}
		if proj.State != project.StateActive {
			// A non-ACTIVE Project's pass must not fail: the supervised
			// serve loop would restart the worker into the same check
			// forever (F05 review). Keep the filter set and let the
			// scheduler's p.state = 'ACTIVE' clause hold that
			// Project's tasks, so project-less collective work still
			// runs. Only a missing Project or a missing manifest is a
			// hard error.
			fmt.Fprintf(os.Stderr, "run-worker project %s is %s, not ACTIVE: its tasks stay held, project-less work continues\n", proj.Slug, proj.State)
		}
		if strings.TrimSpace(proj.ManifestSHA256) == "" && !manifestlessOptIn(ctx) {
			return fmt.Errorf("run-worker project %s has no applied manifest", proj.Slug)
		}
		if strings.TrimSpace(proj.ManifestSHA256) == "" {
			// Worker-only pass for a manifest-less Project: no
			// manifest means no verified mission or model, so this
			// pass runs the coordinator's collective defaults (see
			// manifestlessWorkerArgs) and no intake or pipeline.
			fmt.Fprintf(os.Stderr, "run-worker project %s has no applied manifest: worker-only pass, collective defaults\n", proj.Slug)
		}
		box.Scheduler.SetProjectFilter(proj.ID)
		scopedProject = proj.ID
	}
	var skippedLogged sync.Once
	recoverBox := func(ctx context.Context) error {
		var report summa42runtime.RecoveryReport
		var err error
		if scopedProject != "" {
			// Scoped recovery: a Project's pass must not expire or
			// requeue another Project's attempts (F05).
			report, err = box.RecoverForProject(ctx, scopedProject)
		} else {
			report, err = box.Recover(ctx)
		}
		if report.ExpiredLeases > 0 || report.ReconciledOperations > 0 {
			fmt.Fprintf(os.Stderr, "recovered %d expired task lease(s), reconciled %d operation(s)\n", report.ExpiredLeases, report.ReconciledOperations)
		}
		if report.SkippedOperations > 0 {
			skippedLogged.Do(func() {
				fmt.Fprintf(os.Stderr, "skipped %d pending operation(s): no provider in this process or dispatched too recently\n", report.SkippedOperations)
			})
		}
		return err
	}
	if err := recoverBox(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "startup recovery failed (continuing): %v\n", err)
	}
	if adoProvider != nil {
		publisher, err := adoreview.NewPublisher(adoreview.PublishConfig{
			Mode:           publishCfg.mode,
			Operations:     box.Operations,
			Evidence:       box.Evidence,
			OwnerApprovals: publishCfg.approvers,
			RiskComment:    publishCfg.riskComment,
			RiskApprove:    publishCfg.riskApprove,
		})
		if err != nil {
			return fmt.Errorf("construct ado-publish executor: %w", err)
		}
		box.Executors[publishExecutorKind] = publisher
	}
	if err := assessConfiguredProviders(ctx, box.Capabilities, adoProvider); err != nil {
		return fmt.Errorf("assess configured ADO capability provider: %w", err)
	}
	capacity, err := workerCapacity(box)
	if err != nil {
		return err
	}
	worker, err := scheduler.NewWorker(box.Scheduler, box.Execution, box.Evidence, box.Verification, box.Executors, box.Clock, workspaceRoot)
	if err != nil {
		return err
	}
	if wf.heartbeatInterval > 0 {
		worker.WithLeaseHeartbeat(wf.heartbeatInterval, wf.maxWallTime)
	}
	if once {
		// Every --once pass carries its scope's cursor, the unscoped one
		// (scope "") included (F06): a fresh scheduler's cursor starts
		// empty, so without it each unscoped pass picks the lowest Project
		// id again and a quiet Project starves behind a busy one.
		cursorKey := scopedCursorKey{statePath: runtimeCfg.StatePath, scope: scopedProject}
		box.Scheduler.SetRoundRobinCursor(loadScopedCursor(cursorKey))
		res, err := worker.StepOnce(ctx, capacity)
		saveScopedCursor(cursorKey, box.Scheduler.RoundRobinCursor())
		if err != nil {
			return err
		}
		if res.Outcome != scheduler.StepIdle {
			fmt.Fprintf(os.Stderr, "executed attempt %s for task %s: %s\n", res.AttemptID, res.TaskID, res.Outcome)
		}
		return nil
	}
	return worker.WithRecovery(recoverBox).Run(ctx, capacity, pollInterval)
}

type stringSlice []string

func (s *stringSlice) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *stringSlice) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func parseObserverFlags(args []string) (adoreview.Config, time.Duration, error) {
	var cfg adoreview.Config
	var mission, reviewer, envelope string
	var grantCaps, grantActions, workCaps stringSlice
	var maxSteps int
	var remainingBudget int64
	var pollInterval time.Duration
	flags := flag.NewFlagSet("run-observer", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID to attach observed review cases to")
	flags.StringVar(&reviewer, "reviewer-id", "", "ADO reviewer identity to observe")
	flags.Var(&grantCaps, "grant-capability", "capability granted to review work (repeatable)")
	flags.Var(&grantActions, "grant-action", "action granted to review work (repeatable)")
	flags.Var(&workCaps, "work-capability", "required work capability (repeatable, defaults to grant capabilities)")
	flags.StringVar(&envelope, "envelope", "", "resource envelope ID for materialized review tasks")
	flags.IntVar(&maxSteps, "max-steps", 0, "maximum steps for observed review cases")
	flags.Int64Var(&remainingBudget, "remaining-budget", 0, "remaining budget for observed review cases")
	flags.StringVar(&cfg.Project, "project", "", "ADO project scope (empty uses org-active scope)")
	flags.StringVar(&cfg.Repository, "repository", "", "ADO repository scope")
	flags.DurationVar(&pollInterval, "poll-interval", 5*time.Minute, "interval between observer polls")
	if err := flags.Parse(args); err != nil {
		return adoreview.Config{}, 0, err
	}
	if strings.TrimSpace(mission) == "" {
		return adoreview.Config{}, 0, errors.New("run-observer requires --mission")
	}
	if strings.TrimSpace(reviewer) == "" {
		return adoreview.Config{}, 0, errors.New("run-observer requires --reviewer-id")
	}
	if len(grantCaps) == 0 {
		return adoreview.Config{}, 0, errors.New("run-observer requires at least one --grant-capability (refusing to observe with an empty grant)")
	}
	if strings.TrimSpace(envelope) == "" {
		return adoreview.Config{}, 0, errors.New("run-observer requires --envelope")
	}
	if maxSteps <= 0 {
		return adoreview.Config{}, 0, errors.New("run-observer requires a positive --max-steps")
	}
	if remainingBudget <= 0 {
		return adoreview.Config{}, 0, errors.New("run-observer requires a positive --remaining-budget")
	}
	if pollInterval <= 0 {
		return adoreview.Config{}, 0, errors.New("run-observer requires a positive --poll-interval")
	}
	if (strings.TrimSpace(cfg.Project) == "") != (strings.TrimSpace(cfg.Repository) == "") {
		return adoreview.Config{}, 0, errors.New("run-observer requires --project and --repository together (optional pair)")
	}
	cfg.MissionID = domain.ID(mission)
	cfg.ReviewerID = reviewer
	cfg.Grant = workflow.Grant{Capabilities: []string(grantCaps), Actions: []string(grantActions)}
	cfg.WorkCapabilities = []string(workCaps)
	cfg.ResourceEnvelopeID = domain.ID(envelope)
	cfg.MaxSteps = maxSteps
	cfg.RemainingBudget = remainingBudget
	return cfg, pollInterval, nil
}

func runObserver(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	observerCfg, pollInterval, err := parseObserverFlags(args)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	feedbackSink, err := buildFeedbackSink(cfg, "")
	if err != nil {
		return err
	}
	adoProvider, err := buildADOProviderFromEnv()
	if err != nil {
		return err
	}
	if adoProvider == nil {
		return errors.New("run-observer requires ADO MCP configuration (SUMMA42_ADO_MCP_COMMAND and SUMMA42_ADO_ORGANIZATION)")
	}
	var capabilityProviders []capabilities.Provider
	capabilityProviders = append(capabilityProviders, adoProvider)

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:           cfg.DatabasePath,
		EvidencePath:        cfg.EvidencePath,
		CollectiveID:        cfg.CollectiveID,
		OwnerPrincipalID:    cfg.OwnerPrincipalID,
		FieldFeedback:       cfg.FieldFeedback,
		FeedbackSink:        feedbackSink,
		PolicyEngine:        material.policyEngine,
		CapabilityProviders: capabilityProviders,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	if err := assessConfiguredProviders(ctx, box.Capabilities, adoProvider); err != nil {
		return fmt.Errorf("assess configured ADO capability provider: %w", err)
	}
	cases := box.WorkflowCases()
	return adoreview.Run(ctx, adoProvider, cases, box.Execution, box.Evidence, observerCfg, pollInterval)
}

func parseGHIntakeFlags(args []string) (ghissue.ObserveConfig, time.Duration, error) {
	if slug, rest, err := extractProjectFlag(args); err != nil {
		return ghissue.ObserveConfig{}, 0, err
	} else if slug != "" {
		args, err = resolveManifestFlagArgs(context.Background(), slug, rest, "intake")
		if err != nil {
			return ghissue.ObserveConfig{}, 0, err
		}
	}
	var cfg ghissue.ObserveConfig
	var mission, envelope, repository string
	var maintainers, grantCaps, grantActions, workCaps stringSlice
	var maxSteps int
	var remainingBudget int64
	var pollInterval time.Duration
	var once bool
	var botLogin string
	var autoGrantLabel string
	var credentialFile string

	flags := flag.NewFlagSet("run-gh-intake", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID for GitHub issue cases")
	flags.StringVar(&repository, "repo", "", "GitHub repository as owner/name")
	flags.Var(&maintainers, "maintainer", "maintainer login eligible to open issues (repeatable)")
	flags.Var(&grantCaps, "grant-capability", "capability granted to issue cases (repeatable; must include github.issue.read)")
	flags.Var(&grantActions, "grant-action", "action granted to issue cases (repeatable; must also be a --grant-capability)")
	flags.Var(&workCaps, "work-capability", "additional work capability (repeatable)")
	flags.StringVar(&botLogin, "bot-login", "", "GitHub App bot login whose comments must not create new issue revisions (optional)")
	flags.StringVar(&autoGrantLabel, "auto-grant-label", "", "GitHub issue label that automatically grants workspace.repo.write and workspace.test (optional)")
	flags.StringVar(&credentialFile, "credential-file", "", "private GitHub token file (preferred over SUMMA42_GITHUB_TOKEN_FILE)")
	flags.BoolVar(&once, "once", false, "run one observe pass and exit")
	flags.StringVar(&envelope, "envelope", "", "resource envelope ID for triage tasks")
	flags.IntVar(&maxSteps, "max-steps", 3, "maximum workflow steps per issue case")
	flags.Int64Var(&remainingBudget, "remaining-budget", 10, "remaining workflow budget per issue case")
	flags.DurationVar(&pollInterval, "poll-interval", 30*time.Second, "interval between intake polls")
	if err := flags.Parse(args); err != nil {
		return ghissue.ObserveConfig{}, 0, err
	}
	if strings.TrimSpace(mission) == "" {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires --mission")
	}
	if strings.TrimSpace(repository) == "" {
		repository = strings.TrimSpace(os.Getenv("SUMMA42_GITHUB_REPOSITORY"))
	}
	if strings.TrimSpace(repository) == "" {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires --repo or SUMMA42_GITHUB_REPOSITORY")
	}
	if flags.NArg() != 0 {
		return ghissue.ObserveConfig{}, 0, fmt.Errorf("run-gh-intake takes no positional arguments, got %q", flags.Args())
	}
	logins := make([]string, 0, len(maintainers))
	for _, login := range maintainers {
		trimmed := strings.TrimSpace(login)
		if trimmed == "" {
			return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake --maintainer must not be blank")
		}
		logins = append(logins, trimmed)
	}
	if len(logins) == 0 {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires at least one --maintainer")
	}
	if strings.ContainsAny(repository, " \t") || !strings.Contains(repository, "/") {
		return ghissue.ObserveConfig{}, 0, fmt.Errorf("run-gh-intake repository %q must be owner/name", repository)
	}
	if strings.TrimSpace(envelope) == "" {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires --envelope")
	}
	if len(grantCaps) == 0 {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires --grant-capability github.issue.read")
	}
	capabilities := make([]string, 0, len(grantCaps))
	granted := make(map[string]struct{}, len(grantCaps))
	for _, capability := range grantCaps {
		if trimmed := strings.TrimSpace(capability); trimmed != "" {
			capabilities = append(capabilities, trimmed)
			granted[trimmed] = struct{}{}
		}
	}
	if _, ok := granted["github.issue.read"]; !ok {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake grant must include github.issue.read")
	}
	actions := make([]string, 0, len(grantActions))
	for _, action := range grantActions {
		trimmed := strings.TrimSpace(action)
		if _, ok := granted[trimmed]; !ok {
			return ghissue.ObserveConfig{}, 0, fmt.Errorf("grant-action %q must also be a granted capability", trimmed)
		}
		actions = append(actions, trimmed)
	}
	work := make([]string, 0, len(workCaps))
	for _, capability := range workCaps {
		trimmed := strings.TrimSpace(capability)
		if _, ok := granted[trimmed]; !ok {
			return ghissue.ObserveConfig{}, 0, fmt.Errorf("work capability %q is not listed in the grant", trimmed)
		}
		work = append(work, trimmed)
	}
	if maxSteps <= 0 {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires a positive --max-steps")
	}
	if remainingBudget <= 0 {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires a positive --remaining-budget")
	}
	if pollInterval <= 0 {
		return ghissue.ObserveConfig{}, 0, errors.New("run-gh-intake requires a positive --poll-interval")
	}
	cfg.MissionID = domain.ID(strings.TrimSpace(mission))
	cfg.Repository = strings.TrimSpace(repository)
	cfg.Maintainers = logins
	cfg.Grant = workflow.Grant{Capabilities: capabilities, Actions: actions}
	cfg.Once = once
	cfg.BotLogin = strings.TrimSpace(botLogin)
	cfg.AutoGrantLabel = strings.TrimSpace(autoGrantLabel)
	cfg.CredentialFile = strings.TrimSpace(credentialFile)
	cfg.WorkCapabilities = work
	cfg.ResourceEnvelopeID = domain.ID(strings.TrimSpace(envelope))
	cfg.MaxSteps = maxSteps
	cfg.RemainingBudget = remainingBudget
	return cfg, pollInterval, nil
}

// openGHIntakeBox opens the runtime with every writable component removed:
// intake only reads GitHub, so no executor, capability provider, feedback sink,
// or operation provider may exist in this composition.
func openGHIntakeBox(ctx context.Context, cfg summa42runtime.Config) (*summa42runtime.Box, error) {
	if ctx == nil {
		return nil, errors.New("Box context is required")
	}
	cfg.FieldFeedback = localconfig.FieldFeedbackConfig{Enabled: false, Mode: localconfig.FeedbackModeLocalOnly}
	cfg.FeedbackSink = nil
	cfg.OperationProviders = nil
	cfg.CapabilityProviders = nil
	cfg.Executors = nil
	return summa42runtime.Open(ctx, cfg)
}

// ghIntakeClientConfig builds the read-only client configuration from the
// resolved repository and the environment. BaseURL stays unset so the client
// applies its api.github.com default: the loopback override is a test seam the
// CLI cannot reach.
// maintainers is the intake allowlist: only their comments may move an issue's
// revision, so the client and the observer must be given the same list.
func ghIntakeClientConfig(repository, botLogin, credentialFile string, maintainers []string) ghissue.Config {
	tokenFile := tokenFileFromFlagOrEnv(credentialFile, "SUMMA42_GITHUB_TOKEN_FILE")
	return ghissue.Config{
		Repository:  repository,
		BotLogin:    botLogin,
		TokenFile:   tokenFile,
		Maintainers: append([]string(nil), maintainers...),
	}
}

// ghIntakeTickReporter writes one summary line per tick. A tick that failed
// nothing still prints, so an idle intake and a durable-write failure are
// distinguishable; stdout stays clean for machine consumption.
func ghIntakeTickReporter(out io.Writer) func(ghissue.ObserveResult, error) {
	return func(result ghissue.ObserveResult, err error) {
		fmt.Fprintln(out, formatGHIntakeTick(result, err))
	}
}

// formatGHIntakeTick renders one tick as a single line: the ensured and
// materialized counts, every exclusion with its reason token, issue identity
// and retained cause, every failure with its error text, the skipped pull
// requests and the tick error when there is one. The bracketed detail is
// omitted while its bucket is empty, and a tick error is printed only when the
// failure bucket is empty, so no per-issue failure is stated twice.
func formatGHIntakeTick(result ghissue.ObserveResult, err error) string {
	line := fmt.Sprintf("gh-intake tick ensured=%d materialized=%d excluded=%d",
		len(result.Ensured), len(result.Materialized), len(result.Excluded))
	if len(result.Excluded) > 0 {
		exclusions := make([]string, 0, len(result.Excluded))
		for _, excluded := range result.Excluded {
			exclusions = append(exclusions, formatGHIntakeExclusion(excluded))
		}
		line += " [" + strings.Join(exclusions, ", ") + "]"
	}
	line += fmt.Sprintf(" failed=%d", len(result.Failed))
	if len(result.Failed) > 0 {
		failures := make([]string, 0, len(result.Failed))
		for _, failed := range result.Failed {
			failures = append(failures, failed.Issue.ObjectID()+": "+failed.Err)
		}
		line += " [" + strings.Join(failures, ", ") + "]"
	}
	line += fmt.Sprintf(" pull_requests_skipped=%d", result.PullRequestsSkipped)
	if err != nil && len(result.Failed) == 0 {
		line += " error=" + err.Error()
	}
	return line
}

// formatGHIntakeExclusion renders one exclusion as its reason token, the issue
// identity when the row carries one, and the retained cause. An unparseable
// item never parsed, so its row has no identity to report.
func formatGHIntakeExclusion(excluded ghissue.ExcludedIssue) string {
	entry := excluded.Reason
	if excluded.Issue.Repository != "" || excluded.Issue.Number != 0 {
		entry += " " + excluded.Issue.ObjectID()
	}
	if excluded.Detail != "" {
		entry += ": " + excluded.Detail
	}
	return entry
}

func runGHIntake(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	observerCfg, pollInterval, err := parseGHIntakeFlags(args)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	client, err := ghissue.New(ghIntakeClientConfig(observerCfg.Repository, observerCfg.BotLogin, observerCfg.CredentialFile, observerCfg.Maintainers))
	if err != nil {
		return fmt.Errorf("construct read-only GitHub issues client: %w", err)
	}
	box, err := openGHIntakeBox(ctx, summa42runtime.Config{
		StatePath:        cfg.DatabasePath,
		EvidencePath:     cfg.EvidencePath,
		CollectiveID:     cfg.CollectiveID,
		OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open read-only Box runtime: %w", err)
	}
	defer box.Close()
	if err := ghtriage.LinkLegacyAcceptedIndexes(ctx, box.Evidence); err != nil {
		return fmt.Errorf("link legacy accepted triage indexes: %w", err)
	}
	cases := box.WorkflowCases()
	return ghissue.RunReporting(ctx, client, cases, box.Execution, box.Evidence, observerCfg, pollInterval,
		ghIntakeTickReporter(os.Stderr))
}

func parseDriverFlags(args []string) (adoreview.DriverConfig, time.Duration, error) {
	var cfg adoreview.DriverConfig
	var mission, envelope string
	var pollInterval time.Duration
	flags := flag.NewFlagSet("run-driver", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID for driver cases")
	flags.StringVar(&envelope, "envelope", "", "resource envelope ID for materialized publish tasks")
	flags.StringVar(&cfg.Project, "project", "", "ADO project fallback for PR project resolution")
	flags.StringVar(&cfg.ReviewerID, "reviewer", "", "service principal's ADO reviewer id, bound into approval votes")
	flags.DurationVar(&pollInterval, "poll-interval", 30*time.Second, "interval between driver polls")
	if err := flags.Parse(args); err != nil {
		return adoreview.DriverConfig{}, 0, err
	}
	if strings.TrimSpace(mission) == "" {
		return adoreview.DriverConfig{}, 0, errors.New("run-driver requires --mission")
	}
	if strings.TrimSpace(envelope) == "" {
		return adoreview.DriverConfig{}, 0, errors.New("run-driver requires --envelope")
	}
	if pollInterval <= 0 {
		return adoreview.DriverConfig{}, 0, errors.New("run-driver requires a positive --poll-interval")
	}
	cfg.MissionID = domain.ID(strings.TrimSpace(mission))
	cfg.ResourceEnvelopeID = domain.ID(strings.TrimSpace(envelope))
	cfg.Project = strings.TrimSpace(cfg.Project)
	cfg.ReviewerID = strings.TrimSpace(cfg.ReviewerID)
	return cfg, pollInterval, nil
}

func runDriver(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	driverCfg, pollInterval, err := parseDriverFlags(args)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	feedbackSink, err := buildFeedbackSink(cfg, "")
	if err != nil {
		return err
	}
	adoProvider, err := buildADOProviderFromEnv()
	if err != nil {
		return err
	}
	if adoProvider == nil {
		return errors.New("run-driver requires ADO MCP configuration (SUMMA42_ADO_MCP_COMMAND and SUMMA42_ADO_ORGANIZATION)")
	}
	capabilityProviders := []capabilities.Provider{adoProvider}
	operationProviders, err := buildAdoEffectProviders(adoProvider)
	if err != nil {
		return err
	}
	if len(operationProviders) != 2 {
		return errors.New("run-driver requires ADO comment and vote providers")
	}

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:           cfg.DatabasePath,
		EvidencePath:        cfg.EvidencePath,
		CollectiveID:        cfg.CollectiveID,
		OwnerPrincipalID:    cfg.OwnerPrincipalID,
		FieldFeedback:       cfg.FieldFeedback,
		FeedbackSink:        feedbackSink,
		PolicyEngine:        material.policyEngine,
		OperationProviders:  operationProviders,
		CapabilityProviders: capabilityProviders,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	if err := assessConfiguredProviders(ctx, box.Capabilities, adoProvider); err != nil {
		return fmt.Errorf("assess configured ADO capability provider: %w", err)
	}
	cases := box.WorkflowCases()
	driver, err := adoreview.NewDriver(cases, box.Execution, box.Evidence, box.RunManifests, adoreview.DriverConfig{
		MissionID:          driverCfg.MissionID,
		ResourceEnvelopeID: driverCfg.ResourceEnvelopeID,
		Comment:            operationProviders[0],
		Vote:               operationProviders[1],
		Caller:             adoProvider,
		Project:            driverCfg.Project,
		ReviewerID:         driverCfg.ReviewerID,
	})
	if err != nil {
		return fmt.Errorf("construct ADO workflow driver: %w", err)
	}
	return driver.Run(ctx, pollInterval)
}

// parseGHTriageDriverFlags reads the only identity the triage driver needs. The
// driver takes no model configuration: it never calls the model, it only applies
// a decision the worker already produced.
func parseGHTriageDriverFlags(args []string) (domain.ID, error) {
	var mission string
	flags := flag.NewFlagSet("run-gh-triage-driver", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID whose GitHub cases are advanced")
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if strings.TrimSpace(mission) == "" {
		return "", errors.New("run-gh-triage-driver requires --mission")
	}
	return domain.ID(strings.TrimSpace(mission)), nil
}

// openGHTriageDriverBox opens the runtime with every component the driver never
// reaches removed. The driver applies a recorded decision: it calls no executor,
// no capability provider, and no operation provider, so none may exist in this
// composition. The writable services it does need - state, execution,
// verification, evidence and run manifests - stay.
func openGHTriageDriverBox(ctx context.Context, cfg summa42runtime.Config) (*summa42runtime.Box, error) {
	if ctx == nil {
		return nil, errors.New("Box context is required")
	}
	cfg.FieldFeedback = localconfig.FieldFeedbackConfig{Enabled: false, Mode: localconfig.FeedbackModeLocalOnly}
	cfg.FeedbackSink = nil
	cfg.OperationProviders = nil
	cfg.CapabilityProviders = nil
	cfg.Executors = nil
	return summa42runtime.Open(ctx, cfg)
}

// runGHTriageDriver advances every GitHub case of the mission exactly once and
// prints the result as JSON on stdout. A per-object failure is reported inside
// that JSON rather than on stderr, so a caller sees the partial work the tick
// did complete; the failure still decides the exit code, because an object that
// cannot be advanced - a case whose decision cannot be read, a supersession with
// no evidence to record - would otherwise be indistinguishable from a healthy
// tick to anything watching the exit status.
func runGHTriageDriver(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	args, projectID, err := takeProjectID("run-gh-triage-driver", args)
	if err != nil {
		return err
	}
	missionID, err := parseGHTriageDriverFlags(args)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{
		StatePath:        cfg.DatabasePath,
		EvidencePath:     cfg.EvidencePath,
		CollectiveID:     cfg.CollectiveID,
		OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	driver := ghtriage.NewDriver(box.WorkflowCases(),
		box.Execution, box.Verification, box.RunManifests, box.Evidence, box.Clock).WithProject(projectID)
	result, err := driver.Tick(ctx, missionID)
	if err != nil {
		return err
	}
	// Encoded before the failure is reported, so the work the tick did complete
	// is on stdout either way.
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("encode triage driver result: %w", err)
	}
	return ghtriageDriverTickFailure(result)
}

// ghtriageDriverTickFailure turns a per-object failure into the subcommand's
// error. Failures means an object could not be advanced, not that an object was
// blocked: a blocked case is an outcome the tick reports through Blocked and
// through the case's own assessment, so a mission with an exhausted triage task
// still exits 0.
func ghtriageDriverTickFailure(result ghtriage.DriverResult) error {
	if len(result.Failures) == 0 {
		return nil
	}
	return fmt.Errorf("%d GitHub object(s) could not be advanced: %s",
		len(result.Failures), strings.Join(result.Failures, "; "))
}

// parseGHTriageReviewFlags reads the mission the reviewer walks and the model it
// asks, which are the two things it cannot do without: there is no triage to
// review without a mission, and a reviewer with no model fails every case it
// looks at, so both are startup errors rather than a tick's findings. The model
// flags are the worker's, read through triageModelConfig so the two commands
// cannot drift onto different models.
func parseGHTriageReviewFlags(args []string) (domain.ID, climodel.Config, error) {
	return parseGHTriageReviewFlagsCtx(context.Background(), args)
}

func parseGHTriageReviewFlagsCtx(ctx context.Context, args []string) (domain.ID, climodel.Config, error) {
	var mission string
	flags := flag.NewFlagSet("run-gh-triage-review", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID whose GitHub decisions are reviewed")
	registerReviewModelFlags(flags, "model binary answering the reviewer question")
	if err := flags.Parse(args); err != nil {
		return "", climodel.Config{}, err
	}
	if strings.TrimSpace(mission) == "" {
		return "", climodel.Config{}, errors.New("run-gh-triage-review requires --mission")
	}
	modelConfig, err := reviewModelConfig(ctx, flags)
	if err != nil {
		return "", climodel.Config{}, err
	}
	return domain.ID(strings.TrimSpace(mission)), modelConfig, nil
}

// manifestScopeResolver is the F51 verified-manifest lookup for the
// planner and plan review: for a GitHub repository it returns the scope
// fields of the signed manifest that binds it, as the AgenticConfig the
// implementation stage would enforce (projectAgenticImplementConfig builds
// the full config by local path; planning and review know only the
// repository identity, and OwnerScope reads only these fields).
//
// Every active project's manifest is verified on first use, mirroring
// F13: a manifest that cannot be verified is an error, never a silent
// "no manifest", because the binding itself comes from that manifest.
// A repository no agentic manifest binds resolves to nil, nil: the
// implementation stage would run it with no manifest constraint either,
// so there is no manifest scope to check sub-tasks against. A repository
// bound by two agentic manifests is ambiguous and also an error. The
// result is cached for the life of the command; the manifest present at
// implementation time still governs the write. Repository identity is
// normalized (trimmed, lower-cased) on both the manifest side and the
// lookup side, because GitHub owner/name is case-insensitive and a
// case-only mismatch must not silently resolve to "no manifest".
func manifestScopeResolver(box *summa42runtime.Box, home string) ghtriage.ManifestResolver {
	return (&manifestScopeCache{box: box, home: home}).resolver(false)
}

// manifestScopeResolvers returns the planner's two lookups over one
// verified load: the F51 gate resolver above, and the shadow
// estimator's resolver (F64), which also answers for a Project with
// agentic: off. The estimator must measure that Project's manifest
// scope instead of recording the same signals as "no manifest", but
// the scope must not reach the planner, plan review or implement
// gates, so the two lookups stay separate (S8). An ambiguity only
// the estimator can see (a repository bound by an agentic and an
// off manifest, or by two off manifests) fails the estimator lookup
// alone; the gate lookup keeps today's answer.
func manifestScopeResolvers(box *summa42runtime.Box, home string) (gate, estimate ghtriage.ManifestResolver) {
	cache := &manifestScopeCache{box: box, home: home}
	return cache.resolver(false), cache.resolver(true)
}

type manifestScopeCache struct {
	box    *summa42runtime.Box
	home   string
	mu     sync.Mutex
	loaded bool
	scopes manifestScopes
}

func (c *manifestScopeCache) resolver(estimate bool) ghtriage.ManifestResolver {
	return func(ctx context.Context, repository string) (*ghtriage.AgenticConfig, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.loaded {
			c.scopes = loadManifestScopes(ctx, c.box, c.home)
			// A context error is the caller's budget, not a manifest
			// fact: the shadow estimator resolves under its own short
			// timeout, and caching its deadline would poison every
			// later planning resolve in this command. Retry the load
			// on the next call instead.
			if !isContextError(c.scopes.gateErr) && !isContextError(c.scopes.estimateErr) {
				c.loaded = true
			}
		}
		scopes, loadErr := c.scopes.gate, c.scopes.gateErr
		if estimate {
			scopes, loadErr = c.scopes.estimate, c.scopes.estimateErr
		}
		if loadErr != nil {
			return nil, loadErr
		}
		return scopes[strings.ToLower(strings.TrimSpace(repository))], nil
	}
}

func isContextError(err error) bool {
	return err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

// manifestScopes is one verified load, split by who may see what:
// gate holds agentic manifests only, estimate holds every active
// manifest, agentic: off included (F64).
type manifestScopes struct {
	gate        map[string]*ghtriage.AgenticConfig
	estimate    map[string]*ghtriage.AgenticConfig
	gateErr     error
	estimateErr error
}

func loadManifestScopes(ctx context.Context, box *summa42runtime.Box, home string) manifestScopes {
	scopes := manifestScopes{
		gate:     map[string]*ghtriage.AgenticConfig{},
		estimate: map[string]*ghtriage.AgenticConfig{},
	}
	fail := func(err error) manifestScopes {
		scopes.gateErr, scopes.estimateErr = err, err
		return scopes
	}
	projects, err := project.New(box.Store, clock.System{}).List(ctx)
	if err != nil {
		return fail(fmt.Errorf("list projects for manifest scope: %w", err))
	}
	eng, _, err := project.LoadActivePolicyEngine(ctx, box.Store)
	if err != nil {
		return fail(fmt.Errorf("load active policy engine for manifest scope: %w", err))
	}
	for _, proj := range projects {
		if proj.State != project.StateActive || strings.TrimSpace(proj.ManifestSHA256) == "" {
			continue
		}
		_, m, _, err := project.New(box.Store, clock.System{}).VerifyActiveManifest(ctx, home, proj.Slug, eng)
		if err != nil {
			return fail(fmt.Errorf("verify active manifest for project %s: %w", proj.Slug, err))
		}
		for _, r := range m.Repositories {
			if r.Host != project.HostGitHub {
				continue
			}
			identity := strings.ToLower(strings.TrimSpace(r.Repository))
			scope := &ghtriage.AgenticConfig{
				Mode:            m.EffectiveAgenticMode(),
				AllowedPaths:    append([]string(nil), r.AllowedPaths...),
				AllowedPrefixes: append([]string(nil), r.AllowedPrefixes...),
				PipelinePaths:   append([]string(nil), r.PipelinePaths...),
				Greenfield:      r.Sandbox.Greenfield,
				// The shadow estimator (F58a) reads the same candidate
				// limits and registry mode the implementation stage
				// would enforce.
				MaxChangedPaths: r.Sandbox.MaxChangedPaths,
				MaxDiffBytes:    r.Sandbox.MaxDiffBytes,
				Registry: &teb.RegistryConfig{
					// The effective data class, as the implementation
					// wiring passes it: a private repository's
					// registry mode defaults to none, and the shadow
					// estimator records the effective mode.
					DataClass: r.EffectiveDataClass(m.DataClass),
					Mode:      r.Sandbox.RegistryAllowlist.Mode,
					Prefixes:  append([]string(nil), r.Sandbox.RegistryAllowlist.Prefixes...),
				},
			}
			if _, dup := scopes.estimate[identity]; dup {
				if scopes.estimateErr == nil {
					scopes.estimateErr = fmt.Errorf("repository %s is bound by more than one manifest", r.Repository)
				}
			} else {
				scopes.estimate[identity] = scope
			}
			if m.EffectiveAgenticMode() == project.AgenticOff {
				continue
			}
			if _, dup := scopes.gate[identity]; dup {
				return fail(fmt.Errorf("repository %s is bound by more than one agentic manifest", r.Repository))
			}
			scopes.gate[identity] = scope
		}
	}
	return scopes
}

// plannerConfig reserves tick budget by the operator's --model-timeout.
func plannerConfig(modelConfig climodel.Config) ghtriage.PlannerConfig {
	return ghtriage.PlannerConfig{ModelTimeout: modelConfig.Timeout}
}

// parseGHPlanFlags is run-gh-plan's flag parsing.
func parseGHPlanFlags(args []string) (mission string, grounding *ghtriage.GroundingConfig, modelConfig climodel.Config, err error) {
	return parseGHPlanFlagsCtx(context.Background(), args)
}

func parseGHPlanFlagsCtx(ctx context.Context, args []string) (mission string, grounding *ghtriage.GroundingConfig, modelConfig climodel.Config, err error) {
	flags := flag.NewFlagSet("run-gh-plan", flag.ContinueOnError)
	sourceFlags := registerGroundingFlags(flags)
	flags.StringVar(&mission, "mission", "", "mission ID whose ready GitHub issues are planned")
	registerTriageModelFlags(flags, "model binary writing an issue plan")
	if err = flags.Parse(args); err != nil {
		return
	}
	if strings.TrimSpace(mission) == "" || flags.NArg() != 0 {
		err = errors.New("run-gh-plan requires --mission and no positional arguments")
		return
	}
	if grounding, err = sourceFlags.config(); err != nil {
		err = fmt.Errorf("source configuration: %w", err)
		return
	}
	if modelConfig, err = triageModelConfig(flags); err != nil {
		return
	}
	err = checkStandaloneRoleDistinct(ctx, "producer", modelConfig.RunAsUser)
	return
}

func runGHPlan(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	args, projectID, err := takeProjectID("run-gh-plan", args)
	if err != nil {
		return err
	}
	mission, grounding, modelConfig, err := parseGHPlanFlagsCtx(ctx, args)
	if err != nil {
		return err
	}
	defer registerRoleHomesForCommand(ctx, modelConfig.RunAsUser, os.Getenv("SUMMA42_REVIEW_MODEL_USER"))()
	adapter, ok := triageModelAdapter(modelConfig, os.Stderr)
	if !ok {
		return fmt.Errorf("run-gh-plan needs a model: --model-binary %q is not usable", modelConfig.Binary)
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{
		StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath,
		CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine: material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	adapter = adapter.WithLedger(box.Store, "plan", "")
	resolveManifest, resolveEstimateManifest := manifestScopeResolvers(box, home)
	planner := ghtriage.NewPlanner(box.WorkflowCases(),
		box.Execution, box.Verification, box.Evidence, adapter).
		WithManifestResolver(resolveManifest).
		WithEstimateManifestResolver(resolveEstimateManifest).WithProject(projectID)
	planner.SetConfig(plannerConfig(modelConfig))
	if grounding != nil {
		if err := planner.SetGrounding(*grounding); err != nil {
			return err
		}
	}
	result, err := planner.Tick(ctx, domain.ID(strings.TrimSpace(mission)))
	if err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("encode planning result: %w", err)
	}
	// Shadow estimate store failures are reported but never change the
	// exit code, so the pipeline behaves as before (F58a Part 1).
	for _, failure := range result.EstimateFailures {
		fmt.Fprintf(os.Stderr, "shadow estimate not stored: %s\n", failure)
	}
	if len(result.Failures) > 0 {
		return fmt.Errorf("planning failed for %d case(s)", len(result.Failures))
	}
	return nil
}

// runGHTriageReview reviews every GitHub case of the mission once per observed
// state - that is, once per (decision, reviewer version, case state and latest
// assessment) it has not already recorded - and prints the result as JSON on
// stdout. A per-case failure is reported inside
// that JSON and on stderr, and it decides the exit code, because the reviewer
// records nothing for a case it could not review, and the case is not marked
// reviewed, so the next tick tries it again: the exit code is the only signal an
// operator gating on it alone ever gets that a case is failing. The result is
// encoded before the failure is reported, so the verdicts the tick did write are
// on stdout either way.
//
// The box is the driver's composition - no executor, no capability provider, no
// operation provider - because the reviewer changes nothing and calls none of
// them. It is not the worker's: the model is handed to the reviewer directly
// rather than registered as an executor, so a missing model is this command's
// error and not a box that starts without a triage kind.
func runGHTriageReview(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	args, projectID, err := takeProjectID("run-gh-triage-review", args)
	if err != nil {
		return err
	}
	missionID, modelConfig, err := parseGHTriageReviewFlagsCtx(ctx, args)
	if err != nil {
		return err
	}
	defer registerRoleHomesForCommand(ctx, os.Getenv("SUMMA42_MODEL_USER"), modelConfig.RunAsUser)()
	adapter, ok := triageModelAdapter(modelConfig, os.Stderr)
	if !ok {
		return fmt.Errorf("run-gh-triage-review needs a model: --model-binary %q is not usable", modelConfig.Binary)
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{
		StatePath:        cfg.DatabasePath,
		EvidencePath:     cfg.EvidencePath,
		CollectiveID:     cfg.CollectiveID,
		OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	adapter = adapter.WithLedger(box.Store, "triage-review", "")
	reviewer := ghtriage.NewReviewer(box.WorkflowCases(),
		box.Evidence, ghtriage.NewReviewIndex(box.Store, box.Clock), adapter, box.Clock).
		WithExecution(box.Execution).WithContainment(box.Containment).WithProject(projectID)
	result, err := reviewer.Tick(ctx, missionID)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("encode triage review result: %w", err)
	}
	return ghtriageReviewTickFailure(result)
}

// ghtriageReviewTickFailure turns a per-case failure into the subcommand's
// error. Skipped is not a failure: a case with no decision to review, and a
// case whose triage failed and was already reported by the driver, are both
// things the reviewer correctly did nothing about.
func ghtriageReviewTickFailure(result ghtriage.ReviewResult) error {
	if result.Failed == 0 {
		return nil
	}
	return fmt.Errorf("%d GitHub case(s) could not be reviewed", result.Failed)
}

const (
	defaultFinalVerifierID   = "final-verifier"
	defaultFinalVerifierType = "AUTOMATED"
)

// The default CLI identity is final-verifier/AUTOMATED; deployments can override both values.
type finalVerifierFlags struct {
	MissionID    domain.ID
	Project      string
	VerifierID   domain.ID
	VerifierType string
}

func parseFinalVerifierFlags(args []string) (finalVerifierFlags, time.Duration, error) {
	var mission, project, verifierID, verifierType string
	var pollInterval time.Duration
	flags := flag.NewFlagSet("run-final-verifier", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID for final verification cases")
	flags.StringVar(&project, "project", "", "ADO project scope (empty uses stored payload scope)")
	flags.StringVar(&verifierID, "verifier-id", defaultFinalVerifierID, "independent final verifier identity")
	flags.StringVar(&verifierType, "verifier-type", defaultFinalVerifierType, "independent final verifier type")
	flags.DurationVar(&pollInterval, "poll-interval", 30*time.Second, "interval between final verifier polls")
	if err := flags.Parse(args); err != nil {
		return finalVerifierFlags{}, 0, err
	}
	mission = strings.TrimSpace(mission)
	project = strings.TrimSpace(project)
	verifierID = strings.TrimSpace(verifierID)
	verifierType = strings.TrimSpace(verifierType)
	if mission == "" {
		return finalVerifierFlags{}, 0, errors.New("run-final-verifier requires --mission")
	}
	if verifierID == "" {
		return finalVerifierFlags{}, 0, errors.New("run-final-verifier requires a non-empty --verifier-id")
	}
	if verifierType == "" {
		return finalVerifierFlags{}, 0, errors.New("run-final-verifier requires a non-empty --verifier-type")
	}
	if pollInterval <= 0 {
		return finalVerifierFlags{}, 0, errors.New("run-final-verifier requires a positive --poll-interval")
	}
	return finalVerifierFlags{
		MissionID:    domain.ID(mission),
		Project:      project,
		VerifierID:   domain.ID(verifierID),
		VerifierType: verifierType,
	}, pollInterval, nil
}

func runFinalVerifier(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	verifierCfg, pollInterval, err := parseFinalVerifierFlags(args)
	if err != nil {
		return err
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	feedbackSink, err := buildFeedbackSink(cfg, "")
	if err != nil {
		return err
	}
	adoProvider, err := buildADOProviderFromEnv()
	if err != nil {
		return err
	}
	if adoProvider == nil {
		return errors.New("run-final-verifier requires ADO MCP configuration (SUMMA42_ADO_MCP_COMMAND and SUMMA42_ADO_ORGANIZATION)")
	}
	capabilityProviders := []capabilities.Provider{adoProvider}
	operationProviders, err := buildAdoEffectProviders(adoProvider)
	if err != nil {
		return err
	}
	if len(operationProviders) != 2 {
		return errors.New("run-final-verifier requires ADO comment and vote providers")
	}

	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath:           cfg.DatabasePath,
		EvidencePath:        cfg.EvidencePath,
		CollectiveID:        cfg.CollectiveID,
		OwnerPrincipalID:    cfg.OwnerPrincipalID,
		FieldFeedback:       cfg.FieldFeedback,
		FeedbackSink:        feedbackSink,
		PolicyEngine:        material.policyEngine,
		OperationProviders:  operationProviders,
		CapabilityProviders: capabilityProviders,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()
	if err := assessConfiguredProviders(ctx, box.Capabilities, adoProvider); err != nil {
		return fmt.Errorf("assess configured ADO capability provider: %w", err)
	}
	cases := box.WorkflowCases()
	verifier, err := adoreview.NewFinalVerifier(cases, box.Execution, box.Evidence, box.Verification, adoreview.FinalVerifierConfig{
		MissionID:    verifierCfg.MissionID,
		Project:      verifierCfg.Project,
		Comment:      operationProviders[0],
		Vote:         operationProviders[1],
		VerifierID:   verifierCfg.VerifierID,
		VerifierType: verifierCfg.VerifierType,
	})
	if err != nil {
		return fmt.Errorf("construct ADO final verifier: %w", err)
	}
	return verifier.Run(ctx, pollInterval)
}

// explicitBinary reports whether --<prefix>-binary was passed.
func explicitBinary(flags *flag.FlagSet, prefix string) bool {
	set := false
	flags.Visit(func(f *flag.Flag) { set = set || f.Name == prefix+"-binary" })
	return set
}
