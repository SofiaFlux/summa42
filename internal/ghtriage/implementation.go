package ghtriage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/texthygiene"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const ImplementationVersion = "github.issue.implementation.v1"
const KindImplementation = "github.issue.implementation"
const ImplementationLeaseDuration = 15 * time.Minute

type ImplementationInput struct {
	Schema           string                 `json:"schema"`
	Question         string                 `json:"question"`
	Plan             Plan                   `json:"plan"`
	Snapshot         Snapshot               `json:"snapshot"`
	Context          repoworkspace.Snapshot `json:"context"`
	Turn             int                    `json:"turn,omitempty"`
	ValidationErrors string                 `json:"validation_errors,omitempty"`
	// PriorReviews is set for an implementation repair: why earlier
	// candidates of this plan were sent back by the code reviewer.
	PriorReviews []PriorReview `json:"prior_reviews,omitempty"`
}
type ImplementationOutput struct {
	Schema      string               `json:"schema,omitempty"`
	CaseID      string               `json:"case_id,omitempty"`
	TaskID      string               `json:"task_id,omitempty"`
	WorkID      string               `json:"work_id,omitempty"`
	Question    string               `json:"question,omitempty"`
	Summary     string               `json:"summary"`
	Edits       []repoworkspace.Edit `json:"edits"`
	Explanation string               `json:"explanation,omitempty"`
}

func (o ImplementationOutput) Validate() error {
	if err := textLength(o.Summary, 1, 1000); err != nil {
		return err
	}
	if err := texthygiene.Check("implementation summary", o.Summary); err != nil {
		return err
	}
	if err := texthygiene.Check("implementation explanation", o.Explanation); err != nil {
		return err
	}
	paths := make([]string, len(o.Edits))
	for n, e := range o.Edits {
		paths[n] = e.Path
	}
	return repoworkspace.ValidateEdits(paths, o.Edits)
}
func ParseImplementationOutput(raw []byte) (ImplementationOutput, error) {
	var out ImplementationOutput
	if err := decodeExactlyOne(raw, &out); err != nil {
		return out, err
	}
	return out, out.Validate()
}

type ImplementationModel interface {
	Implement(context.Context, ImplementationInput) (ImplementationOutput, error)
}
type ImplementationRecord struct {
	SourceStateHash   string    `json:"source_state_hash"`
	Schema            string    `json:"schema"`
	CaseID            domain.ID `json:"case_id"`
	WorkID            domain.ID `json:"work_id"`
	TaskID            domain.ID `json:"task_id"`
	AttemptID         domain.ID `json:"attempt_id"`
	Fence             int64     `json:"fence"`
	PlanEvidenceID    domain.ID `json:"plan_evidence_id"`
	ContextEvidenceID domain.ID `json:"context_evidence_id"`
	ReviewEvidenceID  domain.ID `json:"review_evidence_id"`
	Workspace         string    `json:"workspace"`
	Summary           string    `json:"summary"`
	repoworkspace.Candidate
	Commands  []repoworkspace.CommandResult `json:"commands"`
	AllPassed bool                          `json:"all_passed"`
}
type ImplementationResult struct {
	Busy   bool `json:"busy"`
	Reused bool `json:"reused"`
	Held   bool `json:"held,omitempty"`
	// HeldReason is the assessment reason of a hold, so callers can tell a
	// F49 sub_tasks hold from the dependency gate's hold.
	HeldReason        string                `json:"held_reason,omitempty"`
	EvidenceID        domain.ID             `json:"evidence_id,omitempty"`
	DependencyPackets []domain.ID           `json:"dependency_packets,omitempty"`
	ChildTaskIDs      []domain.ID           `json:"child_task_ids,omitempty"`
	Record            *ImplementationRecord `json:"record,omitempty"`
}
type Implementer struct {
	cases     *workflowcase.Service
	exec      *execution.Service
	verify    *verification.Service
	evidence  *evidence.Store
	attention *attention.Service
	model     ImplementationModel
	// validator runs the validation commands as the model user; without it
	// Prepare refuses to run (model-written code never runs as the Box user).
	validator *repoworkspace.Validator
	// modelTimeout sizes the attempt lease (zero keeps ImplementationLeaseDuration).
	modelTimeout time.Duration
	// maxRepairTurns limits multi-turn repair attempts after validation failure (default 3).
	maxRepairTurns int
	// agentic optionally runs implementation inside an ENFORCED OCI sandbox.
	agentic *AgenticConfig
}

