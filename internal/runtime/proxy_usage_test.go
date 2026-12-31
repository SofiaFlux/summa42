package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/containment"
	"github.com/SofiaFlux/summa42/internal/detection"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/testutil"
)

func openProxyUsageBox(t *testing.T) (*Box, *testutil.Clock, domain.Attempt, domain.ID) {
	t.Helper()
	clk := testutil.NewClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	root := t.TempDir()
	box, err := Open(context.Background(), Config{
		StatePath:        filepath.Join(root, "state.db"),
		EvidencePath:     filepath.Join(root, "evidence"),
		CollectiveID:     "collective-1",
		OwnerPrincipalID: "owner-1",
		PolicyEngine:     manifestPolicy{},
		Clock:            clk,
		TEBProfile:       teb.EnforcedProxyProfile(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = box.Close() })

	ctx := context.Background()
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO principals(principal_id, principal_kind, public_key, custody_profile, created_at) VALUES ('owner-1', 'HUMAN', X'00', 'LOCAL', ?) ON CONFLICT DO NOTHING`,
		clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	missionID, err := box.Purpose.CreateMission(ctx, "agentic proxy usage test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-proxy-root', NULL, 100, ?)`,
		clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, parent_envelope_id, hard_limit, created_at) VALUES ('env-proxy', 'env-proxy-root', 2, ?)`,
		clk.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	task, err := box.Execution.CreateTask(ctx, execution.TaskRequest{
		Purpose:             domain.PurposeRef{Kind: domain.PurposeMission, ID: missionID},
		AcceptanceCriteria:  []string{"pass"},
		RequiredEnforcement: domain.EnforcementEnforced,
		ResourceEnvelopeID:  "env-proxy",
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := box.Execution.StartAttempt(ctx, task.ID, "agentic", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return box, clk, attempt, "env-proxy"
}

func ptrID(id domain.ID) *domain.ID { return &id }

func TestProxyUsageSinkReservesAndSettlesAndEnforcesHardCap(t *testing.T) {
	box, _, attempt, envID := openProxyUsageBox(t)
	sink := box.ProxyUsageSink()
	ctx := context.Background()

	// Non-prepaid cost control is refused until M3-T2 ships.
	if _, err := sink.ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostEstimatedOnly)); err == nil {
		t.Fatal("expected non-PREPAID_QUOTA reservation to be refused")
	}

	res1, err := sink.ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostPrepaidQuota))
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if err := sink.SettleRequest(ctx, attempt.ID, res1, "anthropic", 120, 45, "OK"); err != nil {
		t.Fatalf("settle 1: %v", err)
	}
	avail, err := box.Resources.Available(ctx, envID)
	if err != nil || avail != 1 {
		t.Fatalf("available = %d (%v), want 1", avail, err)
	}

	res2, err := sink.ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostPrepaidQuota))
	if err != nil {
		t.Fatalf("second reserve: %v", err)
	}
	// UNKNOWN retains the 1-unit exposure as UNRESOLVED.
	if err := sink.SettleRequest(ctx, attempt.ID, res2, "anthropic", 0, 0, "UNKNOWN"); err != nil {
		t.Fatalf("settle 2 unknown: %v", err)
	}
	avail, err = box.Resources.Available(ctx, envID)
	if err != nil || avail != 0 {
		t.Fatalf("available after unknown = %d (%v), want 0", avail, err)
	}

	if _, err := sink.ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostPrepaidQuota)); !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("third reserve err = %v, want ErrBudgetExceeded", err)
	}

	var rows int
	if err := box.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM proxy_usage WHERE attempt_id = ?`, attempt.ID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("proxy_usage rows = %d (%v), want 2", rows, err)
	}
}

func TestProxyUsageSinkRefusesExpiredLeaseAndBreakGlassFreeze(t *testing.T) {
	t.Run("expired_lease", func(t *testing.T) {
		box, clk, attempt, _ := openProxyUsageBox(t)
		clk.Advance(11 * time.Minute)
		if _, err := box.ProxyUsageSink().ReserveRequest(context.Background(), attempt.ID, "anthropic", string(resources.CostPrepaidQuota)); !errors.Is(err, domain.ErrLeaseInactive) {
			t.Fatalf("expired reserve err = %v, want ErrLeaseInactive", err)
		}
	})

	t.Run("break_glass_freeze", func(t *testing.T) {
		box, _, attempt, _ := openProxyUsageBox(t)
		ctx := context.Background()
		if err := box.Emergency.TriggerBreakGlass(ctx, "owner-1", "test freeze"); err != nil {
			t.Fatal(err)
		}
		if _, err := box.ProxyUsageSink().ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostPrepaidQuota)); err == nil {
			t.Fatal("expected frozen reserve to be refused")
		}
	})
}

