package ghtriage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

const (
	KindAgenticChildCandidate = "implementation.child_candidate.v1"
	// KindAgenticChildBundle is a finished child's candidate as a git bundle,
	// so a parent retry can rebuild it without the child's directory.
	KindAgenticChildBundle = "implementation.child_bundle.v1"

	fanOutKeyPrefix = "fanout:"
)

// childCandidateRecord is what a finished child leaves for its parent.
type childCandidateRecord struct {
	TaskID           domain.ID               `json:"task_id"`
	AttemptID        domain.ID               `json:"attempt_id"`
	Index            int                     `json:"index"`
	Candidate        repoworkspace.Candidate `json:"candidate"`
	BundleEvidenceID domain.ID               `json:"bundle_evidence_id"`
}

// fanOutChildKey identifies a child across the Attempts of one parent Task. The
// parent belongs to one accepted plan, so a changed plan has new children.
func fanOutChildKey(parentTaskID domain.ID, index int, subTaskJSON []byte) string {
	digest := sha256.Sum256(subTaskJSON)
	return fmt.Sprintf("%s%s:%d:%s", fanOutKeyPrefix, parentTaskID, index, hex.EncodeToString(digest[:8]))
}

// RetireFanOutChildren cancels the waiting children of parents that cannot run
// again. An empty parentTaskID means every parent, an empty projectID every
// Project. It returns how many it cancelled.
func RetireFanOutChildren(ctx context.Context, cases *workflowcase.Service, ex *execution.Service, parentTaskID, projectID domain.ID) (int, error) {
	orphans, err := cases.OrphanedChildTasks(ctx, fanOutKeyPrefix, parentTaskID, projectID)
	if err != nil {
		return 0, err
	}
	retired := 0
	for _, id := range orphans {
		cancelled, err := ex.CancelEligibleTask(ctx, id)
		if err != nil {
			return retired, fmt.Errorf("retire fan-out child %s: %w", id, err)
		}
		if cancelled {
			retired++
		}
	}
	return retired, nil
}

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
	// F61: when this failure was the parent's last, its waiting children go too.
	failParent := fail
	fail = func(cause error) (ImplementationResult, error) {
		res, err := failParent(cause)
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
		defer cancel()
		if _, retireErr := RetireFanOutChildren(cleanCtx, i.cases, i.exec, parentTask.ID, ""); retireErr != nil {
			err = errors.Join(err, retireErr)
		}
		return res, err
	}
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
	// does (F10), and on a repair the same document with the reviewer's
	// reasons (F63). Serialize once, before any child task exists; a
	// serialization failure fails the attempt — no silent child run
	// without a plan.
	planBytes, err := agenticPlanDocument(input)
	if err != nil {
		return fail(fmt.Errorf("agentic fan-out refused: accepted plan cannot be serialized: %w", err))
	}
	childTasks := make([]domain.Task, len(subTasks))
	childIDs := make([]domain.ID, len(subTasks))

	for idx, st := range subTasks {
		stPayload, err := json.Marshal(st)
		if err != nil {
			return fail(fmt.Errorf("encode sub_task %d: %w", idx, err))
		}
		ct, err := i.exec.CreateChildTask(runCtx, parentTask.ID, execution.TaskRequest{
			TaskClass:           ImplementationWorkKind,
			Objective:           st.Objective,
			PayloadJSON:         stPayload,
			AcceptanceCriteria:  []string{st.DoneWhen},
			RequiredEnforcement: domain.EnforcementEnforced,
			ResourceEnvelopeID:  parentTask.ResourceEnvelopeID,
			IdempotencyKey:      fanOutChildKey(parentTask.ID, idx, stPayload),
		})
		if err != nil {
			return fail(fmt.Errorf("create child task %d: %w", idx, err))
		}
		childTasks[idx] = ct
		childIDs[idx] = ct.ID
	}

	// F61: an earlier Attempt of this parent may have left children in any
	// state. Look at all of them before any sandbox starts.
	for idx, ct := range childTasks {
		switch ct.State {
		case domain.TaskEligible, domain.TaskAwaitingVerification:
		case domain.TaskExecuting:
			// Another Attempt holds it, or a crashed one whose lease has not
			// expired yet. That is not a failure of this parent.
			if err := i.exec.RevokeLease(runCtx, parentAttempt.ID); err != nil {
				return fail(fmt.Errorf("wait for child %d: %w", idx, err))
			}
			return ImplementationResult{Busy: true}, nil
		default:
			return fail(&planFailure{class: "validation", err: fmt.Errorf("child %d (%s) is %s and cannot be continued", idx, ct.ID, ct.State)})
		}
	}

	childrenOut := make([]repoworkspace.ChildCandidate, len(subTasks))
	childEvidence := make([]domain.ID, len(subTasks))
	childDiffBytes := make([]int, len(subTasks))
	// F61: a finished child is rebuilt from its stored bundle, never paid again.
	for idx, ct := range childTasks {
		if ct.State != domain.TaskAwaitingVerification {
			continue
		}
		evidenceID, workRepo, collected, err := i.reuseFinishedChild(runCtx, ct, idx, OwnerScope(input.Plan, i.agentic).ChildScope(subTasks[idx]).Paths, parentAttempt.ID, sourceRepo, root, cfg.Commit)
		if err != nil {
			err = fmt.Errorf("reuse finished child %d: %w", idx, err)
			if runCtx.Err() == nil {
				err = &planFailure{class: "validation", err: err}
			}
			return fail(err)
		}
		childEvidence[idx] = evidenceID
		childrenOut[idx] = repoworkspace.ChildCandidate{WorkRepoDir: workRepo, Candidate: collected.Candidate}
		childDiffBytes[idx] = collected.TotalDiffBytes
	}

	maxParallel := i.agentic.MaxParallelSandboxes
	if maxParallel <= 0 {
		maxParallel = 2
	}
	sem := make(chan struct{}, maxParallel)

	fanCtx, cancelChildren := context.WithCancel(runCtx)
	defer cancelChildren()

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

	// endChild ends a child Attempt that did not finish. The parent owns the
	// retry budget: a child stopped from outside goes back unblamed, and its own
	// failures are numbered so that the same-signature rule never blocks it.
	endChild := func(attempt domain.Attempt, cause error) error {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
		defer cancel()
		var err error
		if fanCtx.Err() != nil {
			err = i.exec.RevokeLease(cleanCtx, attempt.ID)
		} else {
			signature := "child:" + failureClass(cause) + ":#"
			var prior int
			if prior, err = i.exec.CountFailures(cleanCtx, attempt.TaskID, signature); err == nil {
				err = i.exec.FailAttempt(cleanCtx, attempt.ID, domain.FailureExecution, signature+strconv.Itoa(prior+1), nil)
			}
		}
		if errors.Is(err, domain.ErrStaleAttempt) {
			err = nil // Its lease was already taken away, for example by a freeze.
		}
		return errors.Join(cause, err)
	}

	var wg sync.WaitGroup
	for idx, st := range subTasks {
		if childEvidence[idx] != "" {
			continue // reused above
		}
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
				setErr(endChild(childAttempt, execErr))
				return
			}

			evidenceID, evErr := i.storeChildCandidate(fanCtx, childAttempt, idx, childWorkRepo, cfg.Commit, childCollected.Candidate)
			if evErr != nil {
				setErr(endChild(childAttempt, evErr))
				return
			}
			if _, cErr := i.verify.CompleteAttempt(fanCtx, childAttempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{evidenceID}}); cErr != nil {
				// The completion may have been written before the error.
				current, readErr := i.exec.Attempt(context.WithoutCancel(fanCtx), childAttempt.ID)
				if readErr != nil || current.State != domain.AttemptCompleted {
					setErr(endChild(childAttempt, errors.Join(cErr, readErr)))
					return
				}
			}
			// F25: completed-but-unaccepted. The child is accepted only
			// after the parent's combined validation passes, with that
			// evidence; a constant verdict here was a fabricated result.
			childEvidence[idx] = evidenceID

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

