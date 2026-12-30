package main

import (
	"context"
	"testing"

	"github.com/SofiaFlux/summa42/internal/control"
	"github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

func TestUnknownNotificationVisibleInStatus(t *testing.T) {
	cfg := initializedCollective(t)
	ctx := context.Background()
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	provider := boxStatusProvider{box: &runtime.Box{Store: store, CollectiveID: cfg.CollectiveID}}
	status, err := provider.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.UndeliveredCount != 0 || len(status.Undelivered) != 0 {
		t.Fatalf("quiet Collective: %+v", status)
	}
	for i, value := range []string{"PENDING", "DELIVERED", "UNKNOWN", "REFUSED"} {
		if _, err := store.DB().Exec(`INSERT INTO notification_outbox (event_key, kind, message, state, last_error, created_at, updated_at) VALUES (?, 'frozen', 'm', ?, 'why', 'c', ?)`, "key-"+value, value, i); err != nil {
			t.Fatal(err)
		}
	}
	if status, err = provider.Status(ctx); err != nil {
		t.Fatal(err)
	}
	want := []control.UndeliveredNotificationDTO{
		{EventKey: "key-REFUSED", Kind: "frozen", State: "REFUSED", UpdatedAt: "3", LastError: "why"},
		{EventKey: "key-UNKNOWN", Kind: "frozen", State: "UNKNOWN", UpdatedAt: "2", LastError: "why"},
	}
	if status.UndeliveredCount != 2 || len(status.Undelivered) != 2 || status.Undelivered[0] != want[0] || status.Undelivered[1] != want[1] {
		t.Fatalf("status: %+v", status)
	}
}
