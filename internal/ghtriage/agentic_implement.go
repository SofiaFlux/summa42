package ghtriage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const KindAgenticFallback = "implementation.fallback.v1"

// KindAgenticDaemonMode records the Docker daemon mode (rootless /
// rootful / unknown) observed for an Attempt (F12). Evidence only: the
// ownership scheme is identical in every mode and the value never
// gates the run.
const KindAgenticDaemonMode = "agentic.daemon_mode.v1"

// KindAgenticCleanupFailed records a failed workspace cleanup (the
// cleanup container and/or the host RemoveAll of the attempt parent)
// for an Attempt (F12). See executeSandboxBundleAttempt for when such
// a failure is evidence-only and when it also fails the Attempt.
const KindAgenticCleanupFailed = "agentic.cleanup.failed.v1"

// AgenticConfig configures optional OCI-sandboxed agentic implementation on Implementer.
type AgenticConfig struct {
	Mode                 string
	DockerBinary         string
	Image                string
	Entrypoint           string
	CostControl          string
	Model                string
	AllowedPaths         []string
	AllowedPrefixes      []string
	PipelinePaths        []string
	AllowExecutableEdits bool
	Greenfield           bool
	Limits               teb.ResourceLimits
	WallTime             time.Duration
	Registry             *teb.RegistryConfig
	Fetch                *teb.MediatedFetchConfig
	ProviderRoutes       []teb.ProxyRoute
	UsageSink            teb.ProxyUsageSink
	WatchRegistry        *teb.WatcherRegistry
	WatchInterval        time.Duration
	CheckpointInterval   time.Duration
	PublishMode          string
	MaxChangedPaths      int
	MaxDiffBytes         int
	MaxParallelSandboxes int
	ResolveWriteArgs     func(model string, inspectVerified, egressVerified bool) ([]string, error)
}

func (i *Implementer) WithAgentic(cfg AgenticConfig) *Implementer {
	c := cfg
	i.agentic = &c
	return i
}

func (i *Implementer) tryPrepareAgentic(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	input ImplementationInput,
	sourceRepo, root string,
	expected ImplementationRecord,
	cfg repoworkspace.Config,
	sourceState string,
) (res ImplementationResult, handled bool, err error) {
	if i.agentic == nil {
		return ImplementationResult{}, false, nil
	}
	mode := strings.TrimSpace(i.agentic.Mode)
	if mode == "" || mode == "off" {
		return ImplementationResult{}, false, nil
	}
	if strings.TrimSpace(i.agentic.CostControl) != "PREPAID_QUOTA" {
		return ImplementationResult{}, true, errors.New("agentic implementation refused: requires cost_control=PREPAID_QUOTA until money ledger ships")
	}
	if err := checkAgenticProviderRoutes(i.agentic.ProviderRoutes); err != nil {
		return ImplementationResult{}, true, err
	}

	binary := strings.TrimSpace(i.agentic.DockerBinary)
	if binary == "" {
		binary = "docker"
	}
	prov := teb.NewDockerProvider(binary)
	if !prov.Available(ctx) {
		if mode == "required" || task.RequiredEnforcement == domain.EnforcementEnforced {
			return ImplementationResult{}, true, fmt.Errorf("%w: agentic=required demands an available Docker/OCI runtime", teb.ErrProviderUnavailable)
		}
		if err := i.recordAgenticFallback(ctx, c.ID, "docker provider unavailable"); err != nil {
			return ImplementationResult{}, true, err
		}
		return ImplementationResult{}, false, nil
	}
	if i.agentic.ResolveWriteArgs == nil {
		return ImplementationResult{}, true, errors.New("agentic profile ResolveWriteArgs gate is required")
	}

	out, err := i.runAgenticAttempt(ctx, prov, c, task, input, sourceRepo, root, expected, cfg, sourceState)
	return out, true, err
}

// checkAgenticProviderRoutes enforces F11 (C5.md:25): there is no default
// provider route. The caller in cmd/summa42-box builds the route with the
// Box-held OAuth TokenProvider; a missing or credential-less route refuses
// the Attempt (a config error, in required and preferred mode alike) instead
// of forwarding model requests with no credential.
func checkAgenticProviderRoutes(routes []teb.ProxyRoute) error {
	if len(routes) == 0 {
		return errors.New("agentic implementation refused: no provider route with a credential is configured")
	}
	for _, r := range routes {
		if r.TokenProvider == nil || r.NoCredential {
			return fmt.Errorf("agentic implementation refused: provider route %s has no TokenProvider (NoCredential routes are for tests and diagnostics only)", r.Prefix)
		}
	}
	return nil
}

