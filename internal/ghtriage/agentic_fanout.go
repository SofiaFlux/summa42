package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const KindAgenticChildCandidate = "implementation.child_candidate.v1"

func (i *Implementer) runFanOutAttempt(
	runCtx context.Context,
	parentCtx context.Context,
	prov *teb.DockerProvider,
	c workflowcase.Case,
	parentTask domain.Task,
	parentAttempt domain.Attempt,
	lease time.Duration,
	input ImplementationInput,
	sourceRepo, root string,
	expected ImplementationRecord,
	cfg repoworkspace.Config,
	sourceState string,
	fail func(error) (ImplementationResult, error),
) (ImplementationResult, error) {
	subTasks := input.Plan.SubTasks
	// F02: a child may write only inside the unified owner scope
	// (plan ∩ manifest, minus pipeline paths). Without this, a
	// non-greenfield child could commit under its own model-written
	// prefix, the fresh run would pass, and replay/resumeStaged would
	// later reject the same record as exceeding owner scope. Refuse
	// before any child task exists, with a plain scope error.
	for idx, st := range subTasks {
		if !i.subTaskInOwnerScope(input.Plan, st) {
			return fail(fmt.Errorf("sub_task %d scope exceeds owner scope", idx))
		}
	}
	// F54: children receive the accepted plan the same way the parent
	// does (F10). Serialize once, before any child task exists; a
	// serialization failure fails the attempt — no silent child run
	// without a plan.
	planBytes, err := input.Plan.Canonical()
	if err != nil {
		return fail(fmt.Errorf("agentic fan-out refused: accepted plan cannot be serialized: %w", err))
	}
	childTasks := make([]domain.Task, len(subTasks))
	childIDs := make([]domain.ID, len(subTasks))

	for idx, st := range subTasks {
		stPayload, _ := json.Marshal(st)
		ct, err := i.exec.CreateChildTask(runCtx, parentTask.ID, execution.TaskRequest{
			TaskClass:           ImplementationWorkKind,
			Objective:           st.Objective,
			PayloadJSON:         stPayload,
			AcceptanceCriteria:  []string{st.DoneWhen},
			RequiredEnforcement: domain.EnforcementEnforced,
			ResourceEnvelopeID:  parentTask.ResourceEnvelopeID,
		})
		if err != nil {
			return fail(fmt.Errorf("create child task %d: %w", idx, err))
		}
		childTasks[idx] = ct
		childIDs[idx] = ct.ID
	}

	maxParallel := i.agentic.MaxParallelSandboxes
	if maxParallel <= 0 {
		maxParallel = 2
	}
	sem := make(chan struct{}, maxParallel)

	fanCtx, cancelChildren := context.WithCancel(runCtx)
	defer cancelChildren()

	childrenOut := make([]repoworkspace.ChildCandidate, len(subTasks))
	childEvidence := make([]domain.ID, len(subTasks))
	childDiffBytes := make([]int, len(subTasks))
	var firstErr error
	var errMu sync.Mutex
	setErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
		cancelChildren()
	}

	// Renew parent lease periodically while children execute concurrently so parent Attempt stays alive.
	// F25: a renewal failure (parent revoked/contained) cancels the
	// children and fails the fan-out; ignoring it let children run on
	// under a dead parent and the parent merge and finalize anyway.
	stopParentLease := make(chan struct{})
	var leaseWG sync.WaitGroup
	leaseWG.Add(1)
	go func() {
		defer leaseWG.Done()
		// Cap the interval: with a production lease of minutes, lease/4
		// would detect a revoked parent minutes late (spec §4.1.3: 5s).
		ticker := time.NewTicker(min(max(lease/4, time.Second), 5*time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-stopParentLease:
				return
			case <-fanCtx.Done():
				return
			case <-ticker.C:
				if err := i.exec.RenewLease(fanCtx, parentAttempt.ID, lease); err != nil {
					setErr(fmt.Errorf("parent lease renewal failed: %w", err))
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for idx, st := range subTasks {
		wg.Add(1)
		go func(idx int, st PlanSubTask, childTask domain.Task) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-fanCtx.Done():
				setErr(fanCtx.Err())
				return
			}

			childAttempt, err := i.exec.StartAttempt(fanCtx, childTask.ID, "github-issue-agentic-child", lease)
			if err != nil {
				setErr(fmt.Errorf("start child %d attempt: %w", idx, err))
				return
			}

			// F02: the child sandbox writes exactly the sub-task scope
			// intersected with the unified owner scope — no manifest
			// inheritance, no greenfield carry-over. A sub-task without
			// its own scope inherits the whole owner scope.
			childScope := OwnerScope(input.Plan, i.agentic).ChildScope(st)
			allowedPaths := childScope.Paths
			allowedPrefixes := []string(nil)
			greenfield := false

			childWorkRepo, childCollected, execErr := i.executeSandboxBundleAttempt(fanCtx, sandboxBundleParams{
				c:               c,
				task:            childTask,
				attempt:         childAttempt,
				lease:           lease,
				cfg:             cfg,
				sourceRepo:      sourceRepo,
				root:            root,
				sourceState:     sourceState,
				allowedPaths:    allowedPaths,
				allowedPrefixes: allowedPrefixes,
				greenfield:      greenfield,
				extraEnv: map[string]string{
					"SUMMA42_SUBTASK_INDEX":     strconv.Itoa(idx),
					"SUMMA42_SUBTASK_OBJECTIVE": st.Objective,
				},
				enableCheckpoints: true, // F25: periodic checkpoints per child (spec §4.1.2)
				wallTime:          i.agenticWallTime(),
				planText:          planBytes,
			}, prov)
			if execErr != nil {
				cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
				_ = i.exec.FailAttempt(cleanCtx, childAttempt.ID, domain.FailureExecution, "child-sandbox-failed", nil)
				cleanCancel()
				setErr(execErr)
				return
			}

			rawEv, _ := json.Marshal(map[string]any{
				"task_id":    childTask.ID,
				"attempt_id": childAttempt.ID,
				"index":      idx,
				"candidate":  childCollected.Candidate,
			})
			evObj, evErr := i.evidence.Put(fanCtx, bytes.NewReader(rawEv), evidence.Metadata{
				Kind:      KindAgenticChildCandidate,
				Subject:   string(childAttempt.ID),
				MediaType: "application/json",
			})
			if evErr != nil {
				setErr(evErr)
				return
			}
			if _, cErr := i.verify.CompleteAttempt(fanCtx, childAttempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{evObj.ID}}); cErr != nil {
				setErr(cErr)
				return
			}
			// F25: completed-but-unaccepted. The child is accepted only
			// after the parent's combined validation passes, with that
			// evidence; a constant verdict here was a fabricated result.
			childEvidence[idx] = evObj.ID

			childrenOut[idx] = repoworkspace.ChildCandidate{
				WorkRepoDir: childWorkRepo,
				Candidate:   childCollected.Candidate,
			}
			childDiffBytes[idx] = childCollected.TotalDiffBytes
		}(idx, st, childTasks[idx])
	}

	wg.Wait()
	close(stopParentLease)
	leaseWG.Wait()

	if firstErr != nil {
		return fail(firstErr)
	}

	mergedBoxRepo := filepath.Join(root, "box-merged-"+string(parentAttempt.ID))
	mergedCand, mergedPaths, err := repoworkspace.MergeChildCandidates(runCtx, repoworkspace.MergeChildOptions{
		SourceRepo:         sourceRepo,
		BaseSHA:            cfg.Commit,
		DestRepoDir:        mergedBoxRepo,
		ExtraPipelinePaths: i.agentic.PipelinePaths,
		Children:           childrenOut,
	})
	if err != nil {
		return fail(err)
	}

	// Child changed paths are disjoint (the merge refuses overlaps), so the
	// merged diff byte total is the sum of the children's: the same measure
	// CollectBundleCandidate computes on resume, so the size caps judge a
	// fresh fan-out and its resume identically (F24b review minor).
	mergedDiffBytes := 0
	for _, n := range childDiffBytes {
		mergedDiffBytes += n
	}
	mergedResult := repoworkspace.CollectBundleResult{
		Candidate:      mergedCand,
		TipSHA:         mergedCand.CandidateSHA,
		ChangedPaths:   mergedPaths,
		TotalDiffBytes: mergedDiffBytes,
		Oversized:      len(mergedPaths) > repoworkspace.MaxExportPaths || mergedDiffBytes > repoworkspace.MaxContextBytes,
	}
	res, err := i.finalizeAgenticCandidate(runCtx, c, parentTask, parentAttempt, input, sourceRepo, mergedBoxRepo, sourceState, cfg.Commit, expected, mergedResult, childIDs, childEvidence, dependencyHold{planEvidenceID: expected.PlanEvidenceID, childTaskIDs: childIDs, childEvidenceIDs: childEvidence}, fail)
	if err != nil || res.Held || res.Record == nil || !res.Record.AllPassed || res.EvidenceID == "" {
		// Combined validation did not pass (or the candidate is held):
		// children stay completed-but-unaccepted.
		return res, err
	}
	if aErr := i.acceptFanOutChildren(runCtx, childIDs, childEvidence, res.EvidenceID); aErr != nil {
		// The parent attempt is already completed by finalize; report
		// the acceptance failure instead of failing the attempt.
		return res, aErr
	}
	return res, nil
}

