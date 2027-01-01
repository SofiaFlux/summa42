package workflowcase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// defaultProjectID is project.DefaultProjectID and the column default of
// workflow_cases.project_id; importing internal/project would be a cycle.
const defaultProjectID domain.ID = "project_default"

// ErrCaseOfOtherProject refuses work on a case that belongs to another
// Project. The Project of a case never changes (F50).
var ErrCaseOfOtherProject = errors.New("workflow case belongs to another Project")

// RequireProject returns ErrCaseOfOtherProject when projectID is set and is not
// the case's Project. An empty projectID is an unscoped caller.
func (c Case) RequireProject(projectID domain.ID) error {
	if projectID == "" || c.ProjectID == projectID {
		return nil
	}
	return fmt.Errorf("%w: case %s is of %s, not %s", ErrCaseOfOtherProject, c.ID, c.ProjectID, projectID)
}

// EnvelopeProject is the Project of the cases created under an envelope: the
// envelope's own, or the default Project when it names none. An unknown
// envelope is an error, never the default.
func (s *Service) EnvelopeProject(ctx context.Context, envelopeID domain.ID) (domain.ID, error) {
	if s == nil || s.store == nil {
		return "", errors.New("workflow case service is not configured")
	}
	return envelopeProject(ctx, s.store.DB(), envelopeID)
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func envelopeProject(ctx context.Context, q rowQuerier, envelopeID domain.ID) (domain.ID, error) {
	var id domain.ID
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(project_id, ''), ?) FROM resource_envelopes WHERE envelope_id = ?`,
		defaultProjectID, envelopeID).Scan(&id); err != nil {
		return "", fmt.Errorf("resolve Project of envelope %s: %w", envelopeID, err)
	}
	return id, nil
}