func (i *Implementer) recordAgenticFallback(ctx context.Context, caseID domain.ID, reason string) error {
	raw, _ := json.Marshal(map[string]any{
		"schema":      KindAgenticFallback,
		"case_id":     caseID,
		"mode":        "json_edits",
		"enforcement": string(domain.EnforcementUnenforced),
		"reason":      reason,
	})
	_, err := i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      KindAgenticFallback,
		Subject:   string(caseID),
		MediaType: "application/json",
	})
	return err
}

// agenticWallTime is the Attempt wall-time limit, defaulting to two hours. It
// bounds the host-side context and is exported to the sandbox entrypoint as
// S42_WALL_SECONDS so the container kills its own process group as a backstop.
func (i *Implementer) agenticWallTime() time.Duration {
	if i.agentic != nil && i.agentic.WallTime > 0 {
		return i.agentic.WallTime
	}
	return 2 * time.Hour
}

// agenticPlanDocument is the document mounted read-only at
// teb.PlanMountPath for an agentic Attempt. Without prior reviews it is
// the canonical accepted plan, byte for byte (F10). A repair Attempt
// (F63) gets one JSON document holding the canonical plan, the
// PriorReviewsNote marking the reasons untrusted, and the reasons
// themselves: the JSON stage already receives them in its input, and an
// agentic repair that cannot see why the earlier candidate was sent back
// starts blind. Nothing else from the review goes in (R12): the reasons
// are evidence the Box stored and chose to project, never instructions.
func agenticPlanDocument(input ImplementationInput) ([]byte, error) {
	planBytes, err := input.Plan.Canonical()
	if err != nil {
		return nil, err
	}
	if len(input.PriorReviews) == 0 {
		return planBytes, nil
	}
	return json.Marshal(struct {
		Plan         json.RawMessage `json:"plan"`
		Note         string          `json:"note"`
		PriorReviews []PriorReview   `json:"prior_reviews"`
	}{
		Plan:         planBytes,
		Note:         PriorReviewsNote,
		PriorReviews: input.PriorReviews,
	})
}

func (i *Implementer) runAgenticAttempt(
	ctx context.Context,
	prov *teb.DockerProvider,
	c workflowcase.Case,
	task domain.Task,
	input ImplementationInput,
	sourceRepo, root string,
	expected ImplementationRecord,
	cfg repoworkspace.Config,
	sourceState string,
) (ImplementationResult, error) {
	lease := ImplementationLease(i.modelTimeout, len(input.Plan.Source.ValidationCommands), i.validator.Timeout())
	wallTime := i.agenticWallTime()

	// F02: the unified owner scope (plan ∩ manifest, minus pipeline paths)
	// is computed once, before any attempt is consumed. An empty scope
	// fails closed: no sandbox, no attempt, no JSON fallback — falling
	// back would implement plan paths outside the manifest scope.
	scope := OwnerScope(input.Plan, i.agentic)
	if scope.Empty() {
		return ImplementationResult{}, errors.New("agentic implementation refused: empty owner scope (plan scope and manifest scope do not intersect)")
	}

	attempt, err := i.exec.StartAttempt(ctx, task.ID, "github-issue-agentic-implementer", lease)
	if err != nil {
		current, getErr := i.exec.Task(ctx, task.ID)
		if getErr == nil && current.State != domain.TaskEligible {
			return ImplementationResult{Busy: true}, nil
		}
		return ImplementationResult{}, err
	}
	fail := func(cause error) (ImplementationResult, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		cleanupErr := failStage(cleanup, i.cases, i.exec, i.evidence, c, task.ID, attempt.ID, "agentic-implementation", cause)
		return ImplementationResult{}, errors.Join(cause, cleanupErr)
	}

	runCtx, cancel := context.WithTimeout(ctx, wallTime)
	defer cancel()

	// F02: a sub_tasks plan fans out into parallel child sandboxes, each
	// confined to the sub-task scope intersected with the unified owner
	// scope (see runFanOutAttempt). Keep this dispatch: it is the only
	// production caller of runFanOutAttempt, and removing it would let a
	// sub_tasks plan silently run in a single sandbox with its sub_tasks
	// ignored.
	if len(input.Plan.SubTasks) > 0 {
		return i.runFanOutAttempt(runCtx, ctx, prov, c, task, attempt, lease, input, sourceRepo, root, expected, cfg, sourceState, fail)
	}

	// F10: the agent receives the accepted plan. Serialize the accepted
	// plan (JSON, already validated); a serialization failure fails the
	// attempt — there is no silent run without a plan. F63: a repair
	// Attempt also receives the reviewer's reasons (agenticPlanDocument).
	planBytes, err := agenticPlanDocument(input)
	if err != nil {
		return fail(fmt.Errorf("agentic implementation refused: accepted plan cannot be serialized: %w", err))
	}

	boxRepo, collected, err := i.executeSandboxBundleAttempt(runCtx, sandboxBundleParams{
		c:                 c,
		task:              task,
		attempt:           attempt,
		lease:             lease,
		cfg:               cfg,
		sourceRepo:        sourceRepo,
		root:              root,
		sourceState:       sourceState,
		allowedPaths:      scope.Paths,
		allowedPrefixes:   nil,
		greenfield:        false,
		enableCheckpoints: true,
		wallTime:          wallTime,
		planText:          planBytes,
	}, prov)
	if err != nil {
		return fail(err)
	}
	return i.finalizeAgenticCandidate(runCtx, c, task, attempt, input, sourceRepo, boxRepo, sourceState, cfg.Commit, expected, collected, nil, nil, dependencyHold{planEvidenceID: expected.PlanEvidenceID}, fail)
}

