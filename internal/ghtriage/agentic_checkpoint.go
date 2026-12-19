package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/texthygiene"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const (
	KindAgenticCheckpoint       = "agentic.checkpoint.v1"
	KindAgenticCheckpointBundle = "agentic.checkpoint.bundle.v1"
	// KindAgenticCheckpointRejected records a checkpoint discarded for
	// failing tree inspection or hygiene (F15): the rejection is evidence,
	// not a silent drop, because hidden runes in a checkpoint are a
	// hygiene tripwire.
	KindAgenticCheckpointRejected = "agentic.checkpoint.rejected.v1"
)

// AgenticCheckpointRejectedRecord is the evidence written when a checkpoint
// is discarded without overwriting the last valid checkpoint.
type AgenticCheckpointRejectedRecord struct {
	Schema    string    `json:"schema"`
	CaseID    domain.ID `json:"case_id"`
	TaskID    domain.ID `json:"task_id"`
	AttemptID domain.ID `json:"attempt_id"`
	Fence     int64     `json:"fence"`
	Sequence  int       `json:"sequence"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"created_at"`
}

// recordRejectedCheckpoint writes the rejection evidence for a discarded
// checkpoint. It is the handler the watcher error path ultimately feeds:
// capture records the signal itself, so a rejected checkpoint is never
// dropped silently even though the sandbox keeps running.
func (i *Implementer) recordRejectedCheckpoint(ctx context.Context, c workflowcase.Case, attempt domain.Attempt, seq int, cause error) error {
	if i == nil || i.evidence == nil {
		return errors.New("evidence store is not configured for checkpoint rejection record")
	}
	rec := AgenticCheckpointRejectedRecord{
		Schema:    KindAgenticCheckpointRejected,
		CaseID:    c.ID,
		TaskID:    attempt.TaskID,
		AttemptID: attempt.ID,
		Fence:     attempt.FenceGeneration,
		Sequence:  seq,
		Error:     cause.Error(),
		CreatedAt: time.Now().UTC(),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      KindAgenticCheckpointRejected,
		Subject:   fmt.Sprintf("%s:%d", attempt.ID, seq),
		MediaType: "application/json",
	})
	return err
}

// storeVerifiedCheckpoint persists the checkpoint bundle and record, but
// only while the Attempt still holds its lease: the lease/fence check
// (checkAlive, i.e. RenewLease) runs immediately before each store, so a
// checkpoint that started before a revocation is not persisted after it
// and the next Attempt cannot resume from a post-kill export (F15). A
// bundle stored before a lease loss that the record check then catches is
// orphaned evidence: without the record, latestCheckpoint never sees it.
func (i *Implementer) storeVerifiedCheckpoint(ctx context.Context, checkAlive func(ctx context.Context) error, bundleSubject string, cleanBundle []byte, rec AgenticCheckpointRecord) error {
	checkLease := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if checkAlive != nil {
			return checkAlive(ctx)
		}
		return nil
	}
	if err := checkLease(); err != nil {
		return fmt.Errorf("checkpoint not stored, attempt lease lost: %w", err)
	}
	bundleObj, err := i.evidence.Put(ctx, bytes.NewReader(cleanBundle), evidence.Metadata{
		Kind:      KindAgenticCheckpointBundle,
		Subject:   bundleSubject,
		MediaType: "application/octet-stream",
	})
	if err != nil {
		return err
	}
	if err := checkLease(); err != nil {
		return fmt.Errorf("checkpoint record not stored, attempt lease lost: %w", err)
	}
	rec.BundleEvidenceID = bundleObj.ID
	rawRec, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = i.evidence.Put(ctx, bytes.NewReader(rawRec), evidence.Metadata{
		Kind:      KindAgenticCheckpoint,
		Subject:   bundleSubject,
		MediaType: "application/json",
	})
	return err
}