// storeChildCandidate stores a child's candidate and the bundle that rebuilds it.
func (i *Implementer) storeChildCandidate(ctx context.Context, attempt domain.Attempt, index int, workRepo, baseSHA string, candidate repoworkspace.Candidate) (domain.ID, error) {
	bundle, err := repoworkspace.CreateCleanCheckpointBundle(ctx, workRepo, baseSHA, candidate.CandidateSHA)
	if err != nil {
		return "", fmt.Errorf("bundle child %d: %w", index, err)
	}
	bundleObj, err := i.evidence.Put(ctx, bytes.NewReader(bundle), evidence.Metadata{
		Kind: KindAgenticChildBundle, Subject: string(attempt.ID), MediaType: "application/octet-stream",
	})
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(childCandidateRecord{TaskID: attempt.TaskID, AttemptID: attempt.ID, Index: index, Candidate: candidate, BundleEvidenceID: bundleObj.ID})
	if err != nil {
		return "", err
	}
	obj, err := i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind: KindAgenticChildCandidate, Subject: string(attempt.ID), MediaType: "application/json",
	})
	return obj.ID, err
}

// reuseFinishedChild rebuilds a completed child's candidate from its stored
// bundle, under today's child scope. Tree and changed paths must equal the record.
func (i *Implementer) reuseFinishedChild(ctx context.Context, child domain.Task, index int, allowedPaths []string, parentAttemptID domain.ID, sourceRepo, root, baseSHA string) (evidenceID domain.ID, workRepo string, collected repoworkspace.CollectBundleResult, err error) {
	obj, raw, found, err := i.evidence.FindBySubject(ctx, KindAgenticChildCandidate, string(child.CurrentAttemptID))
	if err != nil {
		return "", "", collected, err
	}
	if !found {
		return "", "", collected, errors.New("its candidate record is missing")
	}
	var record childCandidateRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return "", "", collected, fmt.Errorf("decode its candidate record: %w", err)
	}
	if record.TaskID != child.ID || record.AttemptID != child.CurrentAttemptID || record.Index != index || record.Candidate.BaseSHA != baseSHA {
		return "", "", collected, errors.New("its candidate record belongs to other work")
	}
	bundleObj, bundle, err := i.evidence.Get(ctx, record.BundleEvidenceID)
	if err != nil {
		return "", "", collected, fmt.Errorf("load its bundle: %w", err)
	}
	if bundleObj.Kind != KindAgenticChildBundle {
		return "", "", collected, fmt.Errorf("unexpected child bundle kind %q", bundleObj.Kind)
	}
	exportDir, err := os.MkdirTemp("", "s42-child-bundle-")
	if err != nil {
		return "", "", collected, err
	}
	defer os.RemoveAll(exportDir)
	if err := os.WriteFile(filepath.Join(exportDir, "candidate.bundle"), bundle, 0o600); err != nil {
		return "", "", collected, err
	}
	workRepo = filepath.Join(root, fmt.Sprintf("box-%s-%d", parentAttemptID, index))
	collected, err = repoworkspace.CollectBundleCandidate(ctx, repoworkspace.CollectBundleOptions{
		SourceRepo:           sourceRepo,
		BaseSHA:              baseSHA,
		ExportDir:            exportDir,
		WorkRepoDir:          workRepo,
		AllowedPaths:         allowedPaths,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
	})
	if err != nil {
		return "", "", collected, err
	}
	if collected.Candidate.TreeSHA != record.Candidate.TreeSHA || !slices.Equal(collected.Candidate.ChangedPaths, record.Candidate.ChangedPaths) {
		return "", "", collected, errors.New("its bundle does not match its candidate record")
	}
	return obj.ID, workRepo, collected, nil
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
