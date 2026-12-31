package workflowcase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// ErrObjectOwnedByOtherMission refuses a new case for an external object that a
// different mission still holds in a non-CLOSED case.
var ErrObjectOwnedByOtherMission = errors.New("external object is owned by a case of another mission")

// requireObjectNotOwnedByOtherMissionTx keeps one live case per (source, object)
// across missions. A replay of an existing (mission, revision) case is allowed,
// and existing rows are never touched; only a NEW case is refused.
func requireObjectNotOwnedByOtherMissionTx(ctx context.Context, tx *sql.Tx, o Observation) error {
	var existing int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workflow_cases
		WHERE mission_id = ? AND source = ? AND object_id = ? AND revision_id = ?`,
		o.MissionID, o.Source, o.ObjectID, o.RevisionID).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var owner, caseID domain.ID
	err = tx.QueryRowContext(ctx, `SELECT case_id, mission_id FROM workflow_cases
		WHERE mission_id <> ? AND source = ? AND object_id = ? AND state <> ? LIMIT 1`,
		o.MissionID, o.Source, o.ObjectID, Closed).Scan(&caseID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: %s %s is held by case %s of mission %s", ErrObjectOwnedByOtherMission, o.Source, o.ObjectID, caseID, owner)
}

// requireLatestRevisionTx closes the registration race inside the transaction
// that changes a case or creates its next Task. Revisions are timestamps, not
// strings: RFC3339Nano's variable fractional precision reverses byte order.
func requireLatestRevisionTx(ctx context.Context, tx *sql.Tx, c Case) error {
	current, err := time.Parse(time.RFC3339Nano, c.RevisionID)
	if err != nil {
		return fmt.Errorf("parse case revision %q: %w", c.RevisionID, err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision_id FROM workflow_cases
		WHERE mission_id = ? AND source = ? AND object_id = ? AND case_id <> ?`,
		c.MissionID, c.Source, c.ObjectID, c.ID)
	if err != nil {
		return fmt.Errorf("read registered revisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		other, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return fmt.Errorf("parse registered revision %q: %w", raw, err)
		}
		if other.After(current) {
			return fmt.Errorf("case %s was superseded by revision %s", c.ID, raw)
		}
	}
	return rows.Err()
}

// OrphanedChildTasks lists the ELIGIBLE child Tasks, with idempotency keys that
// start with keyPrefix, whose parent cannot run again: the parent has ended, or
// it waits for work that is no longer the active work of a latest-revision case.
// An empty parentTaskID or projectID does not filter; a projectID also admits
// Tasks without a Project, as lease recovery does.
func (s *Service) OrphanedChildTasks(ctx context.Context, keyPrefix string, parentTaskID, projectID domain.ID) ([]domain.ID, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("workflow case service is not configured")
	}
	if keyPrefix == "" {
		return nil, errors.New("child key prefix is required")
	}
	// A revision julianday cannot read compares as NULL, so its case stays live.
	rows, err := s.store.DB().QueryContext(ctx, `
		SELECT t.task_id FROM tasks t
		JOIN tasks p ON p.task_id = t.parent_task_id
		LEFT JOIN resource_envelopes e ON e.envelope_id = t.resource_envelope_id
		WHERE t.state = ? AND substr(t.idempotency_key, 1, length(?)) = ?
		  AND (? = '' OR p.task_id = ?)
		  AND (? = '' OR COALESCE(NULLIF(t.project_id, ''), NULLIF(e.project_id, ''), '') IN ('', ?))
		  AND p.state <> ?
		  AND (p.state <> ? OR NOT EXISTS (
			SELECT 1 FROM workflow_cases c
			WHERE c.state = ? AND c.current_work_id = p.idempotency_key
			  AND NOT EXISTS (
				SELECT 1 FROM workflow_cases n
				WHERE n.mission_id = c.mission_id AND n.source = c.source AND n.object_id = c.object_id
				  AND julianday(n.revision_id) > julianday(c.revision_id))))
		ORDER BY t.task_id`,
		domain.TaskEligible, keyPrefix, keyPrefix, parentTaskID, parentTaskID, projectID, projectID,
		domain.TaskExecuting, domain.TaskEligible, Active)
	if err != nil {
		return nil, fmt.Errorf("list orphaned child tasks: %w", err)
	}
	defer rows.Close()
	var ids []domain.ID
	for rows.Next() {
		var id domain.ID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
