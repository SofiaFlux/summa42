package main

import (
	"context"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/notify"
)

func (f *noticeFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.box.Store.DB().Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *noticeFixture) settle(key string, arrived bool) error {
	return notify.Settler{Store: f.box.Store, Clock: f.box.Clock, Execution: f.box.Execution, Operations: f.box.Operations}.Settle(context.Background(), key, arrived)
}

func TestOwnerSettlesUnknownNotification(t *testing.T) {
	f := newNoticeFixture(t)
	f.sender.outcomes = []notify.Outcome{notify.Unknown, notify.Unknown, notify.Refused}
	f.queue("a")
	f.deliver(notify.DeliveryResult{Unknown: 1})
	f.queue("b")
	f.deliver(notify.DeliveryResult{Unknown: 1})
	f.queue("c")
	f.deliver(notify.DeliveryResult{Refused: 1})
	f.deliver(notify.DeliveryResult{})
	f.sent(3)
	f.expect("c", "REFUSED", "ELIGIBLE", "CONFIRMED_NO_EFFECT")

	if err := f.settle("a", true); err != nil {
		t.Fatal(err)
	}
	f.deliver(notify.DeliveryResult{}) // closes the Task, sends nothing
	f.sent(3)
	f.expect("a", "DELIVERED", "SUCCEEDED", "CONFIRMED_EFFECT")

	if err := f.settle("b", false); err != nil {
		t.Fatal(err)
	}
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.sent(4)
	f.expect("b", "DELIVERED", "SUCCEEDED", "CONFIRMED_NO_EFFECT CONFIRMED_EFFECT")

	if err := f.settle("c", true); err == nil {
		t.Fatal("a message Discord refused was settled as arrived")
	}
	if err := f.settle("c", false); err != nil {
		t.Fatal(err)
	}
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.expect("c", "DELIVERED", "SUCCEEDED", "CONFIRMED_NO_EFFECT CONFIRMED_EFFECT")
	for _, key := range []string{"a", "missing"} {
		if err := f.settle(key, false); err == nil {
			t.Errorf("%s: settled again", key)
		}
	}
}

// A backup taken between Prepare and Dispatch holds a running Task and a
// prepared operation. The message arrived afterwards, and the Owner says so.
func TestArrivedAfterRestoreClosesARunningTask(t *testing.T) {
	f := newNoticeFixture(t)
	f.sender.outcomes = []notify.Outcome{notify.Unknown}
	f.queue("a")
	f.deliver(notify.DeliveryResult{Unknown: 1})
	f.exec(`UPDATE external_operations SET state = 'PREPARED'`)
	var task domain.ID
	if err := f.box.Store.DB().QueryRow(`SELECT task_id FROM tasks WHERE idempotency_key = 'notify:a'`).Scan(&task); err != nil {
		t.Fatal(err)
	}
	if _, err := f.box.Execution.StartAttempt(context.Background(), task, "owner-notifier", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := f.settle("a", true); err != nil {
		t.Fatal(err)
	}
	f.expect("a", "DELIVERED", "CANCELLED", "PREPARED")
}

func TestTaskThatCannotCloseDoesNotHoldUpOthers(t *testing.T) {
	f := newNoticeFixture(t)
	f.queue("a")
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.exec(`UPDATE tasks SET state = 'AWAITING_VERIFICATION', current_attempt_id = NULL WHERE idempotency_key = 'notify:a'`)
	f.queue("b")
	result, err := f.outbox.Deliver(context.Background(), f.sender, notifierBoundary(f.box))
	if err == nil || result != (notify.DeliveryResult{Delivered: 1}) {
		t.Fatalf("%+v %v, want b delivered and the open Task of a reported", result, err)
	}
	f.expect("b", "DELIVERED", "SUCCEEDED", "CONFIRMED_EFFECT")
}

func TestUsedUpBudgetIsVisibleAndRecovers(t *testing.T) {
	f := newNoticeFixture(t)
	ctx := context.Background()
	f.exec(`UPDATE resource_envelopes SET hard_limit = 1 WHERE envelope_id = ?`, notify.EnvelopeID)
	f.queue("a")
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.queue("b")
	if _, err := f.outbox.Deliver(ctx, f.sender, notifierBoundary(f.box)); err == nil {
		t.Fatal("sent without a budget")
	}
	f.sent(1)
	list, total, err := notify.Undelivered(ctx, f.box.Store)
	if err != nil || total != 1 || list[0].Key != "b" || list[0].State != "PENDING" || list[0].LastError == "" {
		t.Fatalf("status does not show the waiting message: %+v %d %v", list, total, err)
	}
	f.exec(`UPDATE resource_envelopes SET hard_limit = 2 WHERE envelope_id = ?`, notify.EnvelopeID)
	f.deliver(notify.DeliveryResult{Delivered: 1})
	if _, total, err := notify.Undelivered(ctx, f.box.Store); err != nil || total != 0 {
		t.Fatalf("still listed: %d %v", total, err)
	}
}
