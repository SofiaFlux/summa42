package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestProxyUsageMigrationRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "proxy_usage_roundtrip.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	db := store.DB()

	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='proxy_usage'`).Scan(&count); err != nil {
		t.Fatalf("check proxy_usage table: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected proxy_usage table to exist, count=%d", count)
	}

	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations, goose.WithTableName("schema_migrations"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := provider.DownTo(ctx, 40); err != nil {
		t.Fatalf("down to v40: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='proxy_usage'`).Scan(&count); err != nil {
		t.Fatalf("check proxy_usage after down: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected proxy_usage to be dropped after rollback, count=%d", count)
	}

	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("re-apply up: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='proxy_usage'`).Scan(&count); err != nil {
		t.Fatalf("check proxy_usage after re-up: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected proxy_usage table after re-up, count=%d", count)
	}
}
