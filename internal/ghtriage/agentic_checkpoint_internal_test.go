package ghtriage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/testutil"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

func newCheckpointTestImplementer(t *testing.T) *Implementer {
	t.Helper()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	evidenceStore, err := evidence.New(store, t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	return &Implementer{evidence: evidenceStore}
}

// TestRejectedCheckpointEmitsHygieneSignal (F15): a checkpoint discarded for
// failing tree inspection/hygiene must leave evidence, not vanish via
// `_ = OnCheckpoint(...)`.
func TestRejectedCheckpointEmitsHygieneSignal(t *testing.T) {
	ctx := context.Background()
	impl := newCheckpointTestImplementer(t)
	c := workflowcase.Case{ID: domain.ID("case_cp_1")}
	attempt := domain.Attempt{ID: domain.ID("attempt_cp_1"), TaskID: domain.ID("task_cp_1"), FenceGeneration: 3}
	cause := errors.New("checkpoint tree inspection failed: hidden rune in code.go")

	if err := impl.recordRejectedCheckpoint(ctx, c, attempt, 7, cause); err != nil {
		t.Fatalf("recordRejectedCheckpoint failed: %v", err)
	}

	_, raw, found, err := impl.evidence.FindByKind(ctx, KindAgenticCheckpointRejected, 8, func(_ evidence.EvidenceObject, raw []byte) bool {
		var rec AgenticCheckpointRejectedRecord
		return json.Unmarshal(raw, &rec) == nil && rec.AttemptID == attempt.ID
	})
	if err != nil || !found {
		t.Fatalf("rejected checkpoint evidence not found: found=%v err=%v", found, err)
	}
	var rec AgenticCheckpointRejectedRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Sequence != 7 || rec.Fence != 3 || !strings.Contains(rec.Error, "hidden rune") {
		t.Fatalf("unexpected rejected checkpoint record: %+v", rec)
	}
}

// TestCheckpointNotStoredAfterLeaseLoss (F15): a checkpoint that started
// before revocation must not be persisted once the lease/fence check fails,
// so the next Attempt cannot resume from a post-kill export.
func TestCheckpointNotStoredAfterLeaseLoss(t *testing.T) {
	ctx := context.Background()
	impl := newCheckpointTestImplementer(t)
	rec := AgenticCheckpointRecord{
		Schema:        KindAgenticCheckpoint,
		CaseID:        domain.ID("case_cp_2"),
		TaskID:        domain.ID("task_cp_2"),
		AttemptID:     domain.ID("attempt_cp_2"),
		Fence:         1,
		Sequence:      1,
		CheckpointSHA: strings.Repeat("a", 40),
		CreatedAt:     time.Now().UTC(),
	}
	leaseLost := func(context.Context) error { return errors.New("lease revoked") }

	err := impl.storeVerifiedCheckpoint(ctx, leaseLost, "attempt_cp_2:1", []byte("bundle"), rec)
	if err == nil {
		t.Fatal("expected storeVerifiedCheckpoint to refuse after lease loss")
	}
	for _, kind := range []string{KindAgenticCheckpoint, KindAgenticCheckpointBundle} {
		_, _, found, ferr := impl.evidence.FindByKind(ctx, kind, 8, func(evidence.EvidenceObject, []byte) bool { return true })
		if ferr != nil {
			t.Fatal(ferr)
		}
		if found {
			t.Fatalf("checkpoint evidence of kind %s stored after lease loss", kind)
		}
	}

	// With a live lease the same store succeeds and the record is findable.
	alive := func(context.Context) error { return nil }
	if err := impl.storeVerifiedCheckpoint(ctx, alive, "attempt_cp_2:1", []byte("bundle"), rec); err != nil {
		t.Fatalf("storeVerifiedCheckpoint with live lease failed: %v", err)
	}
	_, _, found, err := impl.evidence.FindByKind(ctx, KindAgenticCheckpoint, 8, func(_ evidence.EvidenceObject, raw []byte) bool {
		var got AgenticCheckpointRecord
		return json.Unmarshal(raw, &got) == nil && got.AttemptID == rec.AttemptID && got.BundleEvidenceID != ""
	})
	if err != nil || !found {
		t.Fatalf("stored checkpoint record not found: found=%v err=%v", found, err)
	}
}