// finalizeAgenticCandidate runs the dependency gate, validation and record
// completion for a collected candidate. hold carries the fan-out children
// waiting on the candidate and, on a dependency resume (F24b), the hold
// being resumed, whose exact change set the gate then requires.
func (i *Implementer) finalizeAgenticCandidate(
	runCtx context.Context,
	c workflowcase.Case,
	task domain.Task,
	attempt domain.Attempt,
	input ImplementationInput,
	sourceRepo, boxRepo, sourceState, baseSHA string,
	expected ImplementationRecord,
	collected repoworkspace.CollectBundleResult,
	childTaskIDs []domain.ID,
	childEvidenceIDs []domain.ID,
	hold dependencyHold,
	fail func(error) (ImplementationResult, error),
) (ImplementationResult, error) {
	if err := i.checkCollectedSize(runCtx, boxRepo, collected); err != nil {
		return fail(err)
	}
	if depRes, held, depErr := i.enforceDependencyGate(runCtx, c, task, attempt, input.Plan.Repository, boxRepo, baseSHA, collected, hold); depErr != nil {
		return fail(depErr)
	} else if held {
		return depRes, nil
	}

	cmds, err := i.validator.ValidateCandidate(runCtx, boxRepo, collected.Candidate, input.Plan.Source.ValidationCommands)
	if err != nil {
		return fail(err)
	}
	finalSourceState, err := repoworkspace.SourceState(runCtx, sourceRepo)
	if err != nil {
		return fail(err)
	}
	if finalSourceState != sourceState {
		return fail(errors.New("source repository changed during agentic implementation or validation"))
	}

	expected.SourceStateHash = sourceState
	expected.TaskID = task.ID
	expected.AttemptID = attempt.ID
	expected.Fence = attempt.FenceGeneration
	expected.Workspace = boxRepo
	expected.Summary = "Collected verified Git bundle candidate"
	expected.Candidate = collected.Candidate
	expected.Commands = cmds
	expected.AllPassed = true
	for _, cmdRes := range cmds {
		expected.AllPassed = expected.AllPassed && cmdRes.Passed
	}

	recordRaw, err := json.Marshal(expected)
	if err != nil {
		return fail(err)
	}
	object, err := i.evidence.Put(runCtx, bytes.NewReader(recordRaw), evidence.Metadata{
		Kind:      KindImplementation,
		Subject:   string(attempt.ID),
		MediaType: "application/json",
	})
	if err != nil {
		return ImplementationResult{}, err
	}
	if err := i.completeRecord(runCtx, c, attempt.ID, object.ID); err != nil {
		return ImplementationResult{}, err
	}
	return ImplementationResult{EvidenceID: object.ID, ChildTaskIDs: childTaskIDs, Record: &expected}, nil
}

