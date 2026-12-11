package runtime

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/approvals"
	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/audit"
	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/capabilities"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/company"
	"github.com/SofiaFlux/summa42/internal/containment"
	"github.com/SofiaFlux/summa42/internal/detection"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/emergency"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/executors"
	"github.com/SofiaFlux/summa42/internal/experience"
	"github.com/SofiaFlux/summa42/internal/fieldfeedback"
	"github.com/SofiaFlux/summa42/internal/invariant"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/obligation"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/policy"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/quarantine"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/runmanifest"
	"github.com/SofiaFlux/summa42/internal/scheduler"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/wake"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

// DefaultLeaseDuration is the default Attempt lease duration when callers do
// not specify one.
const DefaultLeaseDuration = 5 * time.Minute

const defaultLeaseDuration = DefaultLeaseDuration

type Config struct {
	StatePath           string
	EvidencePath        string
	Clock               clock.Clock
	CollectiveID        domain.ID
	OwnerPrincipalID    domain.ID
	FieldFeedback       localconfig.FieldFeedbackConfig
	FeedbackSink        fieldfeedback.Sink
	PolicyEngine        policy.PolicyEngine
	OperationProviders  []operations.Provider
	CapabilityProviders []capabilities.Provider
	Executors           map[string]executors.Executor
	ExecutorPreference  scheduler.ExecutorPreference
	TaskClassRouting    map[string]string
	TEBProfile          teb.Profile
	RuntimeVersion      string
	RuntimeCommit       string
	LeaseDuration       time.Duration
	CubeID              domain.ID
	CubePrincipalID     domain.ID
}

type Box struct {
	Store         *state.Store
	Clock         clock.Clock
	Projects      *project.Service
	Board         *board.Service
	Purpose       *purpose.Service
	Execution     *execution.Service
	Evidence      *evidence.Store
	Verification  *verification.Service
	Resources     *resources.Service
	RunManifests  *runmanifest.Service
	Approvals     *approvals.Service
	FieldObserver *fieldfeedback.Observer
	Feedback      *fieldfeedback.Feedback
	Sanitizer     fieldfeedback.Sanitizer
	Experience    *experience.Service
	Operations    *operations.Service
	Capabilities  *capabilities.Registry
	Scheduler     *scheduler.Service
	Wake          *wake.Service
	Audit         *audit.Service
	Quarantine    *quarantine.Service
	Emergency     *emergency.Service
	Containment   *containment.Service
	Detector      *detection.Detector
	Attention     *attention.Service
	Obligations   *obligation.Service
	Planner       *obligation.PlannerAdapter
	Company       *company.Service
	Invariants    *invariant.Service
	Policy        policy.PolicyEngine
	Executors     map[string]executors.Executor
	TEBProfile    teb.Profile
	CollectiveID  domain.ID
	CubeID        domain.ID
	CubePrincipal domain.ID

	leaseDuration time.Duration
	shutdown      chan struct{}
	shutdownOnce  sync.Once
	closeOnce     sync.Once
	closeErr      error
}