// acceptFanOutChildren accepts completed-but-unaccepted fan-out children
// after the parent candidate's validation passed, citing each child's own
// candidate evidence and the parent implementation record. Shared by the
// fan-out path and the dependency-hold resume (F24b).
func (i *Implementer) acceptFanOutChildren(ctx context.Context, childIDs, childEvidence []domain.ID, implementationEvidenceID domain.ID) error {
	if len(childIDs) != len(childEvidence) {
		return fmt.Errorf("accept children: %d child tasks but %d child evidence records", len(childIDs), len(childEvidence))
	}
	for idx, childID := range childIDs {
		if _, err := i.verify.AcceptTask(ctx, childID, verification.AcceptanceRequest{
			VerifierID:   domain.ID("box-child-verifier"),
			VerifierType: "BOX_CHILD",
			CriteriaMet:  true,
			EvidenceIDs:  []domain.ID{childEvidence[idx], implementationEvidenceID},
		}); err != nil {
			return fmt.Errorf("accept child %d after parent validation: %w", idx, err)
		}
	}
	return nil
}

// subTaskInOwnerScope reports whether every path a sub_task may write is
// also in the unified owner scope (F02) that pathInOwnerScope later checks
// the merged record against. A sub-task without its own scope inherits the
// owner scope: its paths were already checked above, and an empty scope
// refuses everything at the runAgenticAttempt gate.
func (i *Implementer) subTaskInOwnerScope(plan Plan, st PlanSubTask) bool {
	var manifest *AgenticConfig
	if i != nil {
		manifest = i.agentic
	}
	scope := OwnerScope(plan, manifest)
	for _, p := range st.AllowedPaths {
		if !scope.Contains(p) {
			return false
		}
	}
	for _, pref := range st.AllowedPrefixes {
		if !scope.PrefixInside(pref) {
			return false
		}
	}
	return true
}
