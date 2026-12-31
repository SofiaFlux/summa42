package runtime

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// ProxyUsageSink returns the Box-backed teb.ProxyUsageSink for agentic proxy runs.
func (b *Box) ProxyUsageSink() teb.ProxyUsageSink {
	return &proxyUsageStore{
		box:    b,
		denied: make(map[deniedKey]struct{}),
	}
}

type deniedKey struct {
	attemptID domain.ID
	host      string
	reason    string
}

type proxyUsageStore struct {
	box    *Box
	mu     sync.Mutex
	denied map[deniedKey]struct{}
}

func (s *proxyUsageStore) ReserveRequest(ctx context.Context, attemptID domain.ID, provider string, costControl string) (domain.ID, error) {
	if s == nil || s.box == nil {
		return "", errors.New("proxy usage sink is not configured")
	}
	provider = strings.TrimSpace(provider)
	if attemptID == "" || provider == "" {
		return "", errors.New("attempt id and provider are required")
	}
	if costControl != string(resources.CostPrepaidQuota) {
		return "", resources.ErrHardCapUnavailable
	}

	var reservationID domain.ID
	err := s.box.Execution.WithGuardedAttempt(ctx, attemptID, []domain.TaskState{domain.TaskExecuting}, func(tx *sql.Tx, guarded execution.GuardedAttempt) error {
		if err := s.box.Execution.CheckLeaseGateTx(ctx, tx, guarded.TaskID); err != nil {
			return err
		}
		if s.box.Containment != nil {
			if err := s.box.Containment.CheckAttemptAllowedTx(ctx, tx, attemptID, "model_egress"); err != nil {
				return err
			}
		}
		var envelopeID domain.ID
		if err := tx.QueryRowContext(ctx, `SELECT resource_envelope_id FROM tasks WHERE task_id = ?`, guarded.TaskID).Scan(&envelopeID); err != nil {
			return err
		}
		res, err := s.box.Resources.ReserveInTx(ctx, tx, envelopeID, 1, resources.Enforceability{
			CostControl:    resources.CostPrepaidQuota,
			RequireHardCap: true,
			Source:         "agentic-proxy:" + provider,
		})
		if err != nil {
			return err
		}
		now := s.box.Clock.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proxy_usage(
				usage_id, attempt_id, task_id, reservation_id, provider, cost_control, status,
				input_tokens, output_tokens, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'RESERVED', 0, 0, ?, ?)`,
			domain.NewID("proxy"), attemptID, guarded.TaskID, res.ID, provider, costControl, now, now,
		); err != nil {
			return err
		}
		reservationID = res.ID
		return nil
	})
	return reservationID, err
}

// CheckAttemptGate is the gate-without-charge check for registry and
// mediated-fetch requests (F21, decision F00(c)): the same guarded
// EXECUTING + active-lease + containment checks ReserveRequest runs,
// but no envelope unit is reserved and no usage row is written —
// those paths carry their own per-Attempt caps in teb.
func (s *proxyUsageStore) CheckAttemptGate(ctx context.Context, attemptID domain.ID) error {
	if s == nil || s.box == nil {
		return errors.New("proxy usage sink is not configured")
	}
	if attemptID == "" {
		return errors.New("attempt id is required")
	}
	return s.box.Execution.WithGuardedAttempt(ctx, attemptID, []domain.TaskState{domain.TaskExecuting}, func(tx *sql.Tx, guarded execution.GuardedAttempt) error {
		if err := s.box.Execution.CheckLeaseGateTx(ctx, tx, guarded.TaskID); err != nil {
			return err
		}
		if s.box.Containment != nil {
			return s.box.Containment.CheckAttemptAllowedTx(ctx, tx, attemptID, "model_egress")
		}
		return nil
	})
}

func (s *proxyUsageStore) SettleRequest(ctx context.Context, attemptID, reservationID domain.ID, _ string, inTokens, outTokens int64, status string) error {
	if s == nil || s.box == nil {
		return errors.New("proxy usage sink is not configured")
	}
	if attemptID == "" || reservationID == "" {
		return errors.New("attempt id and reservation id are required")
	}
	if inTokens < 0 || outTokens < 0 {
		return errors.New("token counts must be non-negative")
	}
	switch status {
	case "OK", "UPSTREAM_ERROR", "UNKNOWN":
	default:
		return errors.New("invalid proxy usage settlement status")
	}
	// F19: settlement must survive client disconnect. The proxy handler
	// settles after the response stream ends, when a disconnect has
	// already cancelled the request context; running WithTx on it left
	// the reservation HELD and the usage row RESERVED. Detach from
	// caller cancellation (values kept) and bound the transaction.
	// Callers still receive and must handle the returned error.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	now := s.box.Clock.Now().UTC().Format(time.RFC3339Nano)
	return s.box.Store.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE proxy_usage
			SET status = ?, input_tokens = ?, output_tokens = ?, updated_at = ?
			WHERE reservation_id = ? AND attempt_id = ?`,
			status, inTokens, outTokens, now, reservationID, attemptID,
		)
		if err != nil {
			return err
		}
		if rows, _ := res.RowsAffected(); rows == 0 {
			return errors.New("proxy usage reservation not found")
		}
		if status == "UNKNOWN" {
			return s.box.Resources.MarkUnresolvedInTx(ctx, tx, reservationID)
		}
		return s.box.Resources.SettleInTx(ctx, tx, reservationID, 1)
	})
}