// WithAttention attaches the Owner attention service for new dependency gates.
func (i *Implementer) WithAttention(a *attention.Service) *Implementer {
	i.attention = a
	return i
}

// WithMaxRepairTurns configures the number of repair attempts after validation failures.
func (i *Implementer) WithMaxRepairTurns(n int) *Implementer {
	i.maxRepairTurns = n
	return i
}

// WithModelTimeout derives the attempt lease from the model call timeout.
func (i *Implementer) WithModelTimeout(d time.Duration) *Implementer {
	i.modelTimeout = d
	return i
}

// WithValidator sets the model-user validator; it is required for Prepare.
func (i *Implementer) WithValidator(v *repoworkspace.Validator) *Implementer {
	i.validator = v
	return i
}

func NewImplementer(cases *workflowcase.Service, exec *execution.Service, verify *verification.Service, store *evidence.Store, model ImplementationModel) *Implementer {
	return &Implementer{cases: cases, exec: exec, verify: verify, evidence: store, model: model}
}

func formatValidationFailures(commands []repoworkspace.CommandResult) string {
	const maxPerCommand = 8 * 1024
	var sb strings.Builder
	for _, cmd := range commands {
		if !cmd.Passed {
			out := strings.TrimSpace(cmd.Output)
			if len(out) > maxPerCommand {
				half := maxPerCommand / 2
				out = out[:half] + "\n...[truncated]...\n" + out[len(out)-half:]
			}
			sb.WriteString(fmt.Sprintf("Command %q failed (exit code %d):\n%s\n\n", strings.Join(cmd.Argv, " "), cmd.ExitCode, out))
		}
	}
	return sb.String()
}

// Prepare produces the implementation record and holds the case when validation did not pass.
func (i *Implementer) Prepare(ctx context.Context, id domain.ID, sourceRepo, root string) (ImplementationResult, error) {
	result, err := i.prepare(ctx, id, sourceRepo, root)
	if err != nil || result.Record == nil {
		return result, err
	}
	c, err := i.cases.Get(ctx, id)
	if err != nil {
		return result, err
	}
	if result.Record.AllPassed {
		return result, moveBoardColumn(ctx, i.cases.Board(), c, board.ColumnReview, "system:implement", "implementation:validated", result.EvidenceID)
	}
	return result, moveCase(ctx, i.cases, c, workflow.Unknown, "implementation-failed:validation", result.EvidenceID)
}

