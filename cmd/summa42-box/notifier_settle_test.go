package main

import (
	"context"
	"testing"

	"github.com/SofiaFlux/summa42/internal/notify"
)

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
