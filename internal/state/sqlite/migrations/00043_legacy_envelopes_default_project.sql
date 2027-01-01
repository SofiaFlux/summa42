-- +goose Up
-- F30 (C8.md:21): migration 00040 tagged only envelope_project_default.
-- Legacy rootless envelopes stayed project_id NULL, so their tasks resolved
-- to no Project and every Project gate (lease, scheduler filter, pause
-- revocation) skipped them, while intake filed their board cards under
-- project_default. Adopt them into the default Project. The Collective
-- root itself stays projectless, and envelopes that already carry a
-- Project (including other Projects' envelopes) are untouched.
UPDATE resource_envelopes
SET project_id = 'project_default'
WHERE project_id IS NULL
  AND envelope_id <> 'envelope_collective_root'
  AND (parent_envelope_id IS NULL OR parent_envelope_id = 'envelope_collective_root');

-- +goose Down
UPDATE resource_envelopes
SET project_id = NULL
WHERE project_id = 'project_default'
  AND envelope_id <> 'envelope_project_default'
  AND (parent_envelope_id IS NULL OR parent_envelope_id = 'envelope_collective_root');
