// Package notify tells the Owner that something needs them: an approval
// waits, a case is held, a pull request is ready, the Collective is frozen or
// in safe mode, a budget is nearly used, a backup failed (development plan, card M3-T3).
//
// Two rules shape it.
//
// A message carries identifiers and words from a closed list only: never
// repository content and never text a model wrote. A reason written by a
// model, sent to a webhook, would be a way out of the Collective that a model
// controls. Message is the only place text is assembled, and it takes its
// words from this file.
//
// Every message is an external operation (see boundary.go) except the two that
// say the Collective stopped: it dispatches no operation then (directKinds).
//
// An event is delivered at most once. Events are queued under a key that names
// what happened. A row is marked SENDING before the message leaves; if the
// outcome of the send is not known (a timeout after the request went out, a
// crash, a server error), the row becomes UNKNOWN and is not sent again. A
// message the receiver rejects for good becomes REFUSED. Only a send that
// definitely did not arrive and may still succeed is retried. `summa42 status`
// shows the UNKNOWN and REFUSED rows.
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/emergency"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

// Kinds of event, the closed list.
const (
	KindApprovalWaiting = "approval-waiting"
	KindCaseBlocked     = "case-blocked"
	KindCaseReady       = "case-ready"
	KindFrozen          = "frozen"
	KindSafeMode        = "safe-mode"
	KindSafeModeSoon    = "safe-mode-soon"
	KindBudgetLow       = "budget-low"
	KindContained       = "attempt-contained"
	KindBackupFailed    = "backup-failed"
)

// SafeModeWarning is how long before the Owner's horizon the warning fires.
const SafeModeWarning = 24 * time.Hour

// BudgetLowPercent is the share of an envelope that must be used for the
// budget warning.
const BudgetLowPercent = 80

// Event is something the Owner should know. Only identifiers and codes.
type Event struct {
	Key  string // names what happened; an event with the same key is queued once
	Kind string
	// Identifiers, as recorded by the Box or given by the source system (a
	// case ID, an approval ID, "owner/name#123"). Never model text.
	Subject string
	Object  string
	// Code is a word from blockCodes for a held case; a count or a time for
	// the others, formatted by this package.
	Code string
}

// identifierText keeps an identifier to characters identifiers are made of,
// so even a hostile object ID cannot carry a sentence or a mention.
func identifierText(value string) string {
	var out strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("_-./#:", r):
			out.WriteRune(r)
		}
		if out.Len() >= 120 {
			break
		}
	}
	return out.String()
}

// directKinds are the messages sent without an external operation. A frozen or
// safe-mode Collective dispatches none, and these two say that it stopped. The
// Owner allowed exactly these two on 2026-12-30 (F44 decision 9); their text is
// fixed and names nothing. Adding a third needs a new Owner decision.
var directKinds = map[string]bool{KindFrozen: true, KindSafeMode: true}

// messageForms is the only source of message text. The words in braces are
// replaced with identifiers.
var messageForms = map[string]string{
	KindApprovalWaiting: "Summa42: approval {subject} is waiting ({object}). Run: summa42 approvals",
	KindCaseBlocked:     "Summa42: case {subject} for {object} is held ({code}). Run: summa42 case report {subject}",
	KindCaseReady:       "Summa42: case {subject} for {object} has a draft pull request ready for your review.",
	KindFrozen:          "Summa42: break glass is FROZEN. No work starts until: summa42 emergency resume",
	KindSafeMode:        "Summa42: the dead man switch is in SAFE MODE. New work waits for: summa42 emergency heartbeat",
	KindSafeModeSoon:    "Summa42: safe mode begins at {code} unless you run: summa42 emergency heartbeat",
	KindBudgetLow:       "Summa42: envelope {subject} has used {code} percent of its limit. Run: summa42 envelope list",
	KindContained:       "Summa42: attempt {subject} was contained ({code}).",
	KindBackupFailed:    "Summa42: a backup failed ({code}). Run it again to see the error: summa42 backup create <directory>",
}

// Message is the text sent for an event.
func (e Event) Message() string {
	form, known := messageForms[e.Kind]
	if !known {
		return "Summa42: an event of an unknown kind was recorded."
	}
	return strings.NewReplacer("{subject}", identifierText(e.Subject), "{object}", identifierText(e.Object), "{code}", identifierText(e.Code)).Replace(form)
}

