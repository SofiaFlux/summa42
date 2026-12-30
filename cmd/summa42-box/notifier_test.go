package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/notify"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/policy"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// notifierSender answers with outcomes, one a call, and Delivered after that.
type notifierSender struct {
	sent     []string
	outcomes []notify.Outcome
}

func (s *notifierSender) Send(_ context.Context, message string) (notify.Outcome, string, error) {
	s.sent = append(s.sent, message)
	if len(s.outcomes) == 0 {
		return notify.Delivered, fmt.Sprintf("message-%d", len(s.sent)), nil
	}
	outcome := s.outcomes[0]
	s.outcomes = s.outcomes[1:]
	return outcome, "", errors.New("the channel failed")
}

// One notifier pass over a real Collective: the Owner freezes it through the
// emergency service, the notifier says so once, and later passes say nothing
// more about the same freeze.
func TestNotifierReportsAFreezeOnce(t *testing.T) {
	cfg := initializedCollective(t)
	ctx := context.Background()
	createNoticeEnvelope(t, cfg)
	sender := &notifierSender{}
	box, err := openNotifierBox(ctx, cfg, sender)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	store, boundary := box.Store, notifierBoundary(box)
	outbox := notify.NewOutbox(store, clock.System{})
	var log bytes.Buffer

	if err := notifierTick(ctx, store, outbox, sender, boundary, time.Now().UTC(), &log); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("a quiet Collective produced messages: %q", sender.sent)
	}

	if err := box.Emergency.TriggerBreakGlass(ctx, cfg.OwnerPrincipalID, "a reason that is not sent"); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 3; pass++ {
		if err := notifierTick(ctx, store, outbox, sender, boundary, time.Now().UTC(), &log); err != nil {
			t.Fatal(err)
		}
	}
	if len(sender.sent) != 1 || !strings.Contains(sender.sent[0], "FROZEN") {
		t.Fatalf("messages after a freeze and three passes: %q", sender.sent)
	}
	if strings.Contains(sender.sent[0], "a reason that is not sent") {
		t.Fatalf("the message carries the free-text reason: %q", sender.sent[0])
	}
	if !strings.Contains(log.String(), "queued=1 delivered=1") {
		t.Fatalf("log: %q", log.String())
	}
}

