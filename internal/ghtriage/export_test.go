//go:build oci

package ghtriage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// OCISandboxAttemptParams carries everything the F12 real-daemon tests
// (agentic_oci_test.go, package ghtriage_test) need to drive one sandbox
// bundle Attempt directly.
type OCISandboxAttemptParams struct {
	// CaseID is the ready implementation case whose current work the
	// Attempt is materialized for.
	CaseID domain.ID
	// EnvelopeID is the resource envelope the materialized Task draws on.
	EnvelopeID domain.ID
	// PlanText is the accepted-plan text mounted at /task/plan.md.
	PlanText []byte
	// Cfg pins the source repository and BaseSHA for the checkout/bundle.
	Cfg repoworkspace.Config
	// SourceRepo and Root mirror Prepare's source repository and the
	// workspace root the attempt/box directories are created under.
	SourceRepo string
	Root       string
	// SourceState is repoworkspace.SourceState(SourceRepo) before the run.
	SourceState string
	// AllowedPaths is the owner scope CollectBundleCandidate enforces.
	AllowedPaths []string
	// Lease bounds the Attempt lease; zero keeps ten minutes.
	Lease time.Duration
	// WallTime bounds the whole sandbox run; zero keeps the agentic
	// wall-time default.
	WallTime time.Duration
}

// ExecuteSandboxBundleAttemptForOCITest is the test-only entry point for
// the F12 real-daemon OCI tests. It exists because the production entry
// (tryPrepareAgentic) refuses NoCredential provider routes
// (checkAgenticProviderRoutes, F11), while the F12 tests must run the
// real pinned claude harness against a scripted, credential-less
// loopback upstream. This file is _test.go behind the oci build tag, so
// neither it nor the NoCredential route it enables is reachable from
// cmd/ or from a non-oci build.
//
// Everything downstream of the route check is the production path:
// image audit, UDS proxy, pre-start inspect + negative egress probe,
// ResolveWriteArgs gate, agent container, offline bundle export and
// CollectBundleCandidate. Checkpoints are disabled so the bundle is
// exactly the agent's own commits on BaseSHA.
func (i *Implementer) ExecuteSandboxBundleAttemptForOCITest(ctx context.Context, p OCISandboxAttemptParams) (string, repoworkspace.CollectBundleResult, domain.ID, error) {
	if i.agentic == nil {
		return "", repoworkspace.CollectBundleResult{}, "", errors.New("oci test: WithAgentic config required")
	}
	if len(p.PlanText) == 0 {
		return "", repoworkspace.CollectBundleResult{}, "", errors.New("oci test: plan text required")
	}
	c, err := i.cases.Get(ctx, p.CaseID)
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, "", err
	}
	payload, _ := json.Marshal(map[string]string{"oci_test": "F12"})
	task, err := i.cases.MaterializeTask(ctx, i.exec, c.ID, c.CurrentWorkID, execution.TaskRequest{
		Objective:           "F12 real-daemon OCI sandbox test",
		PayloadJSON:         payload,
		AcceptanceCriteria:  []string{"Real-daemon sandbox bundle collected and verified"},
		RequiredEnforcement: domain.EnforcementEnforced,
		ResourceEnvelopeID:  p.EnvelopeID,
	})
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, "", fmt.Errorf("oci test: materialize task: %w", err)
	}
	lease := p.Lease
	if lease <= 0 {
		lease = 10 * time.Minute
	}
	attempt, err := i.exec.StartAttempt(ctx, task.ID, "github-issue-agentic-implementer", lease)
	if err != nil {
		return "", repoworkspace.CollectBundleResult{}, "", fmt.Errorf("oci test: start attempt: %w", err)
	}
	wallTime := p.WallTime
	if wallTime <= 0 {
		wallTime = i.agenticWallTime()
	}
	runCtx, cancel := context.WithTimeout(ctx, wallTime)
	defer cancel()
	binary := i.agentic.DockerBinary
	if binary == "" {
		binary = "docker"
	}
	boxRepo, collected, err := i.executeSandboxBundleAttempt(runCtx, sandboxBundleParams{
		c:                 c,
		task:              task,
		attempt:           attempt,
		lease:             lease,
		cfg:               p.Cfg,
		sourceRepo:        p.SourceRepo,
		root:              p.Root,
		sourceState:       p.SourceState,
		allowedPaths:      p.AllowedPaths,
		enableCheckpoints: false,
		wallTime:          wallTime,
		planText:          p.PlanText,
	}, teb.NewDockerProvider(binary))
	return boxRepo, collected, attempt.ID, err
}
