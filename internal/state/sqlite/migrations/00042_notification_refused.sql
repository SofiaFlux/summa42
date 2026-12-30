-- +goose Up
-- REFUSED: the receiver rejected the message for good. It is not sent again and
-- is shown to the Owner. SQLite cannot change a CHECK, so the table is rebuilt.
CREATE TABLE notification_outbox_new (
    event_key TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    message TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('PENDING', 'SENDING', 'DELIVERED', 'UNKNOWN', 'REFUSED')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
INSERT INTO notification_outbox_new (event_key, kind, message, state, attempts, last_error, created_at, updated_at)
SELECT event_key, kind, message, state, attempts, last_error, created_at, updated_at FROM notification_outbox;
DROP TABLE notification_outbox;
ALTER TABLE notification_outbox_new RENAME TO notification_outbox;
CREATE INDEX notification_outbox_state ON notification_outbox(state, created_at);

-- +goose Down
-- The older version has no REFUSED; UNKNOWN is its state that is never sent again.
CREATE TABLE notification_outbox_old (
    event_key TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    message TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('PENDING', 'SENDING', 'DELIVERED', 'UNKNOWN')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
INSERT INTO notification_outbox_old (event_key, kind, message, state, attempts, last_error, created_at, updated_at)
SELECT event_key, kind, message, CASE state WHEN 'REFUSED' THEN 'UNKNOWN' ELSE state END, attempts, last_error, created_at, updated_at FROM notification_outbox;
DROP TABLE notification_outbox;
ALTER TABLE notification_outbox_old RENAME TO notification_outbox;
CREATE INDEX notification_outbox_state ON notification_outbox(state, created_at);