func Open(ctx context.Context, cfg Config) (*Box, error) {
	if ctx == nil {
		return nil, errors.New("runtime context is required")
	}
	cfg.StatePath = strings.TrimSpace(cfg.StatePath)
	cfg.EvidencePath = strings.TrimSpace(cfg.EvidencePath)
	cfg.CollectiveID = domain.ID(strings.TrimSpace(string(cfg.CollectiveID)))
	cfg.OwnerPrincipalID = domain.ID(strings.TrimSpace(string(cfg.OwnerPrincipalID)))
	if cfg.StatePath == "" || cfg.EvidencePath == "" {
		return nil, errors.New("state and evidence paths are required")
	}
	if cfg.CollectiveID == "" {
		return nil, errors.New("collective id is required")
	}
	if cfg.OwnerPrincipalID == "" {
		return nil, errors.New("Owner principal id is required")
	}
	if cfg.PolicyEngine == nil {
		return nil, errors.New("policy engine is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.System{}
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = defaultLeaseDuration
	}
	if cfg.TEBProfile.Name == "" {
		cfg.TEBProfile = teb.UnenforcedProfile("local-host")
	}
	if err := cfg.TEBProfile.Validate(); err != nil {
		return nil, fmt.Errorf("TEB profile: %w", err)
	}
	policySnapshot, err := capturePolicySnapshot(cfg.PolicyEngine)
	if err != nil {
		return nil, fmt.Errorf("capture policy metadata for Attempt manifests: %w", err)
	}
	buildMetadata := resolveBuildMetadata(cfg.RuntimeVersion, cfg.RuntimeCommit)

	store, err := state.Open(ctx, cfg.StatePath)
	if err != nil {
		return nil, err
	}
	closeStore := true
	defer func() {
		if closeStore {
			_ = store.DB().Close()
		}
	}()

	projectSvc := project.New(store, cfg.Clock)
	purposes := purpose.New(store, cfg.Clock)
	runManifestSvc := runmanifest.New(store, runmanifest.StaticContext{
		Build:      buildMetadata,
		Policy:     policySnapshot,
		TEBProfile: cfg.TEBProfile,
	})
	executionSvc := execution.New(store, cfg.Clock, purposes, runManifestSvc)
	evidenceStore, err := evidence.New(store, cfg.EvidencePath, cfg.Clock)
	if err != nil {
		return nil, err
	}
	verificationSvc := verification.New(store, cfg.Clock, executionSvc)
	boardSvc := board.NewService(store, cfg.Clock, purposes, evidenceStore)
	resourceSvc := resources.New(store, cfg.Clock)
	approvalSvc := approvals.New(store, cfg.Clock)
	feedbackSvc := fieldfeedback.NewFeedback(store, cfg.Clock)
	if err := feedbackSvc.ConfigureEmission(executionSvc, cfg.FieldFeedback, cfg.OwnerPrincipalID); err != nil {
		return nil, fmt.Errorf("configure field feedback: %w", err)
	}
	operationProviders := append([]operations.Provider(nil), cfg.OperationProviders...)
	if cfg.FieldFeedback.Enabled && cfg.FieldFeedback.Mode != localconfig.FeedbackModeLocalOnly {
		if cfg.FeedbackSink != nil {
			provider, err := fieldfeedback.NewProvider(
				cfg.FieldFeedback.Provider,
				cfg.FieldFeedback.Destination,
				feedbackSvc,
				cfg.FeedbackSink,
			)
			if err != nil {
				return nil, fmt.Errorf("construct field feedback provider: %w", err)
			}
			operationProviders = append(operationProviders, provider)
		} else if !hasOperationProvider(operationProviders, cfg.FieldFeedback.Provider) {
			return nil, errors.New("field feedback export is enabled but no feedback sink/provider is configured")
		}
	}
	operationsSvc := operations.New(store, cfg.Clock, executionSvc, cfg.PolicyEngine, resourceSvc, approvalSvc, cfg.CollectiveID, operationProviders...)
	capabilityRegistry := capabilities.NewRegistry(store, cfg.Clock, executionSvc, cfg.CapabilityProviders...)
	var schedulerSvc *scheduler.Service
	var wakeSvc *wake.Service
	auditSvc := audit.New(store, cfg.Clock)
	fieldObserver := fieldfeedback.NewObserver(store, cfg.Clock, cfg.CollectiveID)
	denyPatterns := make([]*regexp.Regexp, 0, len(cfg.FieldFeedback.DenyPatterns))
	for _, raw := range cfg.FieldFeedback.DenyPatterns {
		pattern, err := regexp.Compile(raw)
		if err != nil {
			return nil, fmt.Errorf("compile field feedback deny pattern: %w", err)
		}
		denyPatterns = append(denyPatterns, pattern)
	}
	sanitizer, err := fieldfeedback.NewDeterministicSanitizer(
		store, cfg.Clock, feedbackSvc,
		fieldfeedback.DeterministicSanitizerConfig{
			Version: "deterministic-v1", DenyPatterns: denyPatterns, AllowExecutorMetadata: false,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("construct field feedback sanitizer: %w", err)
	}
	experienceSvc := experience.New(store, cfg.Clock, approvalSvc, auditSvc, cfg.OwnerPrincipalID)
	quarantineSvc := quarantine.NewService(store, cfg.Clock)
	emergencySvc := emergency.NewService(store, cfg.Clock, cfg.OwnerPrincipalID)
	// The dead man horizon is the Owner's setting (default seven days), never
	// a function of this process's lease duration.
	if err := emergencySvc.EnsureDefaults(ctx, 0); err != nil {
		return nil, fmt.Errorf("ensure emergency defaults: %w", err)
	}
	// Break glass and Owner absence close Attempt leasing, not only effects.
	executionSvc.SetLeaseGate(emergencySvc)
	executionSvc.SetEnvelopeChecker(resourceSvc)
	operationsSvc.SetEmergency(emergencySvc)
	capabilityRegistry.SetEmergency(emergencySvc)
	containmentSvc := containment.NewService(store, cfg.Clock, cfg.OwnerPrincipalID)
	operationsSvc.SetAttemptContainment(containmentSvc)
	capabilityRegistry.SetContainment(containmentSvc)
	detector := detection.NewDetector(store, cfg.Clock, containmentSvc)
	capabilityRegistry.SetDetector(detector)
	operationsSvc.SetDetector(detector)
	attentionSvc := attention.NewService(store, cfg.Clock, cfg.OwnerPrincipalID)
	obligationSvc := obligation.NewService(store, cfg.Clock)
	companySvc := company.NewService(store, cfg.Clock)
	invariantSvc := invariant.NewService(store, cfg.Clock, companySvc, containmentSvc, attentionSvc, evidenceStore)

	cubeID := cfg.CubeID
	cubePrincipalID := cfg.CubePrincipalID
	if cubeID == "" || cubePrincipalID == "" {
		var metaCubePrincipal string
		if err := store.DB().QueryRowContext(ctx, `SELECT cube_principal_id FROM collective_metadata WHERE singleton = 1`).Scan(&metaCubePrincipal); err == nil {
			if cubePrincipalID == "" {
				cubePrincipalID = domain.ID(metaCubePrincipal)
			}
			if cubeID == "" {
				cubeID = domain.ID("cube_" + metaCubePrincipal)
			}
		}
	}
	if cubeID != "" && cubePrincipalID != "" {
		var principalExists int
		if err := store.DB().QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE principal_id = ?`, cubePrincipalID).Scan(&principalExists); err == nil && principalExists > 0 {
			if _, err := quarantineSvc.RegisterCube(ctx, cubeID, cubePrincipalID); err != nil {
				return nil, fmt.Errorf("register local cube in quarantine registry: %w", err)
			}
		}
		operationsSvc.SetQuarantine(quarantineSvc, cubeID)
		capabilityRegistry.SetQuarantine(quarantineSvc, cubeID)
	}
	preferences := make([]scheduler.ExecutorPreference, 0, 2)
	if len(cfg.TaskClassRouting) > 0 {
		preferences = append(preferences, scheduler.TaskClassRouting(cfg.TaskClassRouting))
	}
	if cfg.ExecutorPreference != nil {
		preferences = append(preferences, cfg.ExecutorPreference)
	} else {
		preferences = append(preferences, experienceSvc)
	}
	schedulerSvc = scheduler.New(store, cfg.Clock, purposes, executionSvc, resourceSvc, cfg.LeaseDuration, preferences...)
	// The planner needs the scheduler that exists only from here on.
	plannerAdapter := obligation.NewPlannerAdapter(obligationSvc, schedulerSvc)
	wakeSvc = wake.New(store, cfg.Clock, schedulerSvc)

	executorSet := make(map[string]executors.Executor, len(cfg.Executors)+1)
	for name, executor := range cfg.Executors {
		name = strings.TrimSpace(name)
		if name != "" && executor != nil {
			executorSet[name] = executor
		}
	}
	if cfg.FieldFeedback.Enabled && cfg.FieldFeedback.Mode != localconfig.FeedbackModeLocalOnly {
		emitter, err := fieldfeedback.NewEmitExecutor(feedbackSvc, operationsSvc, cfg.FieldFeedback.Provider)
		if err != nil {
			return nil, fmt.Errorf("construct feedback emitter: %w", err)
		}
		if _, exists := executorSet["feedback-emitter"]; exists {
			return nil, errors.New("feedback-emitter executor kind is reserved")
		}
		executorSet["feedback-emitter"] = emitter
	}

	box := &Box{
		Store:         store,
		Clock:         cfg.Clock,
		Projects:      projectSvc,
		Board:         boardSvc,
		Purpose:       purposes,
		Execution:     executionSvc,
		Evidence:      evidenceStore,
		Verification:  verificationSvc,
		Resources:     resourceSvc,
		RunManifests:  runManifestSvc,
		Approvals:     approvalSvc,
		FieldObserver: fieldObserver,
		Feedback:      feedbackSvc,
		Sanitizer:     sanitizer,
		Experience:    experienceSvc,
		Operations:    operationsSvc,
		Capabilities:  capabilityRegistry,
		Scheduler:     schedulerSvc,
		Wake:          wakeSvc,
		Audit:         auditSvc,
		Quarantine:    quarantineSvc,
		Emergency:     emergencySvc,
		Containment:   containmentSvc,
		Detector:      detector,
		Attention:     attentionSvc,
		Obligations:   obligationSvc,
		Planner:       plannerAdapter,
		Company:       companySvc,
		Invariants:    invariantSvc,
		Policy:        cfg.PolicyEngine,
		Executors:     executorSet,
		TEBProfile:    cfg.TEBProfile,
		CollectiveID:  cfg.CollectiveID,
		CubeID:        cubeID,
		CubePrincipal: cubePrincipalID,
		shutdown:      make(chan struct{}),
		leaseDuration: cfg.LeaseDuration,
	}
	closeStore = false
	return box, nil
}

// WorkflowCases returns a workflowcase.Service wired to this Box's store,
// clock, purpose service, and kernel Kanban board.
func (b *Box) WorkflowCases() *workflowcase.Service {
	if b == nil {
		return nil
	}
	return workflowcase.New(b.Store, b.Clock, b.Purpose).WithBoard(b.Board)
}

// RecoveryReport counts what one Recover pass repaired.
type RecoveryReport struct {
	ExpiredLeases        int
	ReconciledOperations int
	// SkippedOperations were left untouched: no provider here, or dispatched
	// too recently to rule out a live dispatch in another process.
	SkippedOperations int
}

// Recover expires stale leases and reconciles DISPATCHED / unresolved
// operations by provider lookup (never by redispatch). Call it at start and on
// every worker tick; errors are returned, not swallowed.
func (b *Box) Recover(ctx context.Context) (RecoveryReport, error) {
	return b.recover(ctx, "")
}

// RecoverForProject is Recover scoped to one Project: only expired leases of
// that Project's tasks (plus project-less collective work, the same scope a
// project-filtered worker leases) are expired and requeued. The operations
// half stays unscoped on purpose: external_operations carries no Project
// attribution, and ReconcilePending never leases, requeues, or redispatches
// tasks — it only reconciles a dispatched operation's provider outcome — so
// it cannot move another Project's task work.
func (b *Box) RecoverForProject(ctx context.Context, projectID domain.ID) (RecoveryReport, error) {
	if strings.TrimSpace(string(projectID)) == "" {
		return RecoveryReport{}, errors.New("project id is required for scoped recovery")
	}
	return b.recover(ctx, projectID)
}

func (b *Box) recover(ctx context.Context, projectID domain.ID) (RecoveryReport, error) {
	var report RecoveryReport
	if b == nil || b.Wake == nil || b.Operations == nil {
		return report, errors.New("runtime box is not configured for recovery")
	}
	var err error
	if strings.TrimSpace(string(projectID)) == "" {
		report.ExpiredLeases, err = b.Wake.RecoverExpiredLeases(ctx)
	} else {
		report.ExpiredLeases, err = b.Wake.RecoverExpiredLeasesForProject(ctx, projectID)
	}
	if err != nil {
		return report, fmt.Errorf("recover expired leases: %w", err)
	}
	result, err := operations.NewReconciler(b.Operations).ReconcilePending(ctx, b.leaseDuration)
	report.ReconciledOperations, report.SkippedOperations = result.Reconciled, result.Skipped
	if err != nil {
		return report, fmt.Errorf("reconcile pending operations: %w", err)
	}
	return report, nil
}

func (b *Box) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		_ = b.RequestShutdown(context.Background())
		if b.Store != nil && b.Store.DB() != nil {
			b.closeErr = b.Store.DB().Close()
		}
	})
	return b.closeErr
}

func (b *Box) RequestShutdown(context.Context) error {
	if b == nil {
		return errors.New("runtime box is not configured")
	}
	b.shutdownOnce.Do(func() { close(b.shutdown) })
	return nil
}

func (b *Box) ShutdownRequested() <-chan struct{} {
	if b == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return b.shutdown
}

func hasOperationProvider(providers []operations.Provider, name string) bool {
	name = strings.TrimSpace(name)
	for _, provider := range providers {
		if provider != nil && provider.Name() == name {
			return true
		}
	}
	return false
}