// candidateLimits returns the manifest candidate caps, defaulting to
// the shared code ceilings.
func (i *Implementer) candidateLimits() (int, int) {
	maxPaths := repoworkspace.MaxCandidatePaths
	maxBytes := repoworkspace.MaxCandidateBytes
	if i.agentic != nil {
		if i.agentic.MaxChangedPaths > 0 {
			maxPaths = i.agentic.MaxChangedPaths
		}
		if i.agentic.MaxDiffBytes > 0 {
			maxBytes = i.agentic.MaxDiffBytes
		}
	}
	return maxPaths, maxBytes
}

// checkReviewMeasure refuses a candidate review could not project,
// using the one review-byte measure (before plus after contents).
// max_diff_bytes means review bytes; for an existing manifest this
// only narrows. The export measure stays apart (F26 part O, O1).
func (i *Implementer) checkReviewMeasure(ctx context.Context, dir string, candidate repoworkspace.Candidate) error {
	maxPaths, maxBytes := i.candidateLimits()
	_, err := repoworkspace.PlanReview(ctx, dir, candidate, maxPaths, maxBytes)
	return err
}

// checkCollectedSize applies the candidate caps shared with review
// (F26): the manifest limits when set, otherwise
// MaxCandidatePaths/Bytes, measured in review bytes. Separately, a
// candidate over the API export limits (Oversized) needs a publish
// mode that can push; raised manifest limits alone are not push
// consent, which matches publishRoute (F28).
func (i *Implementer) checkCollectedSize(ctx context.Context, dir string, collected repoworkspace.CollectBundleResult) error {
	if err := i.checkReviewMeasure(ctx, dir, collected.Candidate); err != nil {
		return err
	}
	if collected.Oversized {
		pubMode := strings.TrimSpace(i.agentic.PublishMode)
		if pubMode != "git_push" && pubMode != "auto" && !i.agentic.Greenfield {
			return errors.New("candidate exceeds M1A-T3 limits (64 files / 256 KiB); enable git_push or auto publish_mode")
		}
	}
	return nil
}

type sandboxBundleParams struct {
	c                 workflowcase.Case
	task              domain.Task
	attempt           domain.Attempt
	lease             time.Duration
	cfg               repoworkspace.Config
	sourceRepo        string
	root              string
	sourceState       string
	allowedPaths      []string
	allowedPrefixes   []string
	greenfield        bool
	extraEnv          map[string]string
	enableCheckpoints bool
	wallTime          time.Duration
	// planText, when non-empty, is the agenticPlanDocument the agent
	// container receives as a read-only file mounted at
	// teb.PlanMountPath (F10, F54, F63): the canonical accepted plan,
	// or on a repair the plan with the reviewer's reasons beside it.
	// The single-sandbox path and every fan-out child set it.
	planText []byte
}

// createAttemptParent creates the F12 attempt parent directory
// <root>/<attemptID>-<random hex> with mode 0711 (explicit chmod, so
// the host umask cannot widen or narrow it) plus its export dir
// <parent>/out, also 0711. The random suffix keeps the path
// unguessable while the parent is world-traversable (0711: traverse
// without listing), which is what lets the sandbox UID reach the two
// bind mounts inside in every daemon mode without 0777 or ACLs. The
// workspace itself is <parent>/workspace, created by the checkout.
func createAttemptParent(root string, attemptID domain.ID) (parent, workspace, exportDir string, err error) {
	for range 16 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", "", "", fmt.Errorf("attempt parent suffix: %w", err)
		}
		parent = filepath.Join(root, string(attemptID)+"-"+hex.EncodeToString(suffix[:]))
		if err := os.Mkdir(parent, 0o711); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", "", err
		}
		if err := os.Chmod(parent, 0o711); err != nil {
			return "", "", "", errors.Join(err, os.RemoveAll(parent))
		}
		exportDir = filepath.Join(parent, "out")
		if err := os.Mkdir(exportDir, 0o711); err != nil {
			return "", "", "", errors.Join(err, os.RemoveAll(parent))
		}
		if err := os.Chmod(exportDir, 0o711); err != nil {
			return "", "", "", errors.Join(err, os.RemoveAll(parent))
		}
		return parent, filepath.Join(parent, "workspace"), exportDir, nil
	}
	return "", "", "", errors.New("attempt parent: could not allocate a unique directory")
}