// AgenticCheckpointRecord records one Box-verified offline Step-2 checkpoint from an Attempt.
// Only verified tree state and hygiene-checked commit messages may cross Attempts via this record.
type AgenticCheckpointRecord struct {
	Schema           string    `json:"schema"`
	CaseID           domain.ID `json:"case_id"`
	WorkID           domain.ID `json:"work_id"`
	TaskID           domain.ID `json:"task_id"`
	AttemptID        domain.ID `json:"attempt_id"`
	Fence            int64     `json:"fence"`
	SourceRepo       string    `json:"source_repo"`
	BaseSHA          string    `json:"base_sha"`
	SourceStateHash  string    `json:"source_state_hash"`
	Sequence         int       `json:"sequence"`
	CheckpointSHA    string    `json:"checkpoint_sha"`
	TipSHA           string    `json:"tip_sha"`
	CommitMessages   []string  `json:"commit_messages"`
	ChangedPaths     []string  `json:"changed_paths"`
	BundleEvidenceID domain.ID `json:"bundle_evidence_id"`
	CreatedAt        time.Time `json:"created_at"`
}

// ValidateAttemptCheckpointResult enforces that a checkpoint record (or any checkpoint belonging
// to an older Attempt) can never be accepted as a new Attempt's final implementation result.
func ValidateAttemptCheckpointResult(currentAttemptID domain.ID, obj evidence.EvidenceObject, raw []byte) error {
	if obj.Kind == KindAgenticCheckpoint || obj.Kind == KindAgenticCheckpointBundle {
		return errors.New("checkpoint evidence is not a final implementation result")
	}
	var cp AgenticCheckpointRecord
	if json.Unmarshal(raw, &cp) == nil && (cp.Schema == KindAgenticCheckpoint || cp.AttemptID != currentAttemptID) {
		return fmt.Errorf("checkpoint of attempt %s cannot serve as result for attempt %s", cp.AttemptID, currentAttemptID)
	}
	return nil
}

// validateResumedAttemptResult is the production-path caller of
// ValidateAttemptCheckpointResult (F23): a resumed Attempt whose tip is
// still the resume commit added no commit of its own, so accepting the
// collected candidate would record the old Attempt's checkpoint tree as
// this Attempt's result. Refuse it. Missing SHAs fail closed: without
// both, "added a commit" cannot be shown.
func validateResumedAttemptResult(currentAttemptID domain.ID, resumedFrom *AgenticCheckpointRecord, resumeCommit, tipSHA string) error {
	if resumedFrom == nil {
		return nil
	}
	if resumeCommit == "" || tipSHA == "" {
		return fmt.Errorf("resumed attempt %s: cannot verify a new commit beyond checkpoint of attempt %s (resume commit %q, tip %q)", currentAttemptID, resumedFrom.AttemptID, resumeCommit, tipSHA)
	}
	if tipSHA == resumeCommit {
		validateErr := ValidateAttemptCheckpointResult(currentAttemptID, evidence.EvidenceObject{Kind: KindAgenticCheckpoint}, nil)
		return fmt.Errorf("resumed attempt %s produced no new commit beyond checkpoint of attempt %s: %w", currentAttemptID, resumedFrom.AttemptID, validateErr)
	}
	return nil
}

func (i *Implementer) latestCheckpoint(ctx context.Context, caseID, taskID domain.ID, baseSHA, sourceState string) (*AgenticCheckpointRecord, []byte, bool, error) {
	if i == nil || i.evidence == nil {
		return nil, nil, false, nil
	}
	var matched AgenticCheckpointRecord
	_, _, found, err := i.evidence.FindByKind(ctx, KindAgenticCheckpoint, 128, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec AgenticCheckpointRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return false
		}
		if rec.Schema != KindAgenticCheckpoint || rec.CaseID != caseID || rec.TaskID != taskID {
			return false
		}
		if rec.BaseSHA != baseSHA || rec.SourceStateHash != sourceState || rec.BundleEvidenceID == "" || rec.CheckpointSHA == "" {
			return false
		}
		matched = rec
		return true
	})
	if err != nil || !found {
		return nil, nil, false, err
	}
	for _, msg := range matched.CommitMessages {
		if err := texthygiene.Check("checkpoint commit message", msg); err != nil {
			return nil, nil, false, err
		}
	}
	bundleObj, bundleBytes, err := i.evidence.Get(ctx, matched.BundleEvidenceID)
	if err != nil {
		return nil, nil, false, fmt.Errorf("load checkpoint bundle %s: %w", matched.BundleEvidenceID, err)
	}
	if bundleObj.Kind != KindAgenticCheckpointBundle {
		return nil, nil, false, fmt.Errorf("unexpected checkpoint bundle kind %q", bundleObj.Kind)
	}
	return &matched, bundleBytes, true, nil
}