var messagePatterns = func() map[string]*regexp.Regexp {
	patterns := map[string]*regexp.Regexp{}
	for kind, form := range messageForms {
		pattern := regexp.QuoteMeta(form)
		for _, word := range []string{"{subject}", "{object}", "{code}"} {
			pattern = strings.ReplaceAll(pattern, regexp.QuoteMeta(word), `[A-Za-z0-9_./#:-]{0,120}`)
		}
		patterns[kind] = regexp.MustCompile(`\A` + pattern + `\z`)
	}
	return patterns
}()

// fromClosedList reports whether Message could have built this text.
func fromClosedList(kind, message string) bool {
	pattern := messagePatterns[kind]
	return pattern != nil && pattern.MatchString(message)
}

// BackupFailed is the event for a failed backup step, once per UTC day. It is
// queued by the backup command itself: nothing in the state shows the failure.
func BackupFailed(step string, now time.Time) Event {
	return Event{Key: "backup-failed:" + now.UTC().Format(time.DateOnly) + ":" + step, Kind: KindBackupFailed, Code: step}
}

// blockCodes maps the head of a recorded hold reason to a word. The reason's
// free text (a reviewer's sentence, an error) is never copied.
var blockCodes = []struct{ head, code string }{
	{"plan-review:fallback:", "plan-review-by-replacement-reviewer"},
	{"plan-review:REVISE", "plan-review-revise"},
	{"plan-review:BLOCK", "plan-review-block"},
	{"plan-review:implementation-grant-missing", "no-implementation-grant"},
	{"plan-review:stale-base", "plan-on-stale-base"},
	{"plan-review", "plan-review-held"},
	{"code-review:fallback:", "code-review-by-replacement-reviewer"},
	{"code-review:REVISE", "code-review-revise"},
	{"code-review:BLOCK", "code-review-block"},
	{"code-review", "code-review-held"},
	{"implementation-failed", "implementation-failed"},
	{"maximum steps exhausted", "step-limit"},
	{"remaining budget exhausted", "budget-exhausted"},
	{"no progress detected", "no-progress"},
	{"superseded", "superseded-by-newer-revision"},
}

func blockCode(reason string) string {
	for _, entry := range blockCodes {
		if strings.HasPrefix(reason, entry.head) {
			return entry.code
		}
	}
	return "other"
}