// recordAgenticEvidence stores one JSON evidence record for an
// Attempt. A missing evidence store is an error, never a silent skip:
// callers fail closed on it.
func (i *Implementer) recordAgenticEvidence(ctx context.Context, kind string, attemptID domain.ID, payload map[string]any) error {
	if i == nil || i.evidence == nil {
		return fmt.Errorf("evidence store is not configured for %s record", kind)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      kind,
		Subject:   string(attemptID),
		MediaType: "application/json",
	})
	return err
}

// recordDaemonModeEvidence records the daemon mode as evidence only
// (F12, Opus decision): it never gates the Attempt, so a failure to
// write the record is deliberately not returned — gating on the
// evidence write would gate on the daemon mode by the back door. The
// ownership scheme is identical in every mode, so nothing downstream
// depends on this record existing.
func (i *Implementer) recordDaemonModeEvidence(ctx context.Context, attemptID domain.ID, mode string) {
	_ = i.recordAgenticEvidence(ctx, KindAgenticDaemonMode, attemptID, map[string]any{
		"schema":     KindAgenticDaemonMode,
		"attempt_id": attemptID,
		"mode":       mode,
		"created_at": time.Now().UTC(),
	})
}

func (i *Implementer) executeSandboxBundleAttempt(runCtx context.Context, p sandboxBundleParams, prov *teb.DockerProvider) (boxRepo string, collected repoworkspace.CollectBundleResult, err error) {
	// F12: the workspace and the export dir live inside a per-Attempt
	// parent (0711, random-hex suffix) under p.root. The Box creates
	// and checks out as itself, then hands both mounts to the sandbox
	// UID via the ownership container; after that handoff the Box
	// never reads or runs git in the workspace on the host again —
	// the candidate crosses back only as the exported bundle, and
	// cleanup empties both mounts from inside a container before the
	// Box removes the parent.
	parent, destination, exportDir, err := createAttemptParent(p.root, p.attempt.ID)
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	handedOff := false
	candidateCollected := false
	cleanupDone := false
	// runCleanup removes the attempt parent on every exit path. Before
	// a successful ownership handoff the tree is still Box-owned, so a
	// plain RemoveAll is correct; after the handoff the cleanup
	// container (sandbox UID) empties workspace+out first and only
	// then does the Box RemoveAll the parent. Cleanup runs under
	// context.WithoutCancel so an expired/cancelled Attempt context
	// cannot strand the tree (CleanupWorkspaceContents applies its
	// own timeout).
	//
	// Cleanup-error semantics: a cleanup/RemoveAll failure is always
	// recorded as KindAgenticCleanupFailed evidence. It is joined
	// into the returned error when the Attempt already failed or no
	// candidate was collected. When a candidate was collected
	// successfully it is evidence-only, so the collected candidate
	// stays valid — the bundle was already copied out and verified by
	// CollectBundleCandidate, and a stranded workspace must not
	// retroactively invalidate it. The one exception: if recording
	// the cleanup failure as evidence itself fails, that failure is
	// joined (and the candidate dropped) even on the success path,
	// because an unrecorded cleanup failure must never pass silently.
	runCleanup := func() {
		if cleanupDone {
			return
		}
		cleanupDone = true
		var cleanupErr error
		if handedOff {
			cleanupErr = prov.CleanupWorkspaceContents(context.WithoutCancel(runCtx), teb.WorkspaceOwnershipRequest{
				AttemptID: p.attempt.ID,
				Image:     i.agentic.Image,
				Workspace: destination,
				ExportDir: exportDir,
			})
		}
		if removeErr := os.RemoveAll(parent); removeErr != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove attempt parent: %w", removeErr))
		}
		if cleanupErr == nil {
			return
		}
		evidenceErr := i.recordAgenticEvidence(context.WithoutCancel(runCtx), KindAgenticCleanupFailed, p.attempt.ID, map[string]any{
			"schema":              KindAgenticCleanupFailed,
			"attempt_id":          p.attempt.ID,
			"error":               cleanupErr.Error(),
			"candidate_collected": candidateCollected,
			"created_at":          time.Now().UTC(),
		})
		switch {
		case evidenceErr != nil:
			boxRepo, collected = "", repoworkspace.CollectBundleResult{}
			err = errors.Join(err, cleanupErr, fmt.Errorf("record cleanup failure evidence: %w", evidenceErr))
		case err != nil || !candidateCollected:
			err = errors.Join(err, cleanupErr)
		default:
			// Evidence-only: candidate stays valid (see above).
		}
	}
	defer runCleanup()

	var resumedFrom *AgenticCheckpointRecord
	var resumeCommit string
	if p.enableCheckpoints {
		if cpRec, cpBundle, hasCP, cpErr := i.latestCheckpoint(runCtx, p.c.ID, p.task.ID, p.cfg.Commit, p.sourceState); cpErr != nil {
			return "", repoworkspace.CollectBundleResult{}, cpErr
		} else if hasCP {
			_, resumeSHA, err := repoworkspace.PrepareAgentCheckoutFromCheckpoint(runCtx, p.cfg, destination, cpBundle, cpRec.CommitMessages)
			if err != nil {
				return "", repoworkspace.CollectBundleResult{}, err
			}
			resumedFrom = cpRec
			resumeCommit = resumeSHA
		}
	}
	if resumedFrom == nil {
		if _, err := repoworkspace.PrepareAgentCheckout(runCtx, p.cfg, destination); err != nil {
			return "", repoworkspace.CollectBundleResult{}, err
		}
	}
	// F12 modes, set explicitly so the host umask cannot widen them:
	// workspace 0700 (only its owner — the sandbox UID after the
	// handoff — may traverse it), export dir 0711 (the Box must still
	// reach candidate.bundle inside after the handoff chowns it).
	if err := os.Chmod(destination, 0o700); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	if err := os.Chmod(exportDir, 0o711); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}

	entrypoint := strings.TrimSpace(i.agentic.Entrypoint)
	if entrypoint == "" {
		entrypoint = "/usr/local/bin/s42-entrypoint"
	}
	// One lease check for the audit, the agent container, checkpoint
	// exports and the final export: a freeze kills whichever helper
	// container is running, not just the agent container (F14).
	checkAlive := func(wCtx context.Context) error {
		return i.exec.RenewLease(wCtx, p.attempt.ID, p.lease)
	}
	if _, err := prov.AuditImage(runCtx, teb.ImageAuditRequest{
		AttemptID:          p.attempt.ID,
		Image:              i.agentic.Image,
		ExpectedEntrypoint: entrypoint,
		CheckAlive:         checkAlive,
	}); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}

	// F12 ownership handoff: the audited image's chown container hands
	// workspace+out to the sandbox UID. Failure ends the Attempt with
	// no fallback; the tree is still Box-owned at that point, so it is
	// removed explicitly here (runCleanup's pre-handoff path) instead
	// of waiting for the deferred call.
	if herr := prov.HandoffWorkspaceOwnership(runCtx, teb.WorkspaceOwnershipRequest{
		AttemptID:  p.attempt.ID,
		Image:      i.agentic.Image,
		Workspace:  destination,
		ExportDir:  exportDir,
		CheckAlive: checkAlive,
	}); herr != nil {
		err = herr
		runCleanup()
		return "", repoworkspace.CollectBundleResult{}, err
	}
	handedOff = true

	// F12 daemon mode is evidence only, never a gate (Opus decision):
	// record what the daemon reports (rootless/rootful/unknown) and
	// proceed identically either way — including when recording the
	// evidence itself fails, which must not end the Attempt either.
	i.recordDaemonModeEvidence(runCtx, p.attempt.ID, prov.DaemonModeEvidence(runCtx))

	proxyRunDir, err := os.MkdirTemp("", "s42-agent-proxy-")
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	defer os.RemoveAll(proxyRunDir)
	proxyDir := filepath.Join(proxyRunDir, "proxy")
	if err := os.MkdirAll(proxyDir, 0o711); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}

	routes := i.agentic.ProviderRoutes
	// F21: the registry lockfile allowlist is derived from this
	// Attempt's pinned BaseSHA (the accepted plan's base commit).
	// Copy the config so concurrent Attempts never share the field.
	registryCfg := i.agentic.Registry
	if registryCfg != nil {
		copied := *registryCfg
		copied.BaseSHA = p.cfg.Commit
		registryCfg = &copied
	}
	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   p.attempt.ID,
		SocketPath:  filepath.Join(proxyDir, "proxy.sock"),
		CostControl: i.agentic.CostControl,
		UsageSink:   i.agentic.UsageSink,
		Fetch:       i.agentic.Fetch,
		Registry:    registryCfg,
		Routes:      routes,
	})
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	if err := proxy.Start(runCtx); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	defer proxy.Close()
	_ = os.Chmod(filepath.Join(proxyDir, "proxy.sock"), 0o666)

	// F01: the write-mode gate uses real evidence. Before any write-mode
	// argument is resolved, run the pre-start inspect and the in-container
	// negative egress probe (a public IP and the host must be
	// unreachable, the mediated proxy path must answer). When either
	// fails, the Attempt fails closed here — ResolveWriteArgs is never
	// reached and no agent container starts.
	probeRes, probeErr := prov.ProbeEgress(runCtx, teb.EgressProbeRequest{
		AttemptID:  p.attempt.ID,
		Image:      i.agentic.Image,
		Workspace:  destination,
		ProxyDir:   proxyDir,
		Entrypoint: entrypoint,
		Limits:     i.agentic.Limits,
	}, proxy)
	if probeErr != nil {
		return "", repoworkspace.CollectBundleResult{}, probeErr
	}
	egress := probeRes.Assessment()
	if !probeRes.InspectVerified || !egress.Verified() {
		return "", repoworkspace.CollectBundleResult{}, fmt.Errorf("agentic implementation refused: sandbox egress assessment not verified (pre-start inspect or negative egress probe failed; evidence: %s)", strings.Join(probeRes.Evidence, ","))
	}

	cmdArgv, err := i.agentic.ResolveWriteArgs(i.agentic.Model, probeRes.InspectVerified, egress.Verified())
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}

	envVars := map[string]string{
		"ANTHROPIC_AUTH_TOKEN":                     teb.PlaceholderCredential,
		"ANTHROPIC_BASE_URL":                       "http://127.0.0.1/provider/anthropic",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_TELEMETRY":                        "1",
		"DISABLE_AUTOUPDATER":                      "1",
		"DISABLE_ERROR_REPORTING":                  "1",
	}
	// F21 (C4.md:23): point Go and npm at the registry proxy, but
	// only when live registry access is actually enabled for this
	// Project (private / mode "none" stay cache-only and get no
	// registry endpoint to exfiltrate through).
	if registryCfg.Enabled() {
		envVars["GOPROXY"] = "http://127.0.0.1/registry/go"
		envVars["npm_config_registry"] = "http://127.0.0.1/registry/npm"
		// Keep normal client chatter off the proxy: audit,
		// funding and update-notifier calls and toolchain
		// downloads are not package fetches (Opus F21 B1).
		envVars["npm_config_audit"] = "false"
		envVars["npm_config_fund"] = "false"
		envVars["npm_config_update_notifier"] = "false"
		envVars["GOTOOLCHAIN"] = "local"
	}
	for k, v := range p.extraEnv {
		envVars[k] = v
	}
	if resumedFrom != nil {
		envVars["SUMMA42_CHECKPOINT_COMMIT"] = resumedFrom.CheckpointSHA
		if msgRaw, mErr := json.Marshal(resumedFrom.CommitMessages); mErr == nil {
			envVars["SUMMA42_CHECKPOINT_MESSAGES"] = string(msgRaw)
		}
	}

	cpState := &checkpointCaptureState{}
	if resumedFrom != nil {
		cpState.lastTipSHA = resumedFrom.TipSHA
	}
	watchCfg := teb.WatchConfig{
		Registry:     i.agentic.WatchRegistry,
		PollInterval: i.agentic.WatchInterval,
		CheckAlive:   checkAlive,
	}
	if p.enableCheckpoints {
		cpInterval := i.agentic.CheckpointInterval
		if cpInterval <= 0 {
			cpInterval = 2 * time.Minute
		}
		watchCfg.CheckpointInterval = cpInterval
		watchCfg.OnCheckpoint = func(cpCtx context.Context) error {
			return i.capturePeriodicCheckpoint(cpCtx, prov, p.c, p.attempt, p.cfg, p.sourceRepo, destination, exportDir, p.root, p.sourceState, p.allowedPaths, p.allowedPrefixes, p.greenfield, cpState, checkAlive)
		}
	}

	// F10: the agent receives the accepted plan. When the caller passes
	// the plan document (agenticPlanDocument), write it to a
	// Box-owned file the agent UID (65532) can read (0444, with an
	// explicit chmod so the host umask cannot narrow it), mount it
	// read-only at /task/plan.md, and tell the harness to implement it.
	// The file lives in its own temp dir, removed on return.
	var planFile string
	if len(p.planText) > 0 {
		planDir, err := os.MkdirTemp("", "s42-plan-")
		if err != nil {
			return "", repoworkspace.CollectBundleResult{}, err
		}
		defer os.RemoveAll(planDir)
		planFile = filepath.Join(planDir, "plan.md")
		if err := os.WriteFile(planFile, p.planText, 0o444); err != nil {
			return "", repoworkspace.CollectBundleResult{}, err
		}
		if err := os.Chmod(planFile, 0o444); err != nil {
			return "", repoworkspace.CollectBundleResult{}, err
		}
		cmdArgv = append(cmdArgv, "Implement the plan in "+teb.PlanMountPath)
		envVars["SUMMA42_PLAN_PATH"] = teb.PlanMountPath
	}

	execRes, execErr := prov.WatchAndRun(runCtx, teb.ExecutionRequest{
		AttemptID:     p.attempt.ID,
		ContainerName: "s42-attempt-" + string(p.attempt.ID),
		Role:          "agent",
		Image:         i.agentic.Image,
		Workspace:     destination,
		ProxyDir:      proxyDir,
		PlanFile:      planFile,
		Entrypoint:    entrypoint,
		Command:       cmdArgv,
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        i.agentic.Limits,
		Environment:   envVars,
		WallTime:      p.wallTime,
	}, watchCfg)
	if execRes.KilledByWatch {
		return "", repoworkspace.CollectBundleResult{}, execErr
	}
	if execErr != nil {
		return "", repoworkspace.CollectBundleResult{}, execErr
	}
	if !execRes.InspectVerified {
		return "", repoworkspace.CollectBundleResult{}, teb.ErrEnforcementMismatch
	}

	// Final export reuses the attempt's pre-created export dir (the
	// same one checkpoint captures used and the ownership handoff
	// chowned); the export script replaces candidate.bundle itself.
	expRes, err := prov.ExportWorkspaceBundle(runCtx, teb.BundleExportRequest{
		AttemptID:  p.attempt.ID,
		Sequence:   int(cpState.seq.Add(1)),
		Image:      i.agentic.Image,
		Workspace:  destination,
		ExportDir:  exportDir,
		BaseSHA:    p.cfg.Commit,
		CheckAlive: checkAlive,
	})
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	if !expRes.Created {
		return "", repoworkspace.CollectBundleResult{}, errors.New("agentic run produced no workspace commits")
	}

	boxRepo = filepath.Join(p.root, "box-"+string(p.attempt.ID))
	collected, err = repoworkspace.CollectBundleCandidate(runCtx, repoworkspace.CollectBundleOptions{
		SourceRepo:           p.sourceRepo,
		BaseSHA:              p.cfg.Commit,
		ExportDir:            exportDir,
		WorkRepoDir:          boxRepo,
		AllowedPaths:         p.allowedPaths,
		AllowedPrefixes:      p.allowedPrefixes,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
		Greenfield:           p.greenfield,
	})
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	// F23: a resumed Attempt must add a commit. Refuse before the
	// candidate can be validated, recorded or published as this
	// Attempt's result when its tip is still the resume commit.
	if err := validateResumedAttemptResult(p.attempt.ID, resumedFrom, resumeCommit, collected.TipSHA); err != nil {
		return "", repoworkspace.CollectBundleResult{}, err
	}
	// From here the deferred cleanup failure is evidence-only (see
	// runCleanup): the verified candidate stays valid.
	candidateCollected = true
	return boxRepo, collected, nil
}
