-- +goose Up
CREATE TABLE proxy_usage (
    usage_id        TEXT PRIMARY KEY,
    attempt_id      TEXT NOT NULL REFERENCES attempts(attempt_id),
    task_id         TEXT NOT NULL REFERENCES tasks(task_id),
    reservation_id  TEXT NOT NULL UNIQUE REFERENCES resource_reservations(reservation_id),
    provider        TEXT NOT NULL,
    cost_control    TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('RESERVED', 'OK', 'UPSTREAM_ERROR', 'UNKNOWN')),
    input_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens   INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL
);

CREATE INDEX proxy_usage_attempt_created ON proxy_usage(attempt_id, created_at);

-- +goose Down
DROP INDEX IF EXISTS proxy_usage_attempt_created;
DROP TABLE IF EXISTS proxy_usage;
