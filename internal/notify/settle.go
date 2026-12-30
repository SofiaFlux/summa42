package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/operations"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// Settler records the Owner's answer about a message the Box cannot look up.
type Settler struct {
	Store      *state.Store
	Clock      clock.Clock
	Execution  *execution.Service
	Operations *operations.Service
}

// Settle closes an UNKNOWN message: it arrived, or it is missing and is sent
// once more. A REFUSED message can only be sent again.
func (s Settler) Settle(ctx context.Context, eventKey string, arrived bool) error {
	var current string
	err := s.Store.DB().QueryRowContext(ctx, `SELECT state FROM notification_outbox WHERE event_key = ?`, eventKey).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("no notification has the key %q", eventKey)
	}
	if err != nil {
		return err
	}
	if current != "UNKNOWN" && (current != "REFUSED" || arrived) {
		return fmt.Errorf("notification %s is %s; there is nothing to settle that way", eventKey, current)
	}
	next, outcome := "PENDING", operations.ProviderOutcome{State: domain.OperationConfirmedNoEffect, ProviderReference: "the Owner did not receive it"}
	if arrived {
		next, outcome = "DELIVERED", operations.ProviderOutcome{State: domain.OperationConfirmedEffect, ProviderReference: "confirmed by the Owner", ActualCost: 1}
	}
	op, found, err := latestOperation(ctx, s.Store, eventKey)
	if err != nil {
		return err
	}
	if found {
		switch op.State {
		case domain.OperationDispatched, domain.OperationOutcomeUnknown:
			if _, err := s.Operations.SettleOutcome(ctx, op.ID, outcome); err != nil {
				return err
			}
		case domain.OperationConfirmedEffect:
			if !arrived {
				return fmt.Errorf("operation %s already proves that notification %s arrived", op.ID, eventKey)
			}
		}
	}
	if arrived && (!found || op.State == domain.OperationConfirmedNoEffect || op.State == domain.OperationCancelled || op.State == domain.OperationPrepared) {
		// Only a restored backup gives this: the message arrived through an
		// operation this database does not hold, so its Task has no result.
		if task, ok, err := s.Execution.FindByIdempotencyKey(ctx, taskKey(eventKey)); err != nil {
			return err
		} else if ok {
			// The backup may hold it in the middle of its Attempt.
			if task.State == domain.TaskExecuting {
				if err := s.Execution.RevokeLease(ctx, task.CurrentAttemptID); err != nil {
					return err
				}
			}
			if _, err := s.Execution.CancelEligibleTask(ctx, task.ID); err != nil {
				return err
			}
		}
	}
	result, err := s.Store.DB().ExecContext(ctx, `UPDATE notification_outbox SET state = ?, last_error = '', updated_at = ? WHERE event_key = ? AND state = ?`,
		next, domain.FormatTime(s.Clock.Now()), eventKey, current)
	if err != nil {
		return err
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return fmt.Errorf("notification %s changed meanwhile; run the command again", eventKey)
	}
	return nil
}
