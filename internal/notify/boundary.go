package notify

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/resources"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/verification"
)

// Every message except the two in directKinds is an external operation: a Task
// with its own authority, a policy decision, a reservation, one dispatch. The
// operation is the truth about the message and the outbox row follows it, so a
// crash between the two is settled by reading the operation.

const (
	// ProviderName is the operation provider that sends Owner notifications.
	ProviderName = "owner-notification"
	// Capability is required by a notification Task and is its whole
	// authority. No worker offers it, so only the notifier runs these Tasks.
	Capability = "owner.notify"
	// EnvelopeID is the budget notifications spend: one unit a message. It is
	// never a Project's, or "the budget is nearly used" could not be sent.
	EnvelopeID domain.ID = "envelope_owner_notice"

	descriptorType   = "owner.notification.v1"
	slotKey          = "notification"
	executorKind     = "owner-notifier"
	verifierID       = "owner-notification-receipt"
	evidenceKind     = "OWNER_NOTIFICATION_RECEIPT"
	leaseDuration    = 2 * time.Minute
	refusedReference = "refused: "
)

// Intent is the canonical intent of one notification. It never holds the
// address the message goes to.
type Intent struct {
	EventKey string `json:"event_key"`
	Kind     string `json:"kind"`
	Message  string `json:"message"`
}

func (Intent) DescriptorType() string { return descriptorType }

// Provider sends a notification as an external operation.
type Provider struct{ sender Sender }

func NewProvider(sender Sender) *Provider { return &Provider{sender: sender} }

func (*Provider) Name() string                              { return ProviderName }
func (*Provider) Capability() string                        { return Capability }
func (*Provider) EnforcementLevel() domain.EnforcementLevel { return domain.EnforcementEnforced }
func (*Provider) AdapterVersion() string                    { return "owner-notification-v1" }
func (*Provider) AdapterVersionSemanticallyRelevant() bool  { return false }
func (*Provider) MinimumRisk() string                       { return "LOW" }
func (*Provider) SettleWindow() time.Duration               { return 0 }

// CanonicalIntent refuses any text Event.Message would not build, so no other
// caller can use this provider to send free text.
func (*Provider) CanonicalIntent(descriptor operations.IntentDescriptor) ([]byte, error) {
	intent, ok := descriptor.(Intent)
	if !ok {
		return nil, fmt.Errorf("owner notification provider does not own descriptor %T", descriptor)
	}
	if strings.TrimSpace(intent.EventKey) == "" || !fromClosedList(intent.Kind, intent.Message) {
		return nil, errors.New("a notification needs an event key and a message from the closed list")
	}
	return json.Marshal(intent)
}

func (*Provider) CostProfile(operations.IntentDescriptor) (operations.CostProfile, error) {
	return operations.CostProfile{MaxExposure: 1, Enforceability: resources.Enforceability{
		CostControl: resources.CostTechnicallyCapped, RequireHardCap: true, Source: "one-request-per-dispatch",
	}}, nil
}

func (p *Provider) Dispatch(ctx context.Context, request operations.ProviderDispatchRequest) (operations.ProviderOutcome, error) {
	var intent Intent
	if err := json.Unmarshal(request.CanonicalIntent, &intent); err != nil || !fromClosedList(intent.Kind, intent.Message) {
		return operations.ProviderOutcome{State: domain.OperationConfirmedNoEffect, ProviderReference: refusedReference + "stored intent is not a notification"}, nil
	}
	outcome, messageID, err := p.sender.Send(ctx, intent.Message)
	detail := ""
	if err != nil {
		detail = oneLineError(err)
	}
	switch outcome {
	case Delivered:
		return operations.ProviderOutcome{State: domain.OperationConfirmedEffect, ProviderReference: messageID, ActualCost: 1}, nil
	case NotSent:
		return operations.ProviderOutcome{State: domain.OperationConfirmedNoEffect, ProviderReference: "not sent: " + detail}, nil
	case Refused:
		return operations.ProviderOutcome{State: domain.OperationConfirmedNoEffect, ProviderReference: refusedReference + detail}, nil
	default:
		if err == nil {
			err = errors.New("the receiver did not confirm the message")
		}
		return operations.ProviderOutcome{State: domain.OperationOutcomeUnknown}, err
	}
}

// LookupOutcome cannot answer: Discord finds a message only by the ID that a
// lost answer did not give us. The Owner sees the channel and answers with
// `summa42 notifications settle`.
func (*Provider) LookupOutcome(context.Context, operations.ProviderDispatchRequest) (operations.ProviderOutcome, error) {
	return operations.ProviderOutcome{State: domain.OperationOutcomeUnknown}, nil
}

// EmergencyGate is the emergency service as the notifier needs it.
type EmergencyGate interface {
	CheckExecutionAllowed(ctx context.Context, actionCategory string) error
}

// Boundary runs a notification through the external-operation boundary.
type Boundary struct {
	Emergency    EmergencyGate
	Execution    *execution.Service
	Operations   *operations.Service
	Verification *verification.Service
	Evidence     *evidence.Store
}

func taskKey(eventKey string) string { return "notify:" + eventKey }

// task returns the one Task of an event.
func (b *Boundary) task(ctx context.Context, eventKey string) (domain.Task, error) {
	task, found, err := b.Execution.FindByIdempotencyKey(ctx, taskKey(eventKey))
	if err != nil || found {
		return task, err
	}
	return b.Execution.CreateTask(ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeCollectiveMaintenance, ID: domain.ID(taskKey(eventKey))},
		TaskClass:            "collective.owner.notify",
		IdempotencyKey:       taskKey(eventKey),
		AcceptanceCriteria:   []string{"the receiver confirmed the notification, or the Owner did"},
		RequiredCapabilities: []string{Capability},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{Capability},
		ResourceEnvelopeID:   EnvelopeID,
	})
}

