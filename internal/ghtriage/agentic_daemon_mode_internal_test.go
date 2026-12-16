package ghtriage

import (
	"context"
	"testing"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// TestDaemonModeEvidenceWriteFailureNeverGates (F12, Opus decision):
// daemon mode is evidence only and never gates the Attempt — including
// when writing the evidence record itself fails. With no evidence
// store configured recordAgenticEvidence errors; recordDaemonModeEvidence
// must absorb that (no error return, no panic) so the caller proceeds
// identically in every daemon mode.
func TestDaemonModeEvidenceWriteFailureNeverGates(t *testing.T) {
	impl := &Implementer{} // evidence store nil: every write fails
	if err := impl.recordAgenticEvidence(context.Background(), KindAgenticDaemonMode, domain.ID("attempt_b1"), map[string]any{}); err == nil {
		t.Fatal("precondition: recordAgenticEvidence without a store must error")
	}
	// Must not panic and has no error to gate on.
	impl.recordDaemonModeEvidence(context.Background(), domain.ID("attempt_b1"), "unknown")
}
