package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/control"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/spf13/cobra"
)

type fakeControlAPI struct {
	status                  control.StatusDTO
	projects                []project.Project
	task                    control.TaskDTO
	attempt                 control.AttemptDTO
	operation               control.OperationDTO
	created                 control.CreateTaskRequest
	missionStatement        string
	missionSwitchID         domain.ID
	missions                []purpose.Mission
	approveCalls            int
	approval                *control.ApprovalDTO
	approveDigest           string
	rejectCalls             int
	feedbackEmitCalls       int
	settled                 []string
	feedbackObserveCalls    int
	feedbackScanCalls       int
	feedbackCandidateCalls  int
	feedbackSanitizeCalls   int
	experienceProposalCalls int
	experienceOutcomeCalls  int
	experienceEvaluateCalls int
	shutdowns               int
}

func (f *fakeControlAPI) Status(context.Context) (control.StatusDTO, error) { return f.status, nil }
func (f *fakeControlAPI) Projects(context.Context) ([]project.Project, error) {
	return f.projects, nil
}
func (f *fakeControlAPI) Project(_ context.Context, ref string) (project.Project, error) {
	for _, p := range f.projects {
		if string(p.ID) == ref || p.Slug == ref || (ref == "" && p.Slug == project.DefaultProjectSlug) {
			return p, nil
		}
	}
	return project.Project{}, project.ErrProjectNotFound
}
func (f *fakeControlAPI) CreateProject(_ context.Context, slug, name, _ string, _ identity.Signer) (project.Project, error) {
	if name == "" {
		name = slug
	}
	p := project.Project{ID: domain.ID("project_" + slug), Slug: slug, Name: name, State: project.StateActive, EnvelopeID: domain.ID("envelope_project_" + slug), AutonomyStep: "A1"}
	f.projects = append(f.projects, p)
	return p, nil
}
func (f *fakeControlAPI) ApplyProjectManifest(_ context.Context, ref string, cmd project.ApplyCommand) (project.Project, error) {
	for i := range f.projects {
		if string(f.projects[i].ID) == ref || f.projects[i].Slug == ref {
			f.projects[i].ManifestSHA256 = cmd.ManifestSHA256
			return f.projects[i], nil
		}
	}
	return project.Project{}, project.ErrProjectNotFound
}
func (f *fakeControlAPI) TransitionProject(_ context.Context, ref string, action project.TransitionAction, _ string, _ identity.Signer) (project.Project, error) {
	for i := range f.projects {
		if string(f.projects[i].ID) == ref || f.projects[i].Slug == ref {
			switch action {
			case project.ActionPause:
				f.projects[i].State = project.StatePaused
			case project.ActionResume:
				f.projects[i].State = project.StateActive
			case project.ActionArchive:
				f.projects[i].State = project.StateArchived
			}
			return f.projects[i], nil
		}
	}
	return project.Project{}, project.ErrProjectNotFound
}
func (f *fakeControlAPI) FundProject(_ context.Context, ref string, limit int64, _ string, _ identity.Signer) (resources.Envelope, error) {
	for _, p := range f.projects {
		if string(p.ID) == ref || p.Slug == ref {
			return resources.Envelope{ID: p.EnvelopeID, HardLimit: limit, Available: limit}, nil
		}
	}
	return resources.Envelope{}, project.ErrProjectNotFound
}
func (f *fakeControlAPI) CreateTask(_ context.Context, request control.CreateTaskRequest) (control.TaskDTO, error) {
	f.created = request
	return f.task, nil
}
func (f *fakeControlAPI) CreateMission(_ context.Context, statement string, signer identity.Signer) (control.MissionDTO, error) {
	f.missionStatement = statement
	return control.MissionDTO{ID: "mission-1", Statement: statement}, nil
}
func (f *fakeControlAPI) CreateStandbyMission(_ context.Context, statement string, _ identity.Signer) (control.MissionDTO, error) {
	return control.MissionDTO{ID: "mission-2", Statement: statement}, nil
}
func (f *fakeControlAPI) Missions(context.Context) ([]purpose.Mission, error) {
	return f.missions, nil
}
func (f *fakeControlAPI) SwitchMission(_ context.Context, id domain.ID, _ identity.Signer) (control.MissionDTO, error) {
	f.missionSwitchID = id
	return control.MissionDTO{ID: id, Statement: "Switched"}, nil
}
func (f *fakeControlAPI) ActiveMission(context.Context) (control.MissionDTO, error) {
	return control.MissionDTO{ID: "mission-1", Statement: f.missionStatement}, nil
}
func (f *fakeControlAPI) Task(context.Context, domain.ID) (control.TaskDTO, error) {
	return f.task, nil
}
func (f *fakeControlAPI) Approvals(context.Context) ([]control.ApprovalDTO, error) { return nil, nil }
func (f *fakeControlAPI) Approval(context.Context, domain.ID) (control.ApprovalDTO, error) {
	if f.approval != nil {
		return *f.approval, nil
	}
	return control.ApprovalDTO{ApprovalID: "approval-1", Status: "PENDING"}, nil
}
func (f *fakeControlAPI) Feedback(context.Context) ([]control.FeedbackCandidateDTO, error) {
	return []control.FeedbackCandidateDTO{{ID: "feedback-1", State: domain.FeedbackStateSanitized, Category: "TEST"}}, nil
}
func (f *fakeControlAPI) FeedbackCandidateCreate(_ context.Context, request control.FeedbackCandidateCreateRequest) (control.FeedbackCandidateDTO, error) {
	f.feedbackCandidateCalls++
	return control.FeedbackCandidateDTO{
		ID: "feedback-created", State: domain.FeedbackStateCandidate, GenericTaskClass: request.GenericTaskClass,
		Category: request.Category, ExpectedBehavior: request.ExpectedBehavior, ObservedBehavior: request.ObservedBehavior,
		Enforcement: request.Enforcement,
	}, nil
}
func (f *fakeControlAPI) FeedbackSanitize(context.Context, domain.ID) (control.FeedbackSanitizeDTO, error) {
	f.feedbackSanitizeCalls++
	artifact := control.SanitizedFeedbackDTO{ID: "sanitized-created", CandidateID: "feedback-created", ContentJSON: `{"category":"TEST"}`}
	return control.FeedbackSanitizeDTO{CandidateID: "feedback-created", Outcome: domain.SanitizationPass, Artifact: &artifact}, nil
}
func (f *fakeControlAPI) FeedbackInspect(context.Context, domain.ID) (control.FeedbackInspectDTO, error) {
	local := control.FeedbackCandidateDTO{ID: "feedback-1", State: domain.FeedbackStateSanitized, Category: "TEST", ObservedBehavior: "local-only"}
	exported := control.SanitizedFeedbackDTO{ID: "sanitized-1", CandidateID: "feedback-1", ContentJSON: "{\"category\":\"TEST\"}", Fingerprint: "fp"}
	return control.FeedbackInspectDTO{LocalCandidate: &local, ExportArtifact: &exported}, nil
}
func (f *fakeControlAPI) SettleNotification(_ context.Context, eventKey string, arrived bool) error {
	f.settled = append(f.settled, fmt.Sprintf("%s %t", eventKey, arrived))
	return nil
}
func (f *fakeControlAPI) FeedbackEmit(context.Context, domain.ID) (control.FeedbackEmitDTO, error) {
	f.feedbackEmitCalls++
	return control.FeedbackEmitDTO{CandidateID: "feedback-1", ArtifactID: "sanitized-1", TaskID: "task-feedback", Status: "GOVERNED_WORK_SCHEDULED"}, nil
}
func (f *fakeControlAPI) FeedbackObserve(_ context.Context, _ control.FeedbackObserveRequest) (control.FeedbackObservationDTO, error) {
	f.feedbackObserveCalls++
	return control.FeedbackObservationDTO{ID: "obs-1", Category: "TEST", SourceKind: "OPERATOR"}, nil
}
func (f *fakeControlAPI) FeedbackScan(context.Context) ([]control.FeedbackObservationDTO, error) {
	f.feedbackScanCalls++
	return []control.FeedbackObservationDTO{{ID: "obs-2", Category: "RECOVERY_FRICTION", SourceKind: "ATTEMPT_FAILURES"}}, nil
}
func (f *fakeControlAPI) ExperienceGrantRequest(context.Context, control.ExperienceGrantCreateRequest) (control.ExperienceGrantRequestDTO, error) {
	return control.ExperienceGrantRequestDTO{RequestID: "grant-request-1", Digest: "digest", ApprovalID: "approval-1"}, nil
}
func (f *fakeControlAPI) ExperienceGrantActivate(context.Context, domain.ID) (control.AdaptationGrantDTO, error) {
	return control.AdaptationGrantDTO{ID: "grant-1", RequestID: "grant-request-1", Kind: "EXECUTOR_PREFERENCE", ScopeKey: "repo.review"}, nil
}
func (f *fakeControlAPI) ExperienceProposalCreate(_ context.Context, request control.ExperienceProposalCreateRequest) (control.ExperienceProposalDTO, error) {
	f.experienceProposalCalls++
	return control.ExperienceProposalDTO{
		ID: "proposal-1", GrantID: request.GrantID, ScopeKey: "repo.review", GenericTaskClass: domain.GenericTaskReview,
		PreferredExecutor: request.PreferredExecutor, State: domain.ExperienceCandidate, EvidenceObservationIDs: request.EvidenceObservationIDs,
	}, nil
}
func (f *fakeControlAPI) ExperienceOutcomeCreate(_ context.Context, request control.ExperienceOutcomeCreateRequest) (control.ExperienceOutcomeDTO, error) {
	f.experienceOutcomeCalls++
	return control.ExperienceOutcomeDTO{TaskID: request.TaskID, Status: "VERIFIED_OUTCOME_RECORDED"}, nil
}
func (f *fakeControlAPI) ExperienceEvaluate(context.Context, domain.ID) (control.ExperienceRuleDTO, error) {
	f.experienceEvaluateCalls++
	return control.ExperienceRuleDTO{ID: "rule-1", ProposalID: "proposal-1", ScopeKey: "repo.review", GenericTaskClass: domain.GenericTaskReview, PreferredExecutor: "codex", State: domain.ExperienceActive, VerifiedSamples: 3}, nil
}
func (f *fakeControlAPI) ExperienceRules(context.Context) ([]control.ExperienceRuleDTO, error) {
	return []control.ExperienceRuleDTO{{ID: "rule-1", ScopeKey: "repo.review", PreferredExecutor: "codex", State: domain.ExperienceActive}}, nil
}
func (f *fakeControlAPI) ExperienceRule(context.Context, domain.ID) (control.ExperienceRuleDTO, error) {
	return control.ExperienceRuleDTO{ID: "rule-1", ScopeKey: "repo.review", PreferredExecutor: "codex", State: domain.ExperienceActive}, nil
}
func (f *fakeControlAPI) Approve(_ context.Context, _ domain.ID, signer identity.Signer, digest string) (control.ApprovalDTO, error) {
	f.approveDigest = digest
	f.approveCalls++
	return control.ApprovalDTO{ApprovalID: "approval-1", ApprovedBy: signer.PrincipalID(), Status: "APPROVED"}, nil
}
func (f *fakeControlAPI) Reject(_ context.Context, _ domain.ID, signer identity.Signer) (control.ApprovalDTO, error) {
	f.rejectCalls++
	return control.ApprovalDTO{ApprovalID: "approval-1", ApprovedBy: signer.PrincipalID(), Status: "REJECTED"}, nil
}
func (f *fakeControlAPI) Attempt(context.Context, domain.ID) (control.AttemptDTO, error) {
	return f.attempt, nil
}
func (f *fakeControlAPI) Operation(context.Context, domain.ID) (control.OperationDTO, error) {
	return f.operation, nil
}
func (f *fakeControlAPI) Shutdown(context.Context) error { f.shutdowns++; return nil }