func (i *Implementer) prepare(ctx context.Context, id domain.ID, sourceRepo, root string) (ImplementationResult, error) {
	if ctx == nil || i == nil || i.cases == nil || i.exec == nil || i.verify == nil || i.evidence == nil || i.model == nil || i.validator == nil {
		return ImplementationResult{}, errors.New("implementation services, a model-user validator and context required")
	}
	if id == "" || !filepath.IsAbs(sourceRepo) || !filepath.IsAbs(root) {
		return ImplementationResult{}, errors.New("case and absolute source/workspace root required")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return ImplementationResult{}, errors.New("workspace root must be an existing regular directory")
	}
	rel, err := filepath.Rel(sourceRepo, root)
	if err != nil || rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..") {
		return ImplementationResult{}, errors.New("workspace root must be outside source repository")
	}
	c, err := i.cases.Get(ctx, id)
	if err != nil {
		return ImplementationResult{}, err
	}
	input, planID, reviewID, reviewTask, err := i.loadInput(ctx, c)
	if err != nil {
		return ImplementationResult{}, err
	}
	if len(input.Plan.SubTasks) > 0 {
		held, err := i.holdSubTasksPlan(ctx, c, planID)
		if err != nil || held {
			result := ImplementationResult{Held: held, EvidenceID: planID}
			if held {
				result.HeldReason = SubTasksRefusedImplementationReason
			}
			return result, err
		}
	}
	paths := make([]string, len(input.Context.Files))
	for n, f := range input.Context.Files {
		paths[n] = f.Path
	}
	cfg := repoworkspace.Config{LocalPath: sourceRepo, Repository: input.Plan.Repository, Commit: input.Plan.Source.BaseSHA, Paths: paths}
	source, err := repoworkspace.Capture(ctx, cfg)
	if err != nil {
		return ImplementationResult{}, err
	}
	if err := snapshotMatches(source, input.Context); err != nil {
		return ImplementationResult{}, fmt.Errorf("local repository differs from cited source context: %w", err)
	}
	sourceState, err := repoworkspace.SourceState(ctx, sourceRepo)
	if err != nil {
		return ImplementationResult{}, err
	}
	expected := ImplementationRecord{Schema: ImplementationVersion, CaseID: c.ID, WorkID: c.CurrentWorkID, PlanEvidenceID: planID, ContextEvidenceID: input.Plan.Source.ContextEvidenceID, ReviewEvidenceID: reviewID}
	payload, _ := json.Marshal(expected)
	task, err := i.cases.MaterializeTask(ctx, i.exec, c.ID, c.CurrentWorkID, execution.TaskRequest{Objective: "Implement accepted issue plan " + string(planID), PayloadJSON: payload, AcceptanceCriteria: []string{"Exact candidate, real validation and independent code review before acceptance"}, RequiredEnforcement: domain.EnforcementUnenforced, ResourceEnvelopeID: reviewTask.ResourceEnvelopeID})
	if err != nil {
		return ImplementationResult{}, err
	}
	if task.State == domain.TaskAwaitingVerification || task.State == domain.TaskSucceeded {
		return i.replay(ctx, task, expected, input.Plan)
	}
	if task.CurrentAttemptID != "" {
		recovered, found, err := i.resumeStaged(ctx, task, expected, input.Plan, c, sourceState)
		if err != nil || found {
			return recovered, err
		}
	}
	// F49: a pre-F49 sub_tasks attempt that left no staged record falls
	// through to Busy like any other Executing task. Its lease may still be
	// live (another process or a manual run), so it is never failed here.
	// Once the lease expires, RecoverExpiredLeases makes the task Eligible
	// and holdSubTasksPlan at the top of prepare holds the case.
	if task.State == domain.TaskExecuting {
		return ImplementationResult{Busy: true}, nil
	}
	if task.State != domain.TaskEligible {
		return ImplementationResult{}, fmt.Errorf("implementation task %s requires operator attention", task.State)
	}
	if agRes, handled, agErr := i.tryPrepareAgentic(ctx, c, task, input, sourceRepo, root, expected, cfg, sourceState); handled || agErr != nil {
		return agRes, agErr
	}
	// Workspaces of failed, cancelled or expired attempts are never read again.
	if err := repoworkspace.GC(root, func(dir string) bool {
		a, err := i.exec.Attempt(ctx, domain.ID(filepath.Base(dir)))
		return err != nil || (a.State != domain.AttemptFailed && a.State != domain.AttemptCancelled && a.State != domain.AttemptExpired)
	}); err != nil {
		return ImplementationResult{}, err
	}
	lease := ImplementationLease(i.modelTimeout, len(input.Plan.Source.ValidationCommands), i.validator.Timeout())
	attempt, err := i.exec.StartAttempt(ctx, task.ID, "github-issue-structured-implementer", lease)
	if err != nil {
		current, getErr := i.exec.Task(ctx, task.ID)
		if getErr == nil && current.State != domain.TaskEligible {
			return ImplementationResult{Busy: true}, nil
		}
		return ImplementationResult{}, err
	}
	fail := func(err error) (ImplementationResult, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		cleanupErr := failStage(cleanup, i.cases, i.exec, i.evidence, c, task.ID, attempt.ID, "implementation", err)
		return ImplementationResult{}, errors.Join(err, cleanupErr)
	}
	runCtx, cancel := context.WithTimeout(ctx, lease-time.Minute)
	defer cancel()
	destination := filepath.Join(root, string(attempt.ID))
	if _, err := repoworkspace.Checkout(runCtx, cfg, destination); err != nil {
		return fail(err)
	}
	// Freeze a private model copy so a provider cannot mutate canonical scope or argv.
	inputRaw, _ := json.Marshal(input)
	var modelInput ImplementationInput
	if err := json.Unmarshal(inputRaw, &modelInput); err != nil {
		return fail(err)
	}
	// The adapter enforces the configured model timeout; this bound only keeps
	// the historical 2m ceiling when no model timeout was configured.
	modelBound := 2 * time.Minute
	if i.modelTimeout > 0 {
		modelBound = i.modelTimeout
	}

	maxTurns := i.maxRepairTurns
	if maxTurns <= 0 {
		maxTurns = 3
	}

	var candidate repoworkspace.Candidate
	var commands []repoworkspace.CommandResult
	var lastOutput ImplementationOutput

	for turn := 0; turn <= maxTurns; turn++ {
		if runCtx.Err() != nil {
			return fail(runCtx.Err())
		}
		if turn > 0 {
			if err := repoworkspace.ResetCheckout(runCtx, destination, cfg.Commit); err != nil {
				return fail(fmt.Errorf("reset checkout for repair turn %d: %w", turn, err))
			}
			modelInput.Turn = turn
			modelInput.ValidationErrors = formatValidationFailures(commands)
			modelInput.Question = fmt.Sprintf("The previous implementation attempt failed validation. Please fix the edits to resolve the following test/compilation errors:\n%s", modelInput.ValidationErrors)
		}

		modelCtx, modelCancel := context.WithTimeout(runCtx, modelBound)
		output, modelErr := i.model.Implement(modelCtx, modelInput)
		modelCancel()
		if modelErr != nil {
			return fail(modelErr)
		}
		if err := output.Validate(); err != nil {
			return fail(&planFailure{class: "validation", err: err})
		}
		if _, _, _, _, err := i.loadInput(runCtx, c); err != nil {
			return fail(err)
		}

		cand, err := repoworkspace.PrepareCandidate(runCtx, destination, cfg.Commit, input.Plan.Source.AllowedPaths, output.Edits)
		if err != nil {
			return fail(err)
		}
		candidate = cand
		lastOutput = output

		cmds, err := i.validator.ValidateCandidate(runCtx, destination, candidate, input.Plan.Source.ValidationCommands)
		if err != nil {
			return fail(err)
		}
		commands = cmds

		allPassed := true
		for _, command := range commands {
			if !command.Passed {
				allPassed = false
				break
			}
		}
		if allPassed {
			break
		}
	}

	finalSourceState, err := repoworkspace.SourceState(runCtx, sourceRepo)
	if err != nil {
		return fail(err)
	}
	if finalSourceState != sourceState {
		return fail(errors.New("source repository changed during implementation or validation"))
	}
	expected.SourceStateHash = sourceState
	expected.TaskID = task.ID
	expected.AttemptID = attempt.ID
	expected.Fence = attempt.FenceGeneration
	expected.Workspace = destination
	expected.Summary = lastOutput.Summary
	expected.Candidate = candidate
	expected.Commands = commands
	expected.AllPassed = true
	for _, command := range commands {
		expected.AllPassed = expected.AllPassed && command.Passed
	}
	recordRaw, err := json.Marshal(expected)
	if err != nil {
		return fail(err)
	}
	object, err := i.evidence.Put(runCtx, bytes.NewReader(recordRaw), evidence.Metadata{Kind: KindImplementation, Subject: string(attempt.ID), MediaType: "application/json"})
	if err != nil {
		return ImplementationResult{}, err
	}
	// Execution is finished: persistence/completion errors must not requeue paid work.
	if err := i.completeRecord(runCtx, c, attempt.ID, object.ID); err != nil {
		return ImplementationResult{}, err
	}

	return ImplementationResult{EvidenceID: object.ID, Record: &expected}, nil
}

