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
)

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

func (i *Implementer) capturePeriodicCheckpoint(
	ctx context.Context,
	prov *teb.DockerProvider,
	c workflowcase.Case,
	attempt domain.Attempt,
	cfg repoworkspace.Config,
	sourceRepo, destination, root, sourceState string,
	state *checkpointCaptureState,
	checkAlive func(ctx context.Context) error,
) error {
	state.mu.Lock()
	defer state.mu.Unlock()

	seq := int(state.seq.Add(1))
	exportDir, err := os.MkdirTemp("", fmt.Sprintf("s42-cp-export-%d-", seq))
	if err != nil {
		return err
	}
	defer os.RemoveAll(exportDir)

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
		AllowedPaths:         i.agentic.AllowedPaths,
		AllowedPrefixes:      i.agentic.AllowedPrefixes,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
		Greenfield:           i.agentic.Greenfield,
	})
	if err != nil {
		// Dirty or invalid checkpoint is discarded without overwriting last valid checkpoint.
		return err
	}
	if collected.TipSHA == state.lastTipSHA && state.lastTipSHA != "" {
		return nil
	}

	cleanBundle, err := repoworkspace.CreateCleanCheckpointBundle(ctx, cpWorkRepo, cfg.Commit, collected.Candidate.CandidateSHA)
	if err != nil {
		return err
	}
	bundleSubject := fmt.Sprintf("%s:%d", attempt.ID, seq)
	bundleObj, err := i.evidence.Put(ctx, bytes.NewReader(cleanBundle), evidence.Metadata{
		Kind:      KindAgenticCheckpointBundle,
		Subject:   bundleSubject,
		MediaType: "application/octet-stream",
	})
	if err != nil {
		return err
	}

	rec := AgenticCheckpointRecord{
		Schema:           KindAgenticCheckpoint,
		CaseID:           c.ID,
		WorkID:           c.CurrentWorkID,
		TaskID:           attempt.TaskID,
		AttemptID:        attempt.ID,
		Fence:            attempt.FenceGeneration,
		SourceRepo:       cfg.Repository,
		BaseSHA:          cfg.Commit,
		SourceStateHash:  sourceState,
		Sequence:         seq,
		CheckpointSHA:    collected.Candidate.CandidateSHA,
		TipSHA:           collected.TipSHA,
		CommitMessages:   collected.CommitMessages,
		ChangedPaths:     collected.ChangedPaths,
		BundleEvidenceID: bundleObj.ID,
		CreatedAt:        time.Now().UTC(),
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := i.evidence.Put(ctx, bytes.NewReader(rawRec), evidence.Metadata{
		Kind:      KindAgenticCheckpoint,
		Subject:   bundleSubject,
		MediaType: "application/json",
	}); err != nil {
		return err
	}
	state.lastTipSHA = collected.TipSHA
	return nil
}
