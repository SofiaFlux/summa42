package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestNotificationRefusedMigrationRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	db := store.DB()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations, goose.WithTableName("schema_migrations"))
	if err != nil {
		t.Fatal(err)
	}
	insert := func(key, value string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO notification_outbox (event_key, kind, message, state, attempts, last_error, created_at, updated_at) VALUES (?, 'frozen', 'm', ?, 2, 'e', 'c', 'u')`, key, value)
		return err
	}
	rows := func() (count int) {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_outbox WHERE kind='frozen' AND message='m' AND attempts=2 AND last_error='e' AND created_at='c' AND updated_at='u'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	stateOf := func(key string) (value string) {
		if err := db.QueryRowContext(ctx, `SELECT state FROM notification_outbox WHERE event_key = ?`, key).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}

	if _, err := provider.DownTo(ctx, 41); err != nil {
		t.Fatalf("down to v41: %v", err)
	}
	for _, value := range []string{"PENDING", "SENDING", "DELIVERED", "UNKNOWN"} {
		if err := insert(value, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := insert("refused", "REFUSED"); err == nil {
		t.Fatal("v41 accepted REFUSED")
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up: %v", err)
	}
	for _, value := range []string{"PENDING", "SENDING", "DELIVERED", "UNKNOWN"} {
		if got := stateOf(value); got != value {
			t.Errorf("%s became %s", value, got)
		}
	}
	if err := insert("refused", "REFUSED"); err != nil {
		t.Fatalf("REFUSED after the upgrade: %v", err)
	}
	if got := rows(); got != 5 {
		t.Fatalf("%d complete rows after up, want 5", got)
	}
	// Going back must not lose the row or make it look sendable.
	if _, err := provider.DownTo(ctx, 41); err != nil {
		t.Fatalf("down with a refused row: %v", err)
	}
	if got := stateOf("refused"); got != "UNKNOWN" || rows() != 5 {
		t.Fatalf("refused row after down: %s, %d rows", got, rows())
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