// holdSubTasksPlan is the F49/F00(b) refusal in Prepare for a stored plan
// carrying sub_tasks (see ErrSubTasksRefused). It runs before
// MaterializeTask, so no task, attempt or sandbox is started. A pre-F49
// implementation task that already finished is not held: replay only
// re-reads its record, and code review and publication handle it. A pre-F49
// task still Executing with a current attempt is not held either: the
// normal flow first tries resumeStaged for the staged record; with nothing
// staged it returns Busy until the lease expires and RecoverExpiredLeases
// makes the task Eligible, and the next Prepare holds it here. Anything
// else holds the case with one assessment instead of failing every tick.
//
// The hold carries no RequireLatestRevision requirement, like the
// plan-review hold: a superseded revision must still be held (and later
// superseded) rather than failing every tick as a policy refusal.
func (i *Implementer) holdSubTasksPlan(ctx context.Context, c workflowcase.Case, planID domain.ID) (bool, error) {
	task, found, err := i.exec.FindByIdempotencyKey(ctx, string(c.CurrentWorkID))
	if err != nil {
		return false, err
	}
	if found && (task.State == domain.TaskAwaitingVerification || task.State == domain.TaskSucceeded) {
		return false, nil
	}
	if found && task.State == domain.TaskExecuting && task.CurrentAttemptID != "" {
		// In-flight pre-F49 work: let prepare() try resumeStaged for the
		// staged record first. Holding here would orphan the task and its
		// attempt in Executing forever; with nothing staged prepare()
		// returns Busy and the hold lands after lease recovery.
		return false, nil
	}
	if _, err := i.cases.Assess(ctx, workflowcase.AssessmentRequest{
		CaseID:            c.ID,
		WorkID:            c.CurrentWorkID,
		RemainingBudget:   c.RemainingBudget,
		ProgressSignature: c.ProgressSignature,
		Assessment: workflow.Assessment{
			Verdict:     workflow.Unknown,
			Reason:      SubTasksRefusedImplementationReason,
			EvidenceIDs: []string{string(planID)},
		},
	}); err != nil {
		return false, fmt.Errorf("hold sub_tasks plan: %w (%w)", err, ErrSubTasksRefused)
	}
	return true, nil
}