func TestProxyUsageSinkRecordEgressDeniedEscalatesAndDedups(t *testing.T) {
	box, _, attempt, _ := openProxyUsageBox(t)
	sink := box.ProxyUsageSink()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if err := sink.RecordEgressDenied(ctx, attempt.ID, "evil.example.com", "disallowed route"); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := box.Containment.GetRecord(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.LadderState == containment.StateNominal {
		t.Fatalf("expected containment escalation, got %s", rec.LadderState)
	}
	events, err := box.Containment.ListEvents(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected deduplicated single containment event for repeated identical host/reason, got %d", len(events))
	}
}

func TestProxyFetchEvidenceStoresImmutableAgentFetchV1(t *testing.T) {
	box, _, attempt, _ := openProxyUsageBox(t)
	sink := box.ProxyUsageSink().(teb.FetchEvidenceRecorder)
	ctx := context.Background()

	if err := sink.RecordFetchEvidence(ctx, attempt.ID, teb.FetchEvidence{
		URL:       "https://docs.example.com/guide",
		Status:    200,
		SHA256:    "abc123",
		Bytes:     12,
		Untrusted: true,
		Excerpt:   "hello world!",
	}); err != nil {
		t.Fatal(err)
	}
	obj, raw, found, err := box.Evidence.FindBySubject(ctx, "agent.fetch.v1", string(attempt.ID))
	if err != nil || !found {
		t.Fatalf("FindBySubject = found=%v err=%v", found, err)
	}
	if obj.Kind != "agent.fetch.v1" || len(raw) == 0 {
		t.Fatalf("unexpected evidence object: %+v", obj)
	}
}

// F19: settlement itself must survive a cancelled caller context (client
// disconnect mid-SSE cancels r.Context() before the handler settles), so
// the reservation leaves HELD and the usage row records UNKNOWN instead
// of staying RESERVED.
func TestProxyUsageSinkSettleSurvivesCancelledContext(t *testing.T) {
	box, _, attempt, _ := openProxyUsageBox(t)
	sink := box.ProxyUsageSink()
	ctx := context.Background()

	resID, err := sink.ReserveRequest(ctx, attempt.ID, "anthropic", string(resources.CostPrepaidQuota))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := sink.SettleRequest(cancelled, attempt.ID, resID, "anthropic", 0, 0, "UNKNOWN"); err != nil {
		t.Fatalf("settle on cancelled context: %v (reservation would stay HELD, usage row RESERVED)", err)
	}

	var usageStatus string
	if err := box.Store.DB().QueryRowContext(ctx,
		`SELECT status FROM proxy_usage WHERE reservation_id = ?`, resID).Scan(&usageStatus); err != nil {
		t.Fatal(err)
	}
	if usageStatus != "UNKNOWN" {
		t.Fatalf("proxy_usage status = %q, want UNKNOWN", usageStatus)
	}
	var reservationState string
	if err := box.Store.DB().QueryRowContext(ctx,
		`SELECT state FROM resource_reservations WHERE reservation_id = ?`, resID).Scan(&reservationState); err != nil {
		t.Fatal(err)
	}
	if reservationState == string(domain.ReservationHeld) {
		t.Fatalf("reservation state = %q, must not stay HELD after settlement", reservationState)
	}
	if reservationState != string(domain.ReservationUnresolved) {
		t.Fatalf("reservation state = %q, want UNRESOLVED for UNKNOWN settlement", reservationState)
	}
}

// F59: a denied-egress containment signal must not be lost when the
// client disconnects. The callers pass the request context; a cancelled
// context used to fail the write while the dedup mark stayed, so every
// later identical denial returned nil without writing.
func TestEgressDeniedSignalSurvivesCancelledContext(t *testing.T) {
	box, _, attempt, _ := openProxyUsageBox(t)
	sink := box.ProxyUsageSink()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.RecordEgressDenied(cancelled, attempt.ID, "evil.example.com", "disallowed route"); err != nil {
		t.Fatalf("RecordEgressDenied on cancelled context: %v (signal would be lost)", err)
	}
	events, err := box.Containment.ListEvents(context.Background(), attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("containment events = %d, want 1 after cancelled-context denial", len(events))
	}
}

// F59: when the signal write fails, the error is returned and the dedup
// entry is taken back, so the next identical denial retries the write
// instead of being swallowed as a duplicate.
type failingContainmentApplier struct{ err error }

func (f failingContainmentApplier) ApplySignal(context.Context, domain.ID, domain.ID, string, string, containment.LadderStep, map[string]any) error {
	return f.err
}

func TestEgressDeniedFailedWriteIsRetried(t *testing.T) {
	box, clk, attempt, _ := openProxyUsageBox(t)
	sink := box.ProxyUsageSink()
	ctx := context.Background()

	realDetector := box.Detector
	box.Detector = detection.NewDetector(box.Store, clk, failingContainmentApplier{err: errors.New("containment write failed")})
	if err := sink.RecordEgressDenied(ctx, attempt.ID, "evil.example.com", "disallowed route"); err == nil {
		t.Fatal("expected error when the signal write fails")
	}
	box.Detector = realDetector
	if err := sink.RecordEgressDenied(ctx, attempt.ID, "evil.example.com", "disallowed route"); err != nil {
		t.Fatalf("retry after failed write: %v", err)
	}
	events, err := box.Containment.ListEvents(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("containment events = %d, want 1 after retried denial", len(events))
	}
}

// F59: fail closed without a detector, as RecordFetchEvidence does
// without a store. Returning nil would drop the escalation silently.
func TestEgressDeniedWithoutDetectorIsAnError(t *testing.T) {
	box, _, attempt, _ := openProxyUsageBox(t)
	box.Detector = nil
	if err := box.ProxyUsageSink().RecordEgressDenied(context.Background(), attempt.ID, "evil.example.com", "disallowed route"); err == nil {
		t.Fatal("expected error when detector is not configured")
	}
}