// Collect reads what currently needs the Owner. It only reads.
func Collect(ctx context.Context, store *state.Store, now time.Time) ([]Event, error) {
	if store == nil {
		return nil, errors.New("notify: store is required")
	}
	db := store.DB()
	var events []Event

	rows, err := db.QueryContext(ctx, `
		SELECT approval_id, subject_kind FROM approval_requests r
		WHERE state = 'PENDING' AND NOT EXISTS (
			SELECT 1 FROM external_operations o WHERE o.approval_id = r.approval_id AND o.provider = ?)
		ORDER BY created_at`, ProviderName) // a message about a message would never end
	if err != nil {
		return nil, fmt.Errorf("notify: pending approvals: %w", err)
	}
	for rows.Next() {
		var id, subjectKind string
		if err := rows.Scan(&id, &subjectKind); err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, Event{Key: "approval:" + id, Kind: KindApprovalWaiting, Subject: id, Object: subjectKind})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.QueryContext(ctx, `
		SELECT c.case_id, c.object_id, c.state, c.updated_at,
		       COALESCE((SELECT a.result_json FROM workflow_assessments a WHERE a.case_id = c.case_id ORDER BY a.created_at DESC, a.rowid DESC LIMIT 1), '')
		FROM workflow_cases c WHERE c.state IN ('BLOCKED', 'READY_FOR_VERIFICATION') ORDER BY c.updated_at`)
	if err != nil {
		return nil, fmt.Errorf("notify: cases: %w", err)
	}
	for rows.Next() {
		var id, object, caseState, updatedAt, resultJSON string
		if err := rows.Scan(&id, &object, &caseState, &updatedAt, &resultJSON); err != nil {
			rows.Close()
			return nil, err
		}
		if caseState == "READY_FOR_VERIFICATION" {
			events = append(events, Event{Key: "case-ready:" + id, Kind: KindCaseReady, Subject: id, Object: object})
			continue
		}
		var result struct {
			Decision struct{ Reason string }
		}
		_ = json.Unmarshal([]byte(resultJSON), &result)
		code := blockCode(result.Decision.Reason)
		if code == "superseded-by-newer-revision" {
			continue // a newer revision of the same issue carries on; nothing to do
		}
		events = append(events, Event{Key: "case-blocked:" + id + ":" + updatedAt, Kind: KindCaseBlocked, Subject: id, Object: object, Code: code})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var breakGlass string
	var frozenAt sql.NullString
	err = db.QueryRowContext(ctx, `SELECT break_glass_state, frozen_at FROM emergency_controls WHERE singleton = 1`).Scan(&breakGlass, &frozenAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("notify: break glass: %w", err)
	}
	if err == nil && breakGlass == "FROZEN" {
		events = append(events, Event{Key: "frozen:" + frozenAt.String, Kind: KindFrozen})
	}

	var deadMan, lastHeartbeat string
	var timeoutSeconds int
	err = db.QueryRowContext(ctx, `SELECT state, last_heartbeat_at, heartbeat_timeout_seconds FROM dead_man_switch WHERE singleton = 1`).Scan(&deadMan, &lastHeartbeat, &timeoutSeconds)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("notify: dead man switch: %w", err)
	}
	if err == nil {
		heartbeat, parseErr := time.Parse(time.RFC3339Nano, lastHeartbeat)
		horizon := heartbeat.Add(time.Duration(timeoutSeconds) * time.Second)
		switch {
		case deadMan == "SAFE_MODE" || (parseErr == nil && !now.Before(horizon)):
			events = append(events, Event{Key: "safe-mode:" + lastHeartbeat, Kind: KindSafeMode})
		case parseErr == nil && horizon.Sub(now) <= SafeModeWarning && time.Duration(timeoutSeconds)*time.Second > SafeModeWarning:
			events = append(events, Event{Key: "safe-mode-soon:" + lastHeartbeat, Kind: KindSafeModeSoon, Code: horizon.UTC().Format("2006-01-02T15:04Z")})
		}
	}

	rows, err = db.QueryContext(ctx, `
		SELECT e.envelope_id, e.hard_limit,
		       COALESCE(SUM(CASE WHEN r.state = 'SETTLED' THEN r.settled_amount WHEN r.state IN ('HELD', 'UNRESOLVED') THEN r.reserved_amount ELSE 0 END), 0)
		FROM resource_envelopes e LEFT JOIN resource_reservations r ON r.envelope_id = e.envelope_id
		GROUP BY e.envelope_id, e.hard_limit ORDER BY e.envelope_id`)
	if err != nil {
		return nil, fmt.Errorf("notify: envelopes: %w", err)
	}
	for rows.Next() {
		var id string
		var limit, used int64
		if err := rows.Scan(&id, &limit, &used); err != nil {
			rows.Close()
			return nil, err
		}
		if limit > 0 && used*100 >= limit*BudgetLowPercent {
			events = append(events, Event{Key: fmt.Sprintf("budget-low:%s:%d", id, limit), Kind: KindBudgetLow, Subject: id, Code: fmt.Sprintf("%d", used*100/limit)})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.QueryContext(ctx, `SELECT attempt_id, ladder_state FROM attempt_containments WHERE ladder_state IN ('RESTRICTED', 'SUSPECTED_ROGUE') ORDER BY updated_at`)
	if err != nil {
		return nil, fmt.Errorf("notify: containments: %w", err)
	}
	for rows.Next() {
		var attempt, ladder string
		if err := rows.Scan(&attempt, &ladder); err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, Event{Key: "contained:" + attempt + ":" + ladder, Kind: KindContained, Subject: attempt, Code: ladder})
	}
	rows.Close()
	return events, rows.Err()
}

// Outcome is what a sender knows about one send.
type Outcome int

const (
	// Delivered: the receiver confirmed it.
	Delivered Outcome = iota
	// NotSent: the message definitely did not arrive; it may be sent again.
	NotSent
	// Unknown: it may or may not have arrived; it is not sent again.
	Unknown
	// Refused: the receiver rejected it for good; it is not sent again.
	Refused
)

// Sender delivers one message to the Owner. The text it returns is the
// receiver's ID of a delivered message.
type Sender interface {
	Send(ctx context.Context, message string) (Outcome, string, error)
}

// Outbox is the durable queue of notifications.
type Outbox struct {
	store *state.Store
	clock clock.Clock
}

func NewOutbox(store *state.Store, clk clock.Clock) *Outbox {
	return &Outbox{store: store, clock: clk}
}

// Enqueue records the events that are not queued yet and returns how many
// were new.
func (o *Outbox) Enqueue(ctx context.Context, events []Event) (int, error) {
	added := 0
	stamp := domain.FormatTime(o.clock.Now())
	for _, event := range events {
		if strings.TrimSpace(event.Key) == "" {
			return added, errors.New("notify: event without a key")
		}
		result, err := o.store.DB().ExecContext(ctx, `INSERT OR IGNORE INTO notification_outbox (event_key, kind, message, state, created_at, updated_at) VALUES (?, ?, ?, 'PENDING', ?, ?)`,
			event.Key, event.Kind, event.Message(), stamp, stamp)
		if err != nil {
			return added, fmt.Errorf("notify: enqueue %s: %w", event.Key, err)
		}
		if n, _ := result.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, nil
}

// DeliveryResult counts what one Deliver did.
type DeliveryResult struct {
	Delivered, NotSent, Unknown, Refused int
}

// UndeliveredMessage is an outbox row the Owner may never have received: it is
// UNKNOWN or REFUSED, or PENDING after a try that failed.
type UndeliveredMessage struct {
	Key, Kind, State, UpdatedAt, LastError string
}

// undeliveredShown bounds the rows Undelivered returns.
const undeliveredShown = 20

// Undelivered returns the latest such messages, newest first, and how many
// there are in all. A PENDING one says why nothing goes out, for example that
// the budget for notifications is used up.
func Undelivered(ctx context.Context, store *state.Store) (latest []UndeliveredMessage, total int, err error) {
	if store == nil {
		return nil, 0, errors.New("notify: store is required")
	}
	const from = ` FROM notification_outbox WHERE state IN ('UNKNOWN', 'REFUSED') OR (state = 'PENDING' AND last_error <> '')`
	if err := store.DB().QueryRowContext(ctx, `SELECT count(*)`+from).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("notify: count undelivered: %w", err)
	}
	rows, err := store.DB().QueryContext(ctx, `SELECT event_key, kind, state, updated_at, last_error`+from+` ORDER BY updated_at DESC, event_key LIMIT ?`, undeliveredShown)
	if err != nil {
		return nil, 0, fmt.Errorf("notify: read undelivered: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m UndeliveredMessage
		if err := rows.Scan(&m.Key, &m.Kind, &m.State, &m.UpdatedAt, &m.LastError); err != nil {
			return nil, 0, err
		}
		latest = append(latest, m)
	}
	return latest, total, rows.Err()
}

// Deliver sends the pending messages: first the two direct kinds, then the
// others through the boundary, oldest first. It stops at the first message that
// is not delivered: the channel is in trouble, and the others are not spent on
// it. While the emergency controls refuse external operations the others wait.
func (o *Outbox) Deliver(ctx context.Context, sender Sender, boundary *Boundary) (DeliveryResult, error) {
	var result DeliveryResult
	if sender == nil || boundary == nil {
		return result, errors.New("notify: sender and boundary are required")
	}
	if err := o.recoverInterrupted(ctx); err != nil {
		return result, err
	}
	direct, err := o.read(ctx, `state = 'PENDING' AND kind IN (?, ?)`, KindFrozen, KindSafeMode)
	if err != nil {
		return result, err
	}
	for _, item := range direct {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err := o.move(ctx, item.EventKey, "PENDING", "SENDING", ""); err != nil {
			return result, err
		}
		next, detail := "REFUSED", "the message is not from the closed list"
		if directKinds[item.Kind] && fromClosedList(item.Kind, item.Message) {
			outcome, _, sendErr := sender.Send(ctx, item.Message)
			if next, detail = outcome.rowState(), ""; sendErr != nil {
				detail = oneLineError(sendErr)
			}
		}
		if err := o.move(ctx, item.EventKey, "SENDING", next, detail); err != nil {
			return result, err
		}
		if result.count(next); next != "DELIVERED" {
			return result, nil
		}
	}

	err = boundary.Emergency.CheckExecutionAllowed(ctx, "external_operation")
	if errors.Is(err, emergency.ErrBreakGlassFrozen) || errors.Is(err, emergency.ErrSafeModeRestricted) {
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("notify: emergency state: %w", err)
	}
	queue, err := o.read(ctx, `state = 'PENDING' AND kind NOT IN (?, ?)`, KindFrozen, KindSafeMode)
	if err != nil {
		return result, err
	}
	// A delivered message whose Task was not closed: a crash, a freeze right
	// after the send, or the Owner's answer. Nothing is sent for these.
	unclosed, err := o.read(ctx, `state = 'DELIVERED' AND EXISTS (SELECT 1 FROM tasks t
		JOIN external_operations e ON e.task_id = t.task_id AND e.state = 'CONFIRMED_EFFECT'
		WHERE t.idempotency_key = 'notify:' || event_key AND t.state IN ('ELIGIBLE', 'EXECUTING', 'AWAITING_VERIFICATION'))`)
	if err != nil {
		return result, err
	}
	// One that cannot be closed is reported, but does not hold up the others.
	var closeErrs []error
	for _, item := range unclosed {
		if _, _, err := boundary.send(ctx, item, func() error { return errors.New("the message was delivered already") }); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("notify: close the Task of %s: %w", item.EventKey, err))
		}
	}
	return result, errors.Join(o.deliverQueue(ctx, queue, boundary, &result), errors.Join(closeErrs...))
}