// send runs one message and returns the outbox state its operation gives.
// claim marks the row SENDING; it is called once, after the operation is
// prepared and before anything leaves. An empty state means that nothing left
// and the row stays as it was.
func (b *Boundary) send(ctx context.Context, intent Intent, claim func() error) (rowState, detail string, err error) {
	task, err := b.task(ctx, intent.EventKey)
	if err != nil {
		return "", "", err
	}
	switch task.State {
	case domain.TaskSucceeded:
		return "DELIVERED", "", nil
	case domain.TaskAwaitingVerification:
		return "DELIVERED", "", b.accept(ctx, task.ID, task.CurrentAttemptID)
	case domain.TaskExecuting:
		// The notifier is the only executor: this Attempt belongs to a run
		// that did not finish. Its operation, if any, is found below.
		if err := b.Execution.RevokeLease(ctx, task.CurrentAttemptID); err != nil {
			return "", "", err
		}
	case domain.TaskEligible:
	default:
		return "REFUSED", "its Task is " + string(task.State), nil
	}
	attempt, err := b.Execution.StartAttempt(ctx, task.ID, executorKind, leaseDuration)
	if err != nil {
		return "", "", err
	}
	// Completion ends the lease itself; revoking an ended lease does nothing.
	defer func() {
		_ = b.Execution.RevokeLease(context.WithoutCancel(ctx), attempt.ID)
	}()
	op, err := b.Operations.Prepare(ctx, operations.PrepareRequest{
		AttemptID: attempt.ID, Provider: ProviderName, TrustedSlotKey: slotKey, Intent: intent, Risk: "LOW",
	})
	if err != nil {
		return "", "", err
	}
	if op.State == domain.OperationPrepared {
		if op.ApprovalID != "" {
			// Waiting would ask the Owner to approve the message that asks
			// the Owner to approve something.
			return "REFUSED", "the active policy demands an approval for " + Capability + "; approving it changes nothing, allow it in the policy and send again", nil
		}
		if err := claim(); err != nil {
			return "", "", err
		}
		_, dispatchErr := b.Operations.Dispatch(ctx, op.ID, attempt.ID)
		// Dispatch may fail before or after the message leaves. The recorded
		// operation says which.
		if op, err = b.Operations.Operation(context.WithoutCancel(ctx), op.ID); err != nil {
			return "UNKNOWN", oneLineError(err), err
		}
		if rowState, detail = rowFor(op); rowState == "PENDING" && dispatchErr != nil {
			return rowState, oneLineError(dispatchErr), dispatchErr
		} else if rowState == "UNKNOWN" && dispatchErr != nil {
			detail = oneLineError(dispatchErr)
		}
	} else {
		rowState, detail = rowFor(op)
	}
	if op.State != domain.OperationConfirmedEffect {
		return rowState, detail, nil
	}
	receipt, err := json.Marshal(map[string]string{"event_key": intent.EventKey, "operation_id": string(op.ID), "provider_reference": op.ProviderReference})
	if err != nil {
		return rowState, detail, err
	}
	object, err := b.Evidence.Put(ctx, bytes.NewReader(receipt), evidence.Metadata{Kind: evidenceKind, MediaType: "application/json"})
	if err != nil {
		return rowState, detail, err
	}
	if _, err := b.Verification.CompleteAttempt(ctx, attempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{object.ID}}); err != nil {
		return rowState, detail, err
	}
	return rowState, detail, b.accept(ctx, task.ID, attempt.ID)
}

func (b *Boundary) accept(ctx context.Context, taskID, attemptID domain.ID) error {
	ids, err := b.Verification.CompletionEvidence(ctx, taskID, attemptID)
	if err != nil {
		return err
	}
	_, err = b.Verification.AcceptTask(ctx, taskID, verification.AcceptanceRequest{
		VerifierID: verifierID, VerifierType: "RECEIPT", CriteriaMet: true, EvidenceIDs: ids,
	})
	return err
}

// rowFor gives the outbox state an operation stands for.
func rowFor(op domain.ExternalOperation) (rowState, detail string) {
	switch op.State {
	case domain.OperationConfirmedEffect:
		return "DELIVERED", ""
	case domain.OperationConfirmedNoEffect:
		if reason, refused := strings.CutPrefix(op.ProviderReference, refusedReference); refused {
			return "REFUSED", reason
		}
		return "PENDING", op.ProviderReference
	case domain.OperationPrepared, domain.OperationCancelled:
		return "PENDING", ""
	default:
		return "UNKNOWN", "the operation has no confirmed outcome"
	}
}

// latestOperation returns the last operation of an event, if there is one.
func latestOperation(ctx context.Context, store *state.Store, eventKey string) (op domain.ExternalOperation, found bool, err error) {
	err = store.DB().QueryRowContext(ctx, `
		SELECT o.operation_id, o.state, COALESCE(o.provider_reference, '')
		FROM external_operations o JOIN tasks t ON t.task_id = o.task_id
		WHERE t.idempotency_key = ? AND o.provider = ?
		ORDER BY o.operation_sequence DESC LIMIT 1`, taskKey(eventKey), ProviderName,
	).Scan(&op.ID, &op.State, &op.ProviderReference)
	if errors.Is(err, sql.ErrNoRows) {
		return op, false, nil
	}
	return op, err == nil, err
}