func (i *Implementer) replay(ctx context.Context, task domain.Task, expected ImplementationRecord, plan Plan) (ImplementationResult, error) {
	ids, err := i.verify.CompletionEvidence(ctx, task.ID, task.CurrentAttemptID)
	if err != nil {
		return ImplementationResult{}, err
	}
	if len(ids) != 1 {
		return ImplementationResult{}, errors.New("implementation completion requires one record")
	}
	object, raw, err := i.evidence.Get(ctx, ids[0])
	if err != nil {
		return ImplementationResult{}, err
	}
	return validateImplementationRecord(object, raw, task, expected, plan, i.pathInLegacyOwnerScope)
}

// pathInLegacyOwnerScope is the pre-F49 scope check used only when
// re-reading a stored implementation record in replay/resumeStaged: like
// pathInOwnerScope, but it also honours the sub_task AllowedPaths and
// AllowedPrefixes the plan itself carries.
//
// A record that reaches replay/resumeStaged for a sub_tasks plan can only
// have been written by work that ran before F49: Prepare holds a stored
// sub_tasks plan before MaterializeTask and StartAttempt, so no new task,
// attempt or staged record can exist for one. Re-reading such a record
// with the scope its own plan granted at the time does not widen scope for
// new work — the record binding checks still pin it to the exact task,
// attempt, fence, plan and validation commands that ran — it only keeps
// already finished (or staged) pre-F49 work reviewable and publishable
// instead of failing every tick with "record exceeds owner scope". F02
// removes this legacy check together with the hold.
func (i *Implementer) pathInLegacyOwnerScope(plan Plan, p string) bool {
	if i.pathInOwnerScope(plan, p) {
		return true
	}
	for _, st := range plan.SubTasks {
		if contains(st.AllowedPaths, p) {
			return true
		}
		for _, pref := range st.AllowedPrefixes {
			clean := strings.TrimSuffix(strings.TrimSpace(pref), "/")
			if clean != "" && (p == clean || strings.HasPrefix(p, clean+"/")) {
				return true
			}
		}
	}
	return false
}
func (i *Implementer) pathInOwnerScope(plan Plan, p string) bool {
	if contains(plan.Source.AllowedPaths, p) {
		return true
	}
	// F49/F00(b): plan.SubTasks carry model-written scope, not owner scope,
	// so they must not widen what a stored implementation record may touch
	// until F02 intersects them with the Owner/plan scope. A record whose
	// paths are covered only by a sub_task fails as exceeding owner scope.
	if i == nil || i.agentic == nil {
		return false
	}
	if i.agentic.Greenfield {
		return !repoworkspace.IsProtectedPipelinePath(p, i.agentic.PipelinePaths)
	}
	// The operator-configured AllowedPaths are owner scope too: the agentic
	// sandbox (single and fan-out children) may write them, so replay, code
	// review and publication must accept them as well.
	if contains(i.agentic.AllowedPaths, p) {
		return true
	}
	for _, pref := range i.agentic.AllowedPrefixes {
		clean := strings.TrimSuffix(strings.TrimSpace(pref), "/")
		if clean != "" && (p == clean || strings.HasPrefix(p, clean+"/")) {
			return true
		}
	}
	return false
}
func validateImplementationRecord(object evidence.EvidenceObject, raw []byte, task domain.Task, expected ImplementationRecord, plan Plan, inScope ...func(Plan, string) bool) (ImplementationResult, error) {
	var record ImplementationRecord
	if err := decodeExactlyOne(raw, &record); err != nil {
		return ImplementationResult{}, err
	}
	if object.Kind != KindImplementation || record.Schema != expected.Schema || record.CaseID != expected.CaseID || record.WorkID != expected.WorkID || record.PlanEvidenceID != expected.PlanEvidenceID || record.ContextEvidenceID != expected.ContextEvidenceID || record.ReviewEvidenceID != expected.ReviewEvidenceID || record.TaskID != task.ID || record.AttemptID != task.CurrentAttemptID || record.Fence != task.CurrentFence || record.BaseSHA != plan.Source.BaseSHA || len(record.SourceStateHash) != 64 || !repoworkspace.FullCommit(record.CandidateSHA) || !repoworkspace.FullCommit(record.TreeSHA) || len(record.DiffHash) != 64 || len(record.ChangedPaths) < 1 || len(record.Commands) != len(plan.Source.ValidationCommands) {
		return ImplementationResult{}, errors.New("implementation record binding differs from current work")
	}
	checkScope := func(p string) bool { return contains(plan.Source.AllowedPaths, p) }
	if len(inScope) > 0 && inScope[0] != nil {
		fn := inScope[0]
		checkScope = func(p string) bool { return fn(plan, p) }
	}
	for _, path := range record.ChangedPaths {
		if !checkScope(path) {
			return ImplementationResult{}, errors.New("record exceeds owner scope")
		}
	}
	allPassed := true
	for n, result := range record.Commands {
		if !reflect.DeepEqual(result.Argv, plan.Source.ValidationCommands[n]) || result.Passed != (result.ExitCode == 0 && !result.TimedOut) || len(result.Output) > repoworkspace.MaxValidationOutput {
			return ImplementationResult{}, errors.New("validation record differs from command contract")
		}
		allPassed = allPassed && result.Passed
	}
	if allPassed != record.AllPassed {
		return ImplementationResult{}, errors.New("validation verdict inconsistent")
	}
	return ImplementationResult{Reused: true, EvidenceID: object.ID, Record: &record}, nil
}