type checkpointCaptureState struct {
	mu         sync.Mutex
	seq        atomic.Int64
	lastTipSHA string
}

// capturePeriodicCheckpoint exports into the Attempt's pre-created
// exportDir — the same dir the ownership handoff chowned to the
// sandbox UID and the final export reuses (F12). It neither creates
// nor removes that dir: the export script replaces candidate.bundle
// itself (rm -f + umask 022), and the dir is emptied by the cleanup
// container and removed with the attempt parent after the Attempt.
// The collection scope is the Attempt's own scope (F52): the unified
// owner scope for a parent Attempt, the child scope for a fan-out child
// — the same allowedPaths/allowedPrefixes/greenfield the final
// collection uses, never the manifest scope alone. A checkpoint bundle
// must not contain a path the plan does not name.
func (i *Implementer) capturePeriodicCheckpoint(
	ctx context.Context,
	prov *teb.DockerProvider,
	c workflowcase.Case,
	attempt domain.Attempt,
	cfg repoworkspace.Config,
	sourceRepo, destination, exportDir, root, sourceState string,
	allowedPaths, allowedPrefixes []string,
	greenfield bool,
	state *checkpointCaptureState,
	checkAlive func(ctx context.Context) error,
) error {
	state.mu.Lock()
	defer state.mu.Unlock()

	seq := int(state.seq.Add(1))

	expRes, err := prov.ExportWorkspaceBundle(ctx, teb.BundleExportRequest{
		AttemptID:  attempt.ID,
		Sequence:   seq,
		Image:      i.agentic.Image,
		Workspace:  destination,
		ExportDir:  exportDir,
		BaseSHA:    cfg.Commit,
		CheckAlive: checkAlive,
	})
	if err != nil || !expRes.Created {
		return err
	}

	cpWorkRepo := filepath.Join(root, fmt.Sprintf("cp-box-%s-%d", attempt.ID, seq))
	defer os.RemoveAll(cpWorkRepo)

	collected, err := repoworkspace.CollectBundleCandidate(ctx, repoworkspace.CollectBundleOptions{
		SourceRepo:           sourceRepo,
		BaseSHA:              cfg.Commit,
		ExportDir:            exportDir,
		WorkRepoDir:          cpWorkRepo,
		AllowedPaths:         allowedPaths,
		AllowedPrefixes:      allowedPrefixes,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
		Greenfield:           greenfield,
	})
	if err != nil {
		// Dirty or invalid checkpoint is discarded without overwriting the
		// last valid checkpoint, but the rejection is recorded as evidence
		// and signalled (F15), never dropped silently.
		if recErr := i.recordRejectedCheckpoint(ctx, c, attempt, seq, err); recErr != nil {
			return errors.Join(err, fmt.Errorf("record rejected checkpoint: %w", recErr))
		}
		return err
	}
	if collected.TipSHA == state.lastTipSHA && state.lastTipSHA != "" {
		return nil
	}

	cleanBundle, err := repoworkspace.CreateCleanCheckpointBundle(ctx, cpWorkRepo, cfg.Commit, collected.Candidate.CandidateSHA)
	if err != nil {
		if recErr := i.recordRejectedCheckpoint(ctx, c, attempt, seq, err); recErr != nil {
			return errors.Join(err, fmt.Errorf("record rejected checkpoint: %w", recErr))
		}
		return err
	}
	bundleSubject := fmt.Sprintf("%s:%d", attempt.ID, seq)

	rec := AgenticCheckpointRecord{
		Schema:          KindAgenticCheckpoint,
		CaseID:          c.ID,
		WorkID:          c.CurrentWorkID,
		TaskID:          attempt.TaskID,
		AttemptID:       attempt.ID,
		Fence:           attempt.FenceGeneration,
		SourceRepo:      cfg.Repository,
		BaseSHA:         cfg.Commit,
		SourceStateHash: sourceState,
		Sequence:        seq,
		CheckpointSHA:   collected.Candidate.CandidateSHA,
		TipSHA:          collected.TipSHA,
		CommitMessages:  collected.CommitMessages,
		ChangedPaths:    collected.ChangedPaths,
		CreatedAt:       time.Now().UTC(),
	}
	if err := i.storeVerifiedCheckpoint(ctx, checkAlive, bundleSubject, cleanBundle, rec); err != nil {
		return err
	}
	state.lastTipSHA = collected.TipSHA
	return nil
}