func TestRootWiresControlCommandsAndStableJSONOutput(t *testing.T) {
	api := &fakeControlAPI{
		status:    control.StatusDTO{CollectiveID: "collective-1", State: "DORMANT"},
		task:      control.TaskDTO{ID: "task-1", State: domain.TaskEligible, Priority: 4},
		attempt:   control.AttemptDTO{ID: "attempt-1", TaskID: "task-1", State: domain.AttemptRunning},
		operation: control.OperationDTO{ID: "operation-1", TaskID: "task-1", State: domain.OperationPrepared},
	}

	root := newRootCommandWithClient(api)
	if findCommand(t, root, "status") == nil || findCommand(t, root, "mission", "create") == nil || findCommand(t, root, "task", "create") == nil || findCommand(t, root, "task", "show") == nil || findCommand(t, root, "approve") == nil || findCommand(t, root, "reject") == nil || findCommand(t, root, "approvals") == nil || findCommand(t, root, "feedback") == nil || findCommand(t, root, "experience") == nil || findCommand(t, root, "inspect", "attempt") == nil || findCommand(t, root, "inspect", "operation") == nil {
		t.Fatal("expected control commands are not all registered")
	}

	output := executeCommand(t, newRootCommandWithClient(api), "--json", "status")
	if !strings.Contains(output, `"collective_id":"collective-1"`) || !strings.Contains(output, `"state":"DORMANT"`) {
		t.Fatalf("status JSON is not stable DTO output: %s", output)
	}

	output = executeCommand(t, newRootCommandWithClient(api), "--json", "task", "show", "task-1")
	if !strings.Contains(output, `"id":"task-1"`) || strings.Contains(output, `"ID"`) {
		t.Fatalf("task JSON is not tagged stable DTO output: %s", output)
	}

	output = executeCommand(t, newRootCommandWithClient(api), "--json", "inspect", "attempt", "attempt-1")
	if !strings.Contains(output, `"id":"attempt-1"`) {
		t.Fatalf("attempt JSON = %s", output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "inspect", "operation", "operation-1")
	if !strings.Contains(output, `"id":"operation-1"`) {
		t.Fatalf("operation JSON = %s", output)
	}
}

func TestMissionCreateUsesOwnerKeyAndReturnsID(t *testing.T) {
	api := &fakeControlAPI{}
	keyPath := filepath.Join(t.TempDir(), "owner.pem")
	if _, err := identity.CreateLocalEd25519(keyPath, "owner"); err != nil {
		t.Fatal(err)
	}
	output := executeCommand(t, newRootCommandWithClient(api), "--json", "mission", "create", "Maintain this repository safely", "--owner-key", keyPath)
	if api.missionStatement != "Maintain this repository safely" || !strings.Contains(output, `"id":"mission-1"`) {
		t.Fatalf("mission statement=%q output=%s", api.missionStatement, output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "mission", "show")
	if !strings.Contains(output, `"id":"mission-1"`) || !strings.Contains(output, `"statement":"Maintain this repository safely"`) {
		t.Fatalf("mission show output=%s", output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "project", "create", "daas", "--name", "DaaS Platform", "--owner-key", keyPath)
	if !strings.Contains(output, `"slug":"daas"`) || !strings.Contains(output, `"autonomy_step":"A1"`) {
		t.Fatalf("project create output=%s", output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "project", "show", "daas")
	if !strings.Contains(output, `"slug":"daas"`) {
		t.Fatalf("project show output=%s", output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "project", "list")
	if !strings.Contains(output, `"slug":"daas"`) {
		t.Fatalf("project list output=%s", output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "mission", "switch", "mission-2", "--owner-key", keyPath)
	if api.missionSwitchID != "mission-2" || !strings.Contains(output, `"id":"mission-2"`) {
		t.Fatalf("mission switch id=%q output=%s", api.missionSwitchID, output)
	}
}

func TestTaskCreateAndApproveCallControlAPI(t *testing.T) {
	api := &fakeControlAPI{task: control.TaskDTO{ID: "task-created", State: domain.TaskEligible}}
	output := executeCommand(t, newRootCommandWithClient(api), "--json", "task", "create",
		"--purpose-kind", string(domain.PurposeOwnerDirective),
		"--purpose-id", "owner-directive-1",
		"--task-class", "repo.review",
		"--acceptance", "verified result",
		"--enforcement", string(domain.EnforcementPartial),
		"--resource-envelope", "resource-1",
		"--priority", "9",
	)
	if !strings.Contains(output, `"id":"task-created"`) {
		t.Fatalf("task create output = %s", output)
	}
	if api.created.Priority != 9 || api.created.Purpose.Kind != domain.PurposeOwnerDirective || api.created.TaskClass != "repo.review" || len(api.created.AcceptanceCriteria) != 1 {
		t.Fatalf("task create request = %+v", api.created)
	}

	keyPath := filepath.Join(t.TempDir(), "owner.pem")
	if _, err := identity.CreateLocalEd25519(keyPath, "owner"); err != nil {
		t.Fatal(err)
	}
	stdinIsTTY = func() bool { return false }
	t.Cleanup(func() { stdinIsTTY = func() bool { return false } })
	t.Setenv("SUMMA42_APPROVE_NONINTERACTIVE", "1")
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "approve", "approval-1", "--owner-key", keyPath, "--yes")
	if api.approveCalls != 1 || !strings.Contains(output, `"status":"APPROVED"`) {
		t.Fatalf("approve calls=%d output=%s", api.approveCalls, output)
	}
	output = executeCommand(t, newRootCommandWithClient(api), "--json", "reject", "approval-1", "--owner-key", keyPath)
	if api.rejectCalls != 1 || !strings.Contains(output, `"status":"REJECTED"`) {
		t.Fatalf("reject calls=%d output=%s", api.rejectCalls, output)
	}
}

func TestStatusHumanOutputAndShutdownRemainExplicit(t *testing.T) {
	api := &fakeControlAPI{status: control.StatusDTO{CollectiveID: "collective-1", State: "DORMANT"}}
	output := executeCommand(t, newRootCommandWithClient(api), "status")
	if !strings.Contains(output, "DORMANT") || !strings.Contains(output, "collective-1") {
		t.Fatalf("human status output = %q", output)
	}
	if api.shutdowns != 0 {
		t.Fatal("read-only status requested shutdown")
	}
}

func TestStatusListsUndeliveredNotifications(t *testing.T) {
	api := &fakeControlAPI{status: control.StatusDTO{CollectiveID: "collective-1", State: "DORMANT", UndeliveredCount: 25, Undelivered: []control.UndeliveredNotificationDTO{
		{EventKey: "safe-mode:t", Kind: "safe-mode", State: "UNKNOWN", UpdatedAt: "2026-12-30T10:00:00Z", LastError: "webhook: receiver answered 502"},
	}}}
	output := executeCommand(t, newRootCommandWithClient(api), "status")
	for _, want := range []string{"25", "safe-mode:t", "UNKNOWN", "2026-12-30T10:00:00Z", "receiver answered 502", "latest 1"} {
		if !strings.Contains(output, want) {
			t.Errorf("status lacks %q:\n%s", want, output)
		}
	}
}

func executeCommand(t *testing.T, command *cobra.Command, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	var errOut bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&errOut)
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		t.Fatalf("execute %v: %v stderr=%s", args, err, errOut.String())
	}
	return out.String()
}

func findCommand(t *testing.T, root *cobra.Command, path ...string) *cobra.Command {
	t.Helper()
	command, _, err := root.Find(path)
	if err != nil {
		t.Fatal(err)
	}
	return command
}

func approveWith(t *testing.T, api *fakeControlAPI, tty bool, stdin string, args ...string) (string, error) {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), "owner.pem")
	if _, err := identity.CreateLocalEd25519(keyPath, "owner"); err != nil {
		t.Fatal(err)
	}
	prev := stdinIsTTY
	stdinIsTTY = func() bool { return tty }
	t.Cleanup(func() { stdinIsTTY = prev })
	root := newRootCommandWithClient(api)
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(append([]string{"approve", "approval-1", "--owner-key", keyPath}, args...))
	err := root.Execute()
	return errOut.String(), err
}

func TestApproveRequiresConfirmation(t *testing.T) {
	api := &fakeControlAPI{}
	if _, err := approveWith(t, api, true, "no\n"); err == nil || api.approveCalls != 0 {
		t.Fatalf("unconfirmed approve: err=%v calls=%d", err, api.approveCalls)
	}
	shown, err := approveWith(t, api, true, "yes\n")
	if err != nil || api.approveCalls != 1 {
		t.Fatalf("confirmed approve: err=%v calls=%d", err, api.approveCalls)
	}
	if !strings.Contains(shown, "approval-1") {
		t.Fatalf("approval not displayed: %s", shown)
	}
	if _, err := approveWith(t, api, true, "yes\n", "--yes"); err == nil || api.approveCalls != 1 {
		t.Fatalf("--yes accepted on a TTY: err=%v calls=%d", err, api.approveCalls)
	}
}

func TestApproveNonInteractiveNeedsExplicitEnv(t *testing.T) {
	api := &fakeControlAPI{}
	t.Setenv("SUMMA42_APPROVE_NONINTERACTIVE", "")
	if _, err := approveWith(t, api, false, "", "--yes"); err == nil || api.approveCalls != 0 {
		t.Fatalf("--yes without env: err=%v calls=%d", err, api.approveCalls)
	}
	if _, err := approveWith(t, api, false, ""); err == nil || api.approveCalls != 0 {
		t.Fatalf("non-TTY without --yes: err=%v calls=%d", err, api.approveCalls)
	}
	t.Setenv("SUMMA42_APPROVE_NONINTERACTIVE", "1")
	if _, err := approveWith(t, api, false, "", "--yes"); err != nil || api.approveCalls != 1 {
		t.Fatalf("explicit non-interactive: err=%v calls=%d", err, api.approveCalls)
	}
}

func opApproval(t *testing.T, mutate func(*control.ApprovalDTO)) *control.ApprovalDTO {
	t.Helper()
	intent := []byte(`{"branch":"fix/x"}`)
	digest, err := operations.OperationApprovalDigest("github", "github.branch", "slot-1", "fp-1", 1, intent)
	if err != nil {
		t.Fatal(err)
	}
	a := &control.ApprovalDTO{ApprovalID: "approval-1", SubjectKind: "EXTERNAL_OPERATION", SubjectID: "op-1", RequestDigest: digest,
		Provider: "github", DescriptorType: "github.branch", EffectSlotID: "slot-1", IntentFingerprint: "fp-1", IntentRevision: 1,
		CanonicalIntent: intent, Attributes: map[string]any{"caller": "cube"}}
	if mutate != nil {
		mutate(a)
	}
	return a
}

func TestApproveDisplaysIntentAndBindsDigest(t *testing.T) {
	api := &fakeControlAPI{approval: opApproval(t, nil)}
	shown, err := approveWith(t, api, true, "yes\n")
	if err != nil || api.approveCalls != 1 || api.approveDigest != api.approval.RequestDigest {
		t.Fatalf("err=%v calls=%d digest=%q", err, api.approveCalls, api.approveDigest)
	}
	for _, want := range []string{"fix/x", "github.branch", "informational, not signed"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("output lacks %q: %s", want, shown)
		}
	}
	api = &fakeControlAPI{approval: opApproval(t, func(a *control.ApprovalDTO) { a.CanonicalIntent = nil })}
	if _, err := approveWith(t, api, true, "yes\n"); err == nil || api.approveCalls != 0 {
		t.Fatalf("approved without intent: err=%v", err)
	}
	api = &fakeControlAPI{approval: opApproval(t, func(a *control.ApprovalDTO) { a.CanonicalIntent = []byte(`{"branch":"evil"}`) })}
	if _, err := approveWith(t, api, true, "yes\n"); err == nil || api.approveCalls != 0 {
		t.Fatalf("approved intent not matching digest: err=%v", err)
	}
}
