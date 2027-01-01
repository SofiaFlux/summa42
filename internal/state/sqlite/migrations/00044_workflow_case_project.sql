-- +goose Up
-- F50: workflow_cases.project_id exists since 00040, but nothing wrote it, so
-- every case says project_default. Take a case's Project from its Tasks: the
-- one keyed by its current work and those keyed by its assessed works. A Task's
-- own project_id wins over its envelope's. A case whose Tasks name no Project,
-- or more than one, keeps project_default.
WITH named AS (
    SELECT w.case_id, COALESCE(NULLIF(t.project_id, ''), NULLIF(e.project_id, '')) AS project_id
    FROM (
        SELECT case_id, current_work_id AS work_id FROM workflow_cases
        UNION
        SELECT case_id, work_id FROM workflow_assessments
    ) w
    JOIN tasks t ON t.idempotency_key = w.work_id
    LEFT JOIN resource_envelopes e ON e.envelope_id = t.resource_envelope_id
), single AS (
    SELECT case_id, MIN(project_id) AS project_id
    FROM named
    WHERE project_id IS NOT NULL
    GROUP BY case_id
    HAVING COUNT(DISTINCT project_id) = 1
)
UPDATE workflow_cases
SET project_id = (SELECT s.project_id FROM single s WHERE s.case_id = workflow_cases.case_id)
WHERE case_id IN (SELECT case_id FROM single);

-- +goose Down
UPDATE workflow_cases SET project_id = 'project_default';