func (i *Implementer) completeRecord(ctx context.Context, c workflowcase.Case, attemptID, evidenceID domain.ID) error {
	_, err := i.verify.CompleteAttemptWithGuard(ctx, attemptID, verification.CompletionManifest{EvidenceIDs: []domain.ID{evidenceID}}, func(ctx context.Context, tx *sql.Tx) error {
		current, err := i.cases.GuardCurrentWork(ctx, tx, c.ID, c.CurrentWorkID)
		if err != nil {
			return err
		}
		if current.RevisionID != c.RevisionID || !implementationAuthorized(current) {
			return errors.New("implementation authority or revision changed")
		}
		return nil
	})
	return err
}
func (i *Implementer) resumeStaged(ctx context.Context, task domain.Task, expected ImplementationRecord, plan Plan, c workflowcase.Case, sourceState string) (ImplementationResult, bool, error) {
	object, raw, found, err := i.evidence.FindBySubject(ctx, KindImplementation, string(task.CurrentAttemptID))
	if err != nil || !found {
		return ImplementationResult{}, found, err
	}
	result, err := validateImplementationRecord(object, raw, task, expected, plan, i.pathInLegacyOwnerScope)
	if err != nil {
		return ImplementationResult{}, true, err
	}
	if task.State != domain.TaskExecuting {
		return ImplementationResult{}, true, errors.New("staged implementation exists for a non-executing attempt; operator recovery required")
	}
	if result.Record.SourceStateHash != sourceState {
		return ImplementationResult{}, true, errors.New("source changed since staged execution; operator recovery required")
	}
	if err := repoworkspace.VerifyCandidate(ctx, result.Record.Workspace, result.Record.Candidate); err != nil {
		return ImplementationResult{}, true, err
	}
	if err := i.completeRecord(ctx, c, task.CurrentAttemptID, object.ID); err != nil {
		current, getErr := i.exec.Task(ctx, task.ID)
		if getErr == nil && (current.State == domain.TaskAwaitingVerification || current.State == domain.TaskSucceeded) {
			replay, replayErr := i.replay(ctx, current, expected, plan)
			return replay, true, replayErr
		}
		return ImplementationResult{}, true, fmt.Errorf("staged execution retained; completion requires a live current fence or operator recovery: %w", err)
	}
	return result, true, nil
}

// snapshotMatches compares canonical forms and fails when either side cannot be
// canonicalized (two failed encodings must never compare equal).
func snapshotMatches(actual, expected repoworkspace.Snapshot) error {
	raw, err := actual.Canonical()
	if err != nil {
		return fmt.Errorf("canonicalize actual context: %w", err)
	}
	expectedRaw, err := expected.Canonical()
	if err != nil {
		return fmt.Errorf("canonicalize cited context: %w", err)
	}
	if !bytes.Equal(raw, expectedRaw) {
		return errors.New("contexts differ")
	}
	return nil
}