func (s *proxyUsageStore) RecordEgressDenied(ctx context.Context, attemptID domain.ID, host, reason string) error {
	// F59: fail closed without a detector, as RecordFetchEvidence does
	// without a store. Returning nil would drop the escalation silently.
	if s == nil || s.box == nil || s.box.Detector == nil || s.box.Store == nil {
		return errors.New("egress denial detector is not configured")
	}
	key := deniedKey{attemptID: attemptID, host: strings.ToLower(strings.TrimSpace(host)), reason: strings.TrimSpace(reason)}
	s.mu.Lock()
	if _, seen := s.denied[key]; seen {
		s.mu.Unlock()
		return nil
	}
	// Mark before the write, so two identical denials at the same time
	// escalate containment once, not twice.
	s.denied[key] = struct{}{}
	s.mu.Unlock()

	// F59: the signal must survive client disconnect. Callers pass the
	// request context; writing on it lost the escalation when the
	// client went away, and the dedup mark then swallowed every later
	// identical denial. Detach from caller cancellation (values kept)
	// and bound the write, as SettleRequest does.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var taskID domain.ID
	if err := s.box.Store.DB().QueryRowContext(ctx, `SELECT task_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&taskID); err != nil {
		s.forgetDenied(key)
		return err
	}
	if err := s.box.Detector.ReportSandboxBoundaryViolation(ctx, attemptID, taskID, host, reason); err != nil {
		// Take the dedup entry back so the next identical denial
		// retries the write instead of being swallowed as a duplicate.
		s.forgetDenied(key)
		return err
	}
	return nil
}

func (s *proxyUsageStore) forgetDenied(key deniedKey) {
	s.mu.Lock()
	delete(s.denied, key)
	s.mu.Unlock()
}

func (s *proxyUsageStore) RecordFetchEvidence(ctx context.Context, attemptID domain.ID, ev teb.FetchEvidence) error {
	// F20 (C4.md:22): fail closed. Returning nil without an evidence
	// store would let the fetch body through unrecorded.
	if s == nil || s.box == nil || s.box.Evidence == nil {
		return errors.New("fetch evidence store is not configured")
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.box.Evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Subject:   string(attemptID),
		MediaType: "application/json",
		Kind:      "agent.fetch.v1",
	})
	return err
}

// LoadBaseRegistryAllowlist derives lockfile-mode package allowlists strictly
// from the pinned BaseSHA commit in sourceRepo (never from an agent workspace).
func LoadBaseRegistryAllowlist(ctx context.Context, sourceRepo, baseSHA string) (map[string]bool, error) {
	return teb.LoadLockfileAllowlist(ctx, func(fCtx context.Context, relPath string) ([]byte, error) {
		f, err := repoworkspace.ReadFile(fCtx, sourceRepo, baseSHA, relPath, repoworkspace.MaxLockfileBytes)
		if errors.Is(err, repoworkspace.ErrNotTrackedFile) {
			return nil, teb.ErrLockfileMissing
		}
		if err != nil {
			return nil, err
		}
		return []byte(f.Content), nil
	})
}