// deliverQueue sends messages through the boundary until one is not delivered.
func (o *Outbox) deliverQueue(ctx context.Context, queue []Intent, boundary *Boundary, result *DeliveryResult) error {
	for _, item := range queue {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		from := "PENDING"
		next, detail := "REFUSED", "the message is not from the closed list"
		var sendErr error
		if fromClosedList(item.Kind, item.Message) {
			next, detail, sendErr = boundary.send(ctx, item, func() error {
				err := o.move(ctx, item.EventKey, "PENDING", "SENDING", "")
				if err == nil {
					from = "SENDING"
				}
				return err
			})
		}
		if next == "" {
			next, detail = "PENDING", oneLineError(sendErr)
		}
		if err := o.move(ctx, item.EventKey, from, next, detail); err != nil {
			return err
		}
		if result.count(next); sendErr != nil {
			return fmt.Errorf("notify: send %s: %w", item.EventKey, sendErr)
		}
		if next != "DELIVERED" {
			return nil
		}
	}
	return nil
}

// recoverInterrupted settles rows an earlier run left SENDING. With an
// operation the row takes its state. Without one the message went the direct
// way: whether it arrived is not known, so it is not sent again.
func (o *Outbox) recoverInterrupted(ctx context.Context) error {
	rows, err := o.read(ctx, `state = 'SENDING'`)
	if err != nil {
		return err
	}
	for _, item := range rows {
		op, found, err := latestOperation(ctx, o.store, item.EventKey)
		if err != nil {
			return fmt.Errorf("notify: operation of %s: %w", item.EventKey, err)
		}
		next, detail := "UNKNOWN", "interrupted while sending"
		if found {
			next, detail = rowFor(op)
		}
		if err := o.move(ctx, item.EventKey, "SENDING", next, detail); err != nil {
			return err
		}
	}
	return nil
}

