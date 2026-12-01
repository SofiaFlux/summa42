package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	wallTime := i.agentic.WallTime
	if wallTime <= 0 {
		wallTime = 2 * time.Hour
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

	destination := filepath.Join(root, string(attempt.ID))
	var resumedFrom *AgenticCheckpointRecord
	if cpRec, cpBundle, hasCP, cpErr := i.latestCheckpoint(runCtx, c.ID, task.ID, cfg.Commit, sourceState); cpErr != nil {
		return fail(cpErr)
	} else if hasCP {
		if _, _, err := repoworkspace.PrepareAgentCheckoutFromCheckpoint(runCtx, cfg, destination, cpBundle, cpRec.CommitMessages); err != nil {
			return fail(err)
		}
		resumedFrom = cpRec
	} else {
		if _, err := repoworkspace.PrepareAgentCheckout(runCtx, cfg, destination); err != nil {
			return fail(err)
		}
	}

	entrypoint := strings.TrimSpace(i.agentic.Entrypoint)
	if entrypoint == "" {
		entrypoint = "/usr/local/bin/s42-entrypoint"
	}
	if _, err := prov.AuditImage(runCtx, i.agentic.Image, destination, entrypoint); err != nil {
		return fail(err)
	}

	proxyRunDir, err := os.MkdirTemp("", "s42-agent-proxy-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(proxyRunDir)
	proxyDir := filepath.Join(proxyRunDir, "proxy")
	if err := os.MkdirAll(proxyDir, 0o711); err != nil {
		return fail(err)
	}

	routes := i.agentic.ProviderRoutes
	if len(routes) == 0 {
		upstream, _ := url.Parse("https://api.anthropic.com")
		routes = []teb.ProxyRoute{{
			Prefix:       "/provider/anthropic",
			Provider:     "anthropic",
			Upstream:     upstream,
			AllowedPaths: map[string][]string{"/v1/messages": {http.MethodPost}},
		}}
	}
	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   attempt.ID,
		SocketPath:  filepath.Join(proxyDir, "proxy.sock"),
		CostControl: i.agentic.CostControl,
		UsageSink:   i.agentic.UsageSink,
		Fetch:       i.agentic.Fetch,
		Registry:    i.agentic.Registry,
		Routes:      routes,
	})
	if err != nil {
		return fail(err)
	}
	if err := proxy.Start(runCtx); err != nil {
		return fail(err)
	}
	defer proxy.Close()
	_ = os.Chmod(filepath.Join(proxyDir, "proxy.sock"), 0o666)

	cmdArgv, err := i.agentic.ResolveWriteArgs(i.agentic.Model, true, true)
	if err != nil {
		return fail(err)
	}

	envVars := map[string]string{
		"ANTHROPIC_AUTH_TOKEN":                     teb.PlaceholderCredential,
		"ANTHROPIC_BASE_URL":                       "http://127.0.0.1/provider/anthropic",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_TELEMETRY":                        "1",
		"DISABLE_AUTOUPDATER":                      "1",
		"DISABLE_ERROR_REPORTING":                  "1",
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
	cpInterval := i.agentic.CheckpointInterval
	if cpInterval <= 0 {
		cpInterval = 2 * time.Minute
	}

	execRes, execErr := prov.WatchAndRun(runCtx, teb.ExecutionRequest{
		AttemptID:     attempt.ID,
		ContainerName: "s42-attempt-" + string(attempt.ID),
		Role:          "agent",
		Image:         i.agentic.Image,
		Workspace:     destination,
		ProxyDir:      proxyDir,
		Entrypoint:    entrypoint,
		Command:       cmdArgv,
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        i.agentic.Limits,
		Environment:   envVars,
	}, teb.WatchConfig{
		Registry:           i.agentic.WatchRegistry,
		PollInterval:       i.agentic.WatchInterval,
		CheckpointInterval: cpInterval,
		CheckAlive: func(wCtx context.Context) error {
			return i.exec.RenewLease(wCtx, attempt.ID, lease)
		},
		OnCheckpoint: func(cpCtx context.Context) error {
			return i.capturePeriodicCheckpoint(cpCtx, prov, c, attempt, cfg, sourceRepo, destination, root, sourceState, cpState)
		},
	})
	if execRes.KilledByWatch {
		return fail(execErr)
	}
	if execErr != nil {
		return fail(execErr)
	}
	if !execRes.InspectVerified {
		return fail(teb.ErrEnforcementMismatch)
	}

	exportDir, err := os.MkdirTemp("", "s42-export-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(exportDir)
	expRes, err := prov.ExportWorkspaceBundle(runCtx, teb.BundleExportRequest{
		AttemptID: attempt.ID,
		Sequence:  int(cpState.seq.Add(1)),
		Image:     i.agentic.Image,
		Workspace: destination,
		ExportDir: exportDir,
		BaseSHA:   cfg.Commit,
	})
	if err != nil {
		return fail(err)
	}
	if !expRes.Created {
		return fail(errors.New("agentic run produced no workspace commits"))
	}

	boxRepo := filepath.Join(root, "box-"+string(attempt.ID))
	collected, err := repoworkspace.CollectBundleCandidate(runCtx, repoworkspace.CollectBundleOptions{
		SourceRepo:           sourceRepo,
		BaseSHA:              cfg.Commit,
		ExportDir:            exportDir,
		WorkRepoDir:          boxRepo,
		AllowedPaths:         i.agentic.AllowedPaths,
		AllowedPrefixes:      i.agentic.AllowedPrefixes,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
		Greenfield:           i.agentic.Greenfield,
	})
	if err != nil {
		return fail(err)
	}
	if collected.Oversized {
		pubMode := strings.TrimSpace(i.agentic.PublishMode)
		allowLarge := pubMode == "git_push" || pubMode == "auto" || i.agentic.MaxChangedPaths > 64 || i.agentic.MaxDiffBytes > repoworkspace.MaxContextBytes
		if !allowLarge {
			return fail(errors.New("candidate exceeds M1A-T3 limits (64 files / 256 KiB); enable git_push publish_mode or raise manifest limits"))
		}
		maxPaths := i.agentic.MaxChangedPaths
		if maxPaths <= 0 {
			maxPaths = 512
		}
		maxBytes := i.agentic.MaxDiffBytes
		if maxBytes <= 0 {
			maxBytes = 16 << 20
		}
		if len(collected.ChangedPaths) > maxPaths || collected.TotalDiffBytes > maxBytes {
			return fail(fmt.Errorf("candidate (%d paths, %d bytes) exceeds project manifest caps (%d paths, %d bytes)", len(collected.ChangedPaths), collected.TotalDiffBytes, maxPaths, maxBytes))
		}
	}
	if depRes, held, depErr := i.enforceDependencyGate(runCtx, c, task, attempt, boxRepo, cfg.Commit, collected); depErr != nil {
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
	return ImplementationResult{EvidenceID: object.ID, Record: &expected}, nil
}