func TestNotifierFlags(t *testing.T) {
	if _, interval, once, err := parseNotifierFlags([]string{"--webhook-file", "/etc/summa42/discord_webhook"}); err != nil || interval != time.Minute || once {
		t.Fatalf("defaults: %v %v %v", interval, once, err)
	}
	for name, args := range map[string][]string{
		"no file":        {},
		"relative file":  {"--webhook-file", "discord_webhook"},
		"short interval": {"--webhook-file", "/w", "--interval", "1s"},
		"stray argument": {"--webhook-file", "/w", "extra"},
	} {
		if _, _, _, err := parseNotifierFlags(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func createNoticeEnvelope(t *testing.T, cfg localconfig.Config) {
	t.Helper()
	store, err := state.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	if _, err := store.DB().Exec(`INSERT INTO resource_envelopes (envelope_id, hard_limit, created_at) VALUES (?, 100, ?)`, notify.EnvelopeID, domain.FormatTime(time.Now())); err != nil {
		t.Fatal(err)
	}
}

// noticeFixture is the notifier over the real services of a Collective.
type noticeFixture struct {
	t      *testing.T
	box    *summa42runtime.Box
	outbox *notify.Outbox
	sender *notifierSender
}

func newNoticeFixture(t *testing.T) *noticeFixture {
	t.Helper()
	cfg := initializedCollective(t)
	createNoticeEnvelope(t, cfg)
	sender := &notifierSender{}
	box, err := openNotifierBox(context.Background(), cfg, sender)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Close() })
	return &noticeFixture{t: t, box: box, outbox: notify.NewOutbox(box.Store, box.Clock), sender: sender}
}

func (f *noticeFixture) queue(keys ...string) {
	f.t.Helper()
	for _, key := range keys {
		if _, err := f.outbox.Enqueue(context.Background(), []notify.Event{{Key: key, Kind: notify.KindContained, Subject: key, Code: "RESTRICTED"}}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *noticeFixture) deliver(want notify.DeliveryResult) {
	f.t.Helper()
	got, err := f.outbox.Deliver(context.Background(), f.sender, notifierBoundary(f.box))
	if err != nil || got != want {
		f.t.Fatalf("deliver: %+v %v, want %+v", got, err, want)
	}
}

// expect checks the row, the Task and the states of its operations in order.
func (f *noticeFixture) expect(key, row, task, operations string) {
	f.t.Helper()
	var gotRow, gotTask, gotOperations string
	if err := f.box.Store.DB().QueryRow(`
		SELECT n.state, COALESCE((SELECT state FROM tasks WHERE idempotency_key = 'notify:' || n.event_key), ''),
		       COALESCE((SELECT group_concat(state, ' ') FROM (SELECT o.state FROM external_operations o JOIN tasks t ON t.task_id = o.task_id
		                 WHERE t.idempotency_key = 'notify:' || n.event_key ORDER BY o.operation_sequence)), '')
		FROM notification_outbox n WHERE n.event_key = ?`, key).Scan(&gotRow, &gotTask, &gotOperations); err != nil {
		f.t.Fatal(err)
	}
	if gotRow != row || gotTask != task || gotOperations != operations {
		f.t.Fatalf("%s: row %s, Task %s, operations %q; want %s, %s, %q", key, gotRow, gotTask, gotOperations, row, task, operations)
	}
	var live int
	if err := f.box.Store.DB().QueryRow(`SELECT count(*) FROM attempts WHERE lease_state = 'ACTIVE'`).Scan(&live); err != nil || live != 0 {
		f.t.Fatalf("%d leases left open (%v)", live, err)
	}
}

func (f *noticeFixture) sent(want int) {
	f.t.Helper()
	if len(f.sender.sent) != want {
		f.t.Fatalf("sent %d messages, want %d: %q", len(f.sender.sent), want, f.sender.sent)
	}
}

func TestNotificationDeliveredThroughOperation(t *testing.T) {
	f := newNoticeFixture(t)
	f.queue("a", "b")
	f.deliver(notify.DeliveryResult{Delivered: 2})
	f.deliver(notify.DeliveryResult{})
	f.sent(2)
	f.expect("a", "DELIVERED", "SUCCEEDED", "CONFIRMED_EFFECT")
	var reference string
	if err := f.box.Store.DB().QueryRow(`SELECT provider_reference FROM external_operations ORDER BY created_at, operation_id LIMIT 1`).Scan(&reference); err != nil || !strings.HasPrefix(reference, "message-") {
		t.Fatalf("the operation does not hold the receiver's message ID: %q %v", reference, err)
	}
	if envelope, err := f.box.Resources.Envelope(context.Background(), notify.EnvelopeID); err != nil || envelope.Available != 98 {
		t.Fatalf("envelope: %+v %v", envelope, err)
	}
}

func TestNotificationIntentHasNoWebhookAddress(t *testing.T) {
	f := newNoticeFixture(t)
	f.sender.outcomes = []notify.Outcome{notify.Unknown}
	f.queue("a")
	f.deliver(notify.DeliveryResult{Unknown: 1})
	var intent string
	if err := f.box.Store.DB().QueryRow(`SELECT canonical_intent_json FROM effect_slots`).Scan(&intent); err != nil {
		t.Fatal(err)
	}
	if want := `{"event_key":"a","kind":"attempt-contained","message":"Summa42: attempt a was contained (RESTRICTED)."}`; intent != want {
		t.Fatalf("intent %s, want %s", intent, want)
	}
}

func TestNotificationNotSentIsRetriedInTheSameSlot(t *testing.T) {
	f := newNoticeFixture(t)
	f.sender.outcomes = []notify.Outcome{notify.NotSent}
	f.queue("a", "b")
	f.deliver(notify.DeliveryResult{NotSent: 1}) // the second waits for a working channel
	f.expect("a", "PENDING", "ELIGIBLE", "CONFIRMED_NO_EFFECT")
	f.deliver(notify.DeliveryResult{Delivered: 2})
	f.expect("a", "DELIVERED", "SUCCEEDED", "CONFIRMED_NO_EFFECT CONFIRMED_EFFECT")
}

// A lost answer is kept, shown and settled by the Owner, never looked up or
// sent again by the Box.
func TestLostNotificationAckIsReconciledNotDropped(t *testing.T) {
	f := newNoticeFixture(t)
	f.sender.outcomes = []notify.Outcome{notify.Unknown}
	f.queue("a")
	f.deliver(notify.DeliveryResult{Unknown: 1})
	f.deliver(notify.DeliveryResult{})
	f.sent(1)
	f.expect("a", "UNKNOWN", "ELIGIBLE", "OUTCOME_UNKNOWN")
	if _, total, err := notify.Undelivered(context.Background(), f.box.Store); err != nil || total != 1 {
		t.Fatalf("undelivered: %d %v", total, err)
	}
}

// A run that stopped between the operation and the row leaves the row SENDING.
// The row then takes what its operation says.
func TestCrashAfterDispatchFollowsOperation(t *testing.T) {
	for _, test := range []struct {
		operation, row string
		sentAgain      int
	}{
		{"CONFIRMED_EFFECT", "DELIVERED", 0},
		{"DISPATCHED", "UNKNOWN", 0},
		{"OUTCOME_UNKNOWN", "UNKNOWN", 0},
		{"CONFIRMED_NO_EFFECT", "DELIVERED", 1},
	} {
		t.Run(test.operation, func(t *testing.T) {
			f := newNoticeFixture(t)
			f.sender.outcomes = []notify.Outcome{notify.Unknown}
			f.queue("a")
			f.deliver(notify.DeliveryResult{Unknown: 1})
			for _, statement := range []string{
				`UPDATE external_operations SET state = '` + test.operation + `'`,
				`UPDATE notification_outbox SET state = 'SENDING'`,
			} {
				if _, err := f.box.Store.DB().Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			f.deliver(notify.DeliveryResult{Delivered: test.sentAgain})
			f.sent(1 + test.sentAgain)
			var row string
			if err := f.box.Store.DB().QueryRow(`SELECT state FROM notification_outbox`).Scan(&row); err != nil || row != test.row {
				t.Fatalf("row %s, want %s (%v)", row, test.row, err)
			}
		})
	}
}

func TestOtherKindsWaitWhileFrozen(t *testing.T) {
	f := newNoticeFixture(t)
	ctx := context.Background()
	owner := f.box.Emergency
	ownerID := domain.ID("")
	if err := f.box.Store.DB().QueryRow(`SELECT owner_principal_id FROM collective_metadata`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	f.queue("a") // queued before the freeze, so it is older than the message about it
	if err := owner.TriggerBreakGlass(ctx, ownerID, "stop"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.outbox.Enqueue(ctx, []notify.Event{{Key: "frozen:t", Kind: notify.KindFrozen}}); err != nil {
		t.Fatal(err)
	}
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.deliver(notify.DeliveryResult{})
	f.sent(1)
	if !strings.Contains(f.sender.sent[0], "FROZEN") {
		t.Fatalf("sent while frozen: %q", f.sender.sent)
	}
	f.expect("a", "PENDING", "", "")
	f.expect("frozen:t", "DELIVERED", "", "")
	if err := owner.ResumeSystem(ctx, ownerID, "go"); err != nil {
		t.Fatal(err)
	}
	f.deliver(notify.DeliveryResult{Delivered: 1})
	f.expect("a", "DELIVERED", "SUCCEEDED", "CONFIRMED_EFFECT")
}

// A policy that wants an approval for every message must not make the notifier
// report its own approvals for ever.
func TestApprovalPolicyDoesNotLoop(t *testing.T) {
	cfg := initializedCollective(t)
	createNoticeEnvelope(t, cfg)
	ctx := context.Background()
	sender := &notifierSender{}
	engine := policy.NewOPAEngine(policy.OPAConfig{ModuleName: "ask.rego", PolicySetID: "policy_ask", Module: `package summa42

decision := {"outcome": "REQUIRE_APPROVAL", "required_approvals": [input.owner_principal_id], "reason_codes": ["ask"]}
`})
	box, err := summa42runtime.Open(ctx, summa42runtime.Config{
		StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath, CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine: engine, OperationProviders: []operations.Provider{notify.NewProvider(sender)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	metadata, err := engine.Metadata()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Store.DB().Exec(`UPDATE policy_sets SET policy_set_id = ?, policy_hash = ? WHERE active = 1`, metadata.PolicySetID, metadata.PolicySetHash); err != nil {
		t.Fatal(err)
	}
	f := &noticeFixture{t: t, box: box, outbox: notify.NewOutbox(box.Store, box.Clock), sender: sender}
	f.queue("a")
	f.deliver(notify.DeliveryResult{Refused: 1})
	f.sent(0)
	events, err := notify.Collect(ctx, box.Store, time.Now().UTC())
	if err != nil || len(events) != 0 {
		t.Fatalf("the notifier reports its own approval: %+v %v", events, err)
	}
	f.deliver(notify.DeliveryResult{})
	var approvals int
	if err := box.Store.DB().QueryRow(`SELECT count(*) FROM approval_requests`).Scan(&approvals); err != nil || approvals != 1 {
		t.Fatalf("%d approvals (%v)", approvals, err)
	}
}

func TestNotifierNeedsItsEnvelope(t *testing.T) {
	cfg := initializedCollective(t)
	_, err := openNotifierBox(context.Background(), cfg, &notifierSender{})
	if err == nil || !strings.Contains(err.Error(), "summa42 envelope create "+string(notify.EnvelopeID)) {
		t.Fatalf("started without a budget, or without saying how to create it: %v", err)
	}
}
