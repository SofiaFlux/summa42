package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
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
	// F49/F00(b): a child may write only inside the owner scope. Without
	// this, a non-greenfield child could commit under its own model-written
	// prefix, the fresh run would pass, and replay/resumeStaged would later
	// reject the same record as exceeding owner scope. Refuse before any
	// child task exists. F02 replaces this with a real scope intersection.
	for idx, st := range subTasks {
		if !i.subTaskInOwnerScope(input.Plan, st) {
			return fail(fmt.Errorf("sub_task %d scope exceeds owner scope: %w", idx, ErrSubTasksRefused))
		}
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

	// Renew parent lease periodically while children execute concurrently so parent Attempt stays alive.
	stopParentLease := make(chan struct{})
	var leaseWG sync.WaitGroup
	leaseWG.Add(1)
	go func() {
		defer leaseWG.Done()
		ticker := time.NewTicker(max(lease/4, time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-stopParentLease:
				return
			case <-fanCtx.Done():
				return
			case <-ticker.C:
				_ = i.exec.RenewLease(fanCtx, parentAttempt.ID, lease)
			}
		}
	}()

	childrenOut := make([]repoworkspace.ChildCandidate, len(subTasks))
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

			allowedPaths := st.AllowedPaths
			allowedPrefixes := st.AllowedPrefixes
			greenfield := i.agentic.Greenfield
			if len(allowedPaths) == 0 && len(allowedPrefixes) == 0 && !greenfield {
				allowedPaths = i.agentic.AllowedPaths
				allowedPrefixes = i.agentic.AllowedPrefixes
			}
			// If subtask specifies its own prefix/path narrowing inside a greenfield parent, enforce it!
			if len(allowedPaths) > 0 || len(allowedPrefixes) > 0 {
				greenfield = false
			}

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
				enableCheckpoints: false,
				wallTime:          i.agenticWallTime(),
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
			if _, aErr := i.verify.AcceptTask(fanCtx, childTask.ID, verification.AcceptanceRequest{
				VerifierID:   domain.ID("box-child-verifier"),
				VerifierType: "BOX_CHILD",
				CriteriaMet:  true,
				EvidenceIDs:  []domain.ID{evObj.ID},
			}); aErr != nil {
				setErr(aErr)
				return
			}

			childrenOut[idx] = repoworkspace.ChildCandidate{
				WorkRepoDir: childWorkRepo,
				Candidate:   childCollected.Candidate,
			}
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

	// Calculate merged byte sum cleanly across changed blobs? Sum children diff bytes or inspect merged tree.
	mergedResult := repoworkspace.CollectBundleResult{
		Candidate:    mergedCand,
		TipSHA:       mergedCand.CandidateSHA,
		ChangedPaths: mergedPaths,
		Oversized:    len(mergedPaths) > 64,
	}
	return i.finalizeAgenticCandidate(runCtx, c, parentTask, parentAttempt, input, sourceRepo, mergedBoxRepo, sourceState, cfg.Commit, expected, mergedResult, childIDs, fail)
}

// subTaskInOwnerScope reports whether every path a sub_task may write is
// also in the owner scope that pathInOwnerScope later checks the merged
// record against. A sub_task without its own scope inherits the owner scope.
func (i *Implementer) subTaskInOwnerScope(plan Plan, st PlanSubTask) bool {
	for _, p := range st.AllowedPaths {
		if !i.pathInOwnerScope(plan, p) {
			return false
		}
	}
	if len(st.AllowedPrefixes) == 0 {
		// No prefixes of its own: the sub_task inherits the owner scope
		// (its paths were already checked above).
		return true
	}
	if i == nil || i.agentic == nil {
		// Without an owner scope to check against, a sub_task carrying
		// prefixes cannot be shown inside it. Approving it here would
		// reopen the guard/replay gap this check exists to close:
		// pathInOwnerScope returns false for the same input.
		return false
	}
	if i.agentic.Greenfield {
		// Greenfield owner scope is every non-protected path; the merged
		// record is still checked path by path in validateImplementationRecord.
		return true
	}
	for _, pref := range st.AllowedPrefixes {
		clean := strings.TrimSuffix(strings.TrimSpace(pref), "/")
		inside := false
		for _, owner := range i.agentic.AllowedPrefixes {
			o := strings.TrimSuffix(strings.TrimSpace(owner), "/")
			if o != "" && clean != "" && (clean == o || strings.HasPrefix(clean, o+"/")) {
				inside = true
				break
			}
		}
		if !inside {
			return false
		}
	}
	return true
}