// read returns the oldest rows that match a condition written in this file.
func (o *Outbox) read(ctx context.Context, where string, args ...any) ([]Intent, error) {
	rows, err := o.store.DB().QueryContext(ctx, `SELECT event_key, kind, message FROM notification_outbox WHERE `+where+` ORDER BY created_at, event_key LIMIT 50`, args...)
	if err != nil {
		return nil, fmt.Errorf("notify: read outbox: %w", err)
	}
	defer rows.Close()
	var items []Intent
	for rows.Next() {
		var item Intent
		if err := rows.Scan(&item.EventKey, &item.Kind, &item.Message); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// move changes the state of one row, and fails if another process already did.
// Entering SENDING counts as an attempt. The write must not be lost to a
// cancelled context: the message may have left.
func (o *Outbox) move(ctx context.Context, eventKey, from, to, detail string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	result, err := o.store.DB().ExecContext(ctx, `UPDATE notification_outbox
		SET state = ?, last_error = ?, updated_at = ?, attempts = attempts + (? = 'SENDING')
		WHERE event_key = ? AND state = ?`, to, detail, domain.FormatTime(o.clock.Now()), to, eventKey, from)
	if err != nil {
		return fmt.Errorf("notify: mark %s %s: %w", eventKey, to, err)
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return fmt.Errorf("notify: %s is no longer %s; is a second notifier running?", eventKey, from)
	}
	return nil
}

func (outcome Outcome) rowState() string {
	switch outcome {
	case Delivered:
		return "DELIVERED"
	case NotSent:
		return "PENDING"
	case Refused:
		return "REFUSED"
	}
	return "UNKNOWN"
}

func (r *DeliveryResult) count(rowState string) {
	switch rowState {
	case "DELIVERED":
		r.Delivered++
	case "PENDING":
		r.NotSent++
	case "REFUSED":
		r.Refused++
	default:
		r.Unknown++
	}
}

func oneLineError(err error) string {
	text := strings.Join(strings.Fields(err.Error()), " ")
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}
