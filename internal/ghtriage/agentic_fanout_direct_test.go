package ghtriage

// F49 fan-out tests, in-package.
//
// F49 (decision F00(b)) refuses plans carrying sub_tasks in production until
// F02 (scope intersection) lands. The refusal lives in the shared plan
// loader (PlanReviewer.loadPlan, reached by the plan reviewer and by
// Implementer.loadInput), so Prepare refuses a stored sub_tasks plan before
// any attempt is started, and the planner refuses a model-returned one as a
// validation failure. These tests exercise the fan-out executor by
// constructing the ImplementationInput directly and calling
// runFanOutAttempt (the card's "construct input directly"), rather than
// driving it through Implementer.Prepare, which now refuses. The fixture
// is an in-package mirror of the black-box driver fixture because the
// executor is unexported.
//
// TODO(F02): when the refusal is removed, restore end-to-end Prepare
// fan-out tests: drive these scenarios through Implementer.Prepare
// (loadInput -> stored plan -> fan-out) instead of calling
// runFanOutAttempt directly, and delete the direct-call scaffolding
// (fanoutStage.input, startParentAttempt) that skips the binding checks.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/ghissue"
	"github.com/SofiaFlux/summa42/internal/modelrun/modelruntest"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/runmanifest"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/testutil"
	"github.com/SofiaFlux/summa42/internal/verification"
	"github.com/SofiaFlux/summa42/internal/wake"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const (
	fanoutIssue    = "o/r#42"
	fanoutRevision = "2026-09-28T10:00:00Z"
)

type fanoutFixture struct {
	ctx           context.Context
	store         *state.Store
	clock         *testutil.Clock
	cases         *workflowcase.Service
	execSvc       *execution.Service
	verifSvc      *verification.Service
	manifests     *runmanifest.Service
	evidenceStore *evidence.Store
	driver        *Driver
	missionID     domain.ID
	envelope      domain.ID
	caseID        domain.ID
}

func newFanoutFixture(t *testing.T) *fanoutFixture {
	t.Helper()
	ctx := context.Background()
	store := testutil.OpenStore(t)
	clk := testutil.NewClock(time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC))
	purposes := purpose.New(store, clk)
	manifests := runmanifest.New(store, runmanifest.StaticContext{TEBProfile: teb.EnforcedOfflineProfile()})
	execSvc := execution.New(store, clk, purposes, manifests)
	verifSvc := verification.New(store, clk, execSvc)
	evidenceStore, err := evidence.New(store, t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	cases := workflowcase.New(store, clk, purposes)
	mission, err := purposes.CreateMission(ctx, "triage issues")
	if err != nil {
		t.Fatal(err)
	}
	envelope := domain.NewID("envelope")
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO resource_envelopes(envelope_id, hard_limit, created_at) VALUES (?, ?, ?)`,
		envelope, 100, clk.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	driver := NewDriver(cases, execSvc, verifSvc, manifests, evidenceStore, clk)
	return &fanoutFixture{ctx: ctx, store: store, clock: clk, cases: cases, execSvc: execSvc, verifSvc: verifSvc,
		manifests: manifests, evidenceStore: evidenceStore, driver: driver, missionID: mission, envelope: envelope}
}

// registerRevision materializes the fixture case and its triage task, and
// returns the task ID the decision is driven on.
func (f *fanoutFixture) registerRevision(t *testing.T) domain.ID {
	t.Helper()
	_, issue, err := ghissue.ParseObjectID(fanoutIssue)
	if err != nil {
		t.Fatalf("object %q carries no issue number: %v", fanoutIssue, err)
	}
	snapshot := Snapshot{Repo: "o/r", Issue: issue, Title: "Crash on save", Body: "it crashes",
		Author: "maintainer", Labels: []string{"bug"}, Triage: "bug", UpdatedAt: fanoutRevision}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshotObject, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "application/json", Kind: ghissue.SnapshotKind})
	if err != nil {
		t.Fatal(err)
	}
	createdCase, task, err := f.cases.EnsureAndMaterialize(f.ctx, f.execSvc,
		workflowcase.Observation{
			MissionID: f.missionID, Source: SourceGitHub, ObjectID: fanoutIssue,
			RevisionID: fanoutRevision, EvidenceID: string(snapshotObject.ID),
			FirstWork: workflow.WorkProposal{
				Kind:                 TaskClass,
				RequiredCapabilities: []string{RequiredCapability},
				AuthorityCeiling:     []string{RequiredCapability},
				ProposedActions:      []string{"github.issue.read"},
			},
			Grant:           workflow.Grant{Capabilities: []string{RequiredCapability}, Actions: []string{"github.issue.read"}},
			MaxSteps:        3,
			RemainingBudget: 10,
		},
		execution.TaskRequest{
			Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: f.missionID},
			TaskClass:            TaskClass,
			Objective:            "Triage " + fanoutIssue,
			AcceptanceCriteria:   []string{"triage decision recorded for " + fanoutRevision},
			RequiredCapabilities: []string{RequiredCapability},
			RequiredEnforcement:  domain.EnforcementEnforced,
			AuthorityCeiling:     []string{RequiredCapability},
			ResourceEnvelopeID:   f.envelope,
			IdempotencyKey:       "triage-" + fanoutIssue + "-" + fanoutRevision,
		})
	if err != nil {
		t.Fatal(err)
	}
	f.caseID = createdCase.ID
	return task.ID
}

func (f *fanoutFixture) snapshotEvidenceID(t *testing.T) string {
	t.Helper()
	object, _, found, err := f.evidenceStore.FindByKind(f.ctx, ghissue.SnapshotKind, 10,
		func(_ evidence.EvidenceObject, raw []byte) bool {
			var snapshot struct {
				UpdatedAt string `json:"updatedAt"`
			}
			if err := json.Unmarshal(raw, &snapshot); err != nil {
				return false
			}
			return snapshot.UpdatedAt == fanoutRevision
		})
	if err != nil || !found {
		t.Fatalf("snapshot for revision %s: found=%v err=%v", fanoutRevision, found, err)
	}
	return string(object.ID)
}

func (f *fanoutFixture) completeTaskWithDecision(t *testing.T, taskID domain.ID, decision Decision) {
	t.Helper()
	attempt, err := f.execSvc.StartAttempt(f.ctx, taskID, ExecutorKind, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	decision.SnapshotEvidenceID = f.snapshotEvidenceID(t)
	raw, err := decision.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	object, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "text/plain", Kind: KindDecision})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.verifSvc.CompleteAttempt(f.ctx, attempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{object.ID}}); err != nil {
		t.Fatal(err)
	}
}

func fanoutReadyToPlanDecision(issue int64, revision string) Decision {
	return Decision{
		Schema: DecisionSchema, Repository: "o/r", Issue: issue, Revision: revision,
		TriageRulesVersion: TriageRulesVersion, DispositionRulesVersion: DispositionRulesVersion,
		Stage1: Stage1Result{Triage: TriageBug, Signals: []string{"has-repro"}},
		Stage2: &Stage2Output{IsActionable: true, Scope: ScopeSmall, Rationale: "enough detail"},
		Stage3: &Stage3Result{Disposition: DispositionReadyToPlan, Rule: "actionable-without-repro-small-or-medium"},
	}
}

// fanoutStage advances the fixture case to the implementation stage with a
// stored plan carrying sub_tasks - the shape F49's production plan validation
// no longer accepts. It returns the implementation case, the materialized
// implementation task (eligible, no attempt yet), plus the stored plan,
// source-context and review evidence, which the caller cites in the
// directly-constructed implementation input.
func (f *fanoutFixture) fanoutStage(t *testing.T, cfg GroundingConfig, subTasks []PlanSubTask) (workflowcase.Case, domain.Task, domain.ID, domain.ID, domain.ID) {
	t.Helper()
	c, err := f.cases.Get(f.ctx, f.caseID)
	if err != nil {
		t.Fatal(err)
	}
	var decisionID domain.ID
	if err := f.store.DB().QueryRowContext(f.ctx,
		`SELECT evidence_id FROM evidence_objects WHERE kind=? ORDER BY rowid DESC LIMIT 1`,
		KindDecision).Scan(&decisionID); err != nil {
		t.Fatal(err)
	}
	if decisionID == "" {
		t.Fatal("no decision evidence for fixture case")
	}
	content := "# FanOut Repo\n"
	h := sha256.Sum256([]byte(content))
	srcSnap := repoworkspace.Snapshot{Schema: repoworkspace.Schema, Repository: "o/r", Commit: cfg.Source.Commit,
		Files: []repoworkspace.File{{Path: "README.md", SHA256: hex.EncodeToString(h[:]), Content: content}}}
	srcRaw, err := srcSnap.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	srcObj, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(srcRaw), evidence.Metadata{MediaType: DecisionMediaType, Kind: KindSourceContext})
	if err != nil {
		t.Fatal(err)
	}
	plan := Plan{
		Schema: PlanSchemaV2,
		Source: &PlanSource{
			BaseSHA:            cfg.Source.Commit,
			ContextEvidenceID:  srcObj.ID,
			ContextHash:        srcObj.ContentHash,
			AllowedPaths:       append([]string(nil), cfg.AllowedPaths...),
			ValidationCommands: append([][]string(nil), cfg.ValidationCommands...),
		},
		CaseID:             c.ID,
		DecisionEvidenceID: decisionID,
		SnapshotEvidenceID: domain.ID(c.ObservationEvidenceID),
		Repository:         "o/r",
		Issue:              42,
		Revision:           c.RevisionID,
		PlanOutput: PlanOutput{
			Summary:  "Split plan into parallel child tasks",
			Steps:    []PlanStep{{Objective: "Implement parallel sub-tasks", DoneWhen: "Both packages compile and pass"}},
			SubTasks: append([]PlanSubTask(nil), subTasks...),
		},
	}
	raw, err := plan.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	object, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: DecisionMediaType, Kind: KindPlan})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cases.Assess(f.ctx, workflowcase.AssessmentRequest{
		CaseID: c.ID, WorkID: c.CurrentWorkID, RemainingBudget: c.RemainingBudget,
		ProgressSignature: object.ContentHash, RequireLatestRevision: true,
		Assessment: workflow.Assessment{
			Verdict:     workflow.Continue,
			Reason:      PlanningAssessmentReason,
			EvidenceIDs: []string{string(object.ID)},
			Next: &workflow.WorkProposal{
				Kind:                 PlanReviewWorkKind,
				RequiredCapabilities: []string{RequiredCapability},
				AuthorityCeiling:     []string{RequiredCapability},
				ProposedActions:      []string{RequiredCapability},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	c2, err := f.cases.Get(f.ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	implTask, err := f.execSvc.CreateTask(f.ctx, execution.TaskRequest{
		Purpose:              domain.PurposeRef{Kind: domain.PurposeMission, ID: f.missionID},
		TaskClass:            ImplementationWorkKind,
		Objective:            "implementation",
		AcceptanceCriteria:   []string{"accepted plan review"},
		RequiredCapabilities: []string{"workspace.repo.write", "workspace.test"},
		RequiredEnforcement:  domain.EnforcementEnforced,
		AuthorityCeiling:     []string{"workspace.repo.write", "workspace.test"},
		ResourceEnvelopeID:   f.envelope,
		IdempotencyKey:       string(c2.CurrentWorkID),
	})
	if err != nil {
		t.Fatal(err)
	}
	implAttempt, err := f.execSvc.StartAttempt(f.ctx, implTask.ID, "plan-review", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reviewRec := PlanReviewRecord{
		Schema: PlanReviewVersion, CaseID: c2.ID, WorkID: c2.CurrentWorkID,
		TaskID: implTask.ID, AttemptID: implAttempt.ID,
		PlanEvidenceID: object.ID, ContextEvidenceID: srcObj.ID, BaseSHA: cfg.Source.Commit,
		PlanReviewOutput: PlanReviewOutput{Verdict: "ACCEPT", Reason: "fanout test fixture (F49 direct input)"},
	}
	reviewRaw, err := json.Marshal(reviewRec)
	if err != nil {
		t.Fatal(err)
	}
	revObj, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(reviewRaw), evidence.Metadata{MediaType: DecisionMediaType, Kind: KindPlanReview})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.verifSvc.CompleteAttempt(f.ctx, implAttempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{revObj.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.verifSvc.AcceptTask(f.ctx, implTask.ID, verification.AcceptanceRequest{
		VerifierID: domain.ID("github-plan-review-binding"), VerifierType: "github.issue.plan.review.binding.v1",
		CriteriaMet: true, EvidenceIDs: []domain.ID{revObj.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cases.Assess(f.ctx, workflowcase.AssessmentRequest{
		CaseID: c2.ID, WorkID: c2.CurrentWorkID, RemainingBudget: c2.RemainingBudget,
		ProgressSignature: revObj.ContentHash, RequireLatestRevision: true,
		PlanReviewVerdict: "ACCEPT",
		Assessment: workflow.Assessment{
			Verdict:     workflow.Continue,
			Reason:      "plan-review:ACCEPT: fanout test fixture (F49 direct input)",
			EvidenceIDs: []string{string(revObj.ID)},
			Next: &workflow.WorkProposal{
				Kind:                 ImplementationWorkKind,
				RequiredCapabilities: []string{"workspace.repo.write", "workspace.test"},
				AuthorityCeiling:     []string{"workspace.repo.write", "workspace.test"},
				ProposedActions:      []string{"workspace.repo.write", "workspace.test"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	c3, err := f.cases.Get(f.ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Materialize the implementation task with the exact template
	// Implementer.prepare uses, so a later Prepare on the same case reuses it
	// instead of tripping the idempotency conflict.
	expected := ImplementationRecord{Schema: ImplementationVersion, CaseID: c3.ID, WorkID: c3.CurrentWorkID,
		PlanEvidenceID: object.ID, ContextEvidenceID: srcObj.ID, ReviewEvidenceID: revObj.ID}
	payload, _ := json.Marshal(expected)
	parentTask, err := f.cases.MaterializeTask(f.ctx, f.execSvc, c3.ID, c3.CurrentWorkID, execution.TaskRequest{
		Objective:           "Implement accepted issue plan " + string(object.ID),
		PayloadJSON:         payload,
		AcceptanceCriteria:  []string{"Exact candidate, real validation and independent code review before acceptance"},
		RequiredEnforcement: domain.EnforcementUnenforced,
		ResourceEnvelopeID:  f.envelope,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c3, parentTask, object.ID, srcObj.ID, revObj.ID
}

func writeFanoutMockDocker(t *testing.T, baseSHA, stepBody string) (mockDocker, stateDir string) {
	t.Helper()
	tmp := t.TempDir()
	mockDocker = filepath.Join(tmp, "docker")
	stateDir = filepath.Join(tmp, "mock-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("d", 64)

	script := `#!/bin/sh
set -eu
STATE="` + stateDir + `"
cmd="$1"
shift
case "$cmd" in
  info) echo "29.1.3" ;;
  image)
    cat <<'EOF'
[{"Id":"sha256:` + digest + `","Config":{"Entrypoint":["/usr/local/bin/s42-entrypoint"],"Volumes":null}}]
EOF
    ;;
  create)
    cidfile=""
    for arg in "$@"; do
      case "$arg" in --cidfile=*) cidfile="${arg#--cidfile=}" ;; esac
    done
    argsfile=$(mktemp "$STATE/cid-XXXXXX")
    cid=$(basename "$argsfile")
    mv "$argsfile" "$STATE/$cid.args"
    printf '%s\n' "$@" > "$STATE/$cid.args"
    printf '%s\n' "$cid" > "$cidfile"
    echo "$cid"
    ;;
  inspect)
    cid="$1"
    argsfile="$STATE/$cid.args"
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    if [ -n "$out_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":["GIT_CONFIG_GLOBAL=/dev/null","GIT_CONFIG_NOSYSTEM=1","GIT_NO_REPLACE_OBJECTS=1"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":false},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$proxy_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$proxy_src","Destination":"/run/s42-proxy","RW":false}]}]
EOF
    else
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[]},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true}]}]
EOF
    fi
    ;;
  start)
    if [ "$1" = "-a" ]; then shift; fi
    cid="$1"
    argsfile="$STATE/$cid.args"
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    if [ -n "$out_src" ]; then
      if git -C "$ws_src" rev-parse --verify HEAD >/dev/null 2>&1 && ! git -C "$ws_src" diff-tree --quiet "` + baseSHA + `" HEAD; then
        git -C "$ws_src" bundle create "$out_src/candidate.bundle" "` + baseSHA + `..HEAD"
        touch "$STATE/export.done"
        echo "EXPORTED"
      else
        echo "NO_CHANGE"
      fi
    elif [ -n "$proxy_src" ]; then
      python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
` + stepBody + `
    else
      echo "OK"
    fi
    ;;
  kill|rm) exit 0 ;;
esac
`
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return mockDocker, stateDir
}

type fanoutNopUsageSink struct{}

func (*fanoutNopUsageSink) ReserveRequest(context.Context, domain.ID, string, string) (domain.ID, error) {
	return domain.ID("res_1"), nil
}
func (*fanoutNopUsageSink) SettleRequest(context.Context, domain.ID, domain.ID, string, int64, int64, string) error {
	return nil
}
func (*fanoutNopUsageSink) RecordEgressDenied(context.Context, domain.ID, string, string) error {
	return nil
}

type fanoutImplementModel struct{ calls atomic.Int64 }

func (m *fanoutImplementModel) Implement(context.Context, ImplementationInput) (ImplementationOutput, error) {
	m.calls.Add(1)
	return ImplementationOutput{}, errors.New("fan-out fixture: the model must not be called")
}

func newFanoutImplementer(t *testing.T, f *fanoutFixture) *Implementer {
	t.Helper()
	_, _, cleanup, err := modelruntest.Install()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := modelruntest.LockModelHome(); err != nil {
		t.Fatal(err)
	}
	v, err := repoworkspace.NewValidator(modelruntest.ValidationUser, modelruntest.User, nil, 0, filepath.Join(t.TempDir(), "validation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return NewImplementer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, &fanoutImplementModel{}).WithValidator(v)
}

type fanoutStage struct {
	f           *fanoutFixture
	c           workflowcase.Case
	parentTask  domain.Task
	planObj     domain.ID
	srcObj      domain.ID
	revObj      domain.ID
	cfg         GroundingConfig
	sourceRepo  string
	sourceState string
	mockDocker  string
	stateDir    string
}

// startParentAttempt starts the implementation attempt the way
// runAgenticAttempt does, for a test that drives runFanOutAttempt directly.
func (s *fanoutStage) startParentAttempt(t *testing.T) domain.Attempt {
	t.Helper()
	attempt, err := s.f.execSvc.StartAttempt(s.f.ctx, s.parentTask.ID, "github-issue-agentic-implementer", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return attempt
}

func readyFanOutStage(t *testing.T, subTasks []PlanSubTask, stepBody string, commands ...[]string) *fanoutStage {
	t.Helper()
	f := newFanoutFixture(t)
	taskID := f.registerRevision(t)
	f.completeTaskWithDecision(t, taskID, fanoutReadyToPlanDecision(42, fanoutRevision))
	// The driver verifies the decision and writes the accepted triage index
	// (loadPlan's "accepted triage citation"), exactly as the production tick does.
	result, err := f.driver.Tick(f.ctx, f.missionID)
	if err != nil || len(result.Failures) != 0 || result.Accepted != 1 {
		t.Fatalf("driver tick: result=%+v err=%v", result, err)
	}

	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "Owner")
	run("config", "user.email", "owner@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# FanOut Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-qm", "base commit")

	cfg := GroundingConfig{
		Source:             repoworkspace.Config{LocalPath: dir, Repository: "o/r", Commit: run("rev-parse", "HEAD"), Paths: []string{"README.md"}},
		AllowedPaths:       []string{"README.md"},
		ValidationCommands: [][]string{{"true"}},
	}
	if len(commands) > 0 {
		cfg.ValidationCommands = commands
	}

	c, err := f.cases.Get(f.ctx, f.caseID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(f.ctx,
		`UPDATE workflow_cases SET grant_json=? WHERE case_id=?`,
		`{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, c.ID); err != nil {
		t.Fatal(err)
	}
	c3, parentTask, planObj, srcObj, revObj := f.fanoutStage(t, cfg, subTasks)
	sourceState, err := repoworkspace.SourceState(f.ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	mockDocker, stateDir := writeFanoutMockDocker(t, cfg.Source.Commit, stepBody)
	return &fanoutStage{f: f, c: c3, parentTask: parentTask,
		planObj: planObj, srcObj: srcObj, revObj: revObj, cfg: cfg, sourceRepo: dir, sourceState: sourceState,
		mockDocker: mockDocker, stateDir: stateDir}
}

// input constructs the implementation input the way loadInput would return it
// for the stored plan, minus the binding checks the direct call skips.
func (s *fanoutStage) input(subTasks []PlanSubTask) ImplementationInput {
	return ImplementationInput{
		Schema:   ImplementationVersion,
		Question: "Implement accepted issue plan (F49 fan-out fixture)",
		Plan: Plan{
			Schema: PlanSchemaV2,
			Source: &PlanSource{
				BaseSHA:            s.cfg.Source.Commit,
				ContextEvidenceID:  s.srcObj,
				AllowedPaths:       append([]string(nil), s.cfg.AllowedPaths...),
				ValidationCommands: append([][]string(nil), s.cfg.ValidationCommands...),
			},
			CaseID:     s.c.ID,
			Repository: "o/r",
			Issue:      42,
			Revision:   s.c.RevisionID,
			PlanOutput: PlanOutput{
				Summary:  "Split plan into parallel child tasks",
				Steps:    []PlanStep{{Objective: "Implement parallel sub-tasks", DoneWhen: "Both packages compile and pass"}},
				SubTasks: append([]PlanSubTask(nil), subTasks...),
			},
		},
	}
}

func (s *fanoutStage) expected() ImplementationRecord {
	return ImplementationRecord{
		Schema:            ImplementationVersion,
		CaseID:            s.c.ID,
		WorkID:            s.c.CurrentWorkID,
		PlanEvidenceID:    s.planObj,
		ContextEvidenceID: s.srcObj,
		ReviewEvidenceID:  s.revObj,
	}
}

func (s *fanoutStage) fail(parentAttempt domain.Attempt) func(error) (ImplementationResult, error) {
	return func(cause error) (ImplementationResult, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(s.f.ctx), 5*time.Second)
		defer cancel()
		_ = s.f.execSvc.FailAttempt(cleanup, parentAttempt.ID, domain.FailureExecution, "fanout-direct-test", nil)
		return ImplementationResult{}, cause
	}
}

func (s *fanoutStage) implementer(t *testing.T, reg *teb.WatcherRegistry, watchInterval time.Duration) *Implementer {
	t.Helper()
	return s.implementerMode(t, reg, watchInterval, "required")
}

// implementerMode is implementer with an explicit agentic Mode, so refusal
// tests can cover every mode (required / preferred / off) instead of only
// the hardcoded "required".
func (s *fanoutStage) implementerMode(t *testing.T, reg *teb.WatcherRegistry, watchInterval time.Duration, mode string) *Implementer {
	t.Helper()
	digest := strings.Repeat("d", 64)
	return newFanoutImplementer(t, s.f).WithAgentic(AgenticConfig{
		Mode:                 mode,
		DockerBinary:         s.mockDocker,
		Image:                "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:           "/usr/local/bin/s42-entrypoint",
		CostControl:          "PREPAID_QUOTA",
		Model:                "claude-sonnet-4-5",
		Greenfield:           true,
		MaxParallelSandboxes: 2,
		Limits:               teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:            &fanoutNopUsageSink{},
		WatchRegistry:        reg,
		WatchInterval:        watchInterval,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	})
}

// containerCount counts sandbox containers the mock Docker created, which is
// the observable proof that a fan-out ran at all.
func (s *fanoutStage) containerCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(s.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".args") {
			n++
		}
	}
	return n
}

func TestPlanFanOutRunsParallelSandboxes(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	// Rendezvous proof inside mock Docker: subtask A creates started.A and waits for started.B
	// (and vice versa), proving BOTH sandboxes actually execute concurrently in separate workspaces!
	stepBody := `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      if [ "$child_obj" = "0" ]; then
        touch "$STATE/started.0"
        i=0
        while [ ! -f "$STATE/started.1" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.1" ] || { echo "subtask 0 did not observe concurrent subtask 1"; exit 31; }
        mkdir -p "$ws_src/pkg/alpha"
        printf 'package alpha\nfunc A() int { return 1 }\n' > "$ws_src/pkg/alpha/a.go"
        git -C "$ws_src" add pkg/alpha/a.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 0 alpha"
      else
        touch "$STATE/started.1"
        i=0
        while [ ! -f "$STATE/started.0" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.0" ] || { echo "subtask 1 did not observe concurrent subtask 0"; exit 32; }
        mkdir -p "$ws_src/pkg/beta"
        printf 'package beta\nfunc B() int { return 2 }\n' > "$ws_src/pkg/beta/b.go"
        git -C "$ws_src" add pkg/beta/b.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 1 beta"
      fi
`
	s := readyFanOutStage(t, subTasks, stepBody, []string{"test", "-f", "pkg/alpha/a.go"}, []string{"test", "-f", "pkg/beta/b.go"})
	parentAttempt := s.startParentAttempt(t)
	reg := teb.NewWatcherRegistry()
	impl := s.implementer(t, reg, 50*time.Millisecond)

	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, s.input(subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err != nil {
		t.Fatalf("fanout run failed: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected passing fanout record, got %+v", res.Record)
	}
	if strings.Join(res.Record.ChangedPaths, ",") != "pkg/alpha/a.go,pkg/beta/b.go" {
		t.Fatalf("merged ChangedPaths = %v, want [pkg/alpha/a.go pkg/beta/b.go]", res.Record.ChangedPaths)
	}
	if len(res.ChildTaskIDs) != 2 {
		t.Fatalf("expected 2 materialized child tasks, got %v", res.ChildTaskIDs)
	}
	for _, cid := range res.ChildTaskIDs {
		ct, err := s.f.execSvc.Task(s.f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.ParentTaskID != res.Record.TaskID || ct.State != domain.TaskSucceeded {
			t.Fatalf("child task %s unexpected: parent=%s (want %s) state=%s", cid, ct.ParentTaskID, res.Record.TaskID, ct.State)
		}
	}
	if len(reg.ActiveAttempts()) != 0 {
		t.Fatalf("WatcherRegistry leaked active attempts: %v", reg.ActiveAttempts())
	}
}

// TestRunAgenticAttemptDispatchesSubTasksPlanToFanOut guards the fan-out
// dispatch in runAgenticAttempt (Opus re-review of #201, 2026-12-09): the
// dispatch is the only production caller of runFanOutAttempt, and the F49
// refusal in the shared plan loader (loadInput/loadPlan) sits upstream of
// it, so a sub_tasks plan never reaches it in production today. The test
// drives runAgenticAttempt directly with a sub_tasks plan — the input
// loadInput would return once F02 removes the refusal — and asserts the
// plan fans out into parallel child sandboxes instead of running in a
// single sandbox. If F02 removes both refusals exactly as its card says,
// this dispatch is what brings fan-out back; without it a sub_tasks plan
// would silently run in one sandbox with its sub_tasks ignored, and the
// direct-call fan-out tests would not catch it.
//
// TODO(F02): when the refusal is removed, drive this scenario through
// Implementer.Prepare (loadInput -> stored plan -> fan-out) instead of
// calling runAgenticAttempt directly.
func TestRunAgenticAttemptDispatchesSubTasksPlanToFanOut(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	// Same rendezvous proof as TestPlanFanOutRunsParallelSandboxes: subtask
	// A creates started.A and waits for started.B (and vice versa), proving
	// BOTH sandboxes actually execute concurrently in separate workspaces.
	// A single-sandbox run has no SUMMA42_SUBTASK_INDEX, falls into the
	// else branch, and times out waiting for started.0.
	stepBody := `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      if [ "$child_obj" = "0" ]; then
        touch "$STATE/started.0"
        i=0
        while [ ! -f "$STATE/started.1" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.1" ] || { echo "subtask 0 did not observe concurrent subtask 1"; exit 31; }
        mkdir -p "$ws_src/pkg/alpha"
        printf 'package alpha\nfunc A() int { return 1 }\n' > "$ws_src/pkg/alpha/a.go"
        git -C "$ws_src" add pkg/alpha/a.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 0 alpha"
      else
        touch "$STATE/started.1"
        i=0
        while [ ! -f "$STATE/started.0" ] && [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done
        [ -f "$STATE/started.0" ] || { echo "subtask 1 did not observe concurrent subtask 0"; exit 32; }
        mkdir -p "$ws_src/pkg/beta"
        printf 'package beta\nfunc B() int { return 2 }\n' > "$ws_src/pkg/beta/b.go"
        git -C "$ws_src" add pkg/beta/b.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 1 beta"
      fi
`
	s := readyFanOutStage(t, subTasks, stepBody, []string{"test", "-f", "pkg/alpha/a.go"}, []string{"test", "-f", "pkg/beta/b.go"})
	reg := teb.NewWatcherRegistry()
	impl := s.implementer(t, reg, 50*time.Millisecond)

	res, err := impl.runAgenticAttempt(s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask,
		s.input(subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState)
	if err != nil {
		t.Fatalf("runAgenticAttempt with a sub_tasks plan failed: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected passing fanout record, got %+v", res.Record)
	}
	if strings.Join(res.Record.ChangedPaths, ",") != "pkg/alpha/a.go,pkg/beta/b.go" {
		t.Fatalf("merged ChangedPaths = %v, want [pkg/alpha/a.go pkg/beta/b.go]", res.Record.ChangedPaths)
	}
	if len(res.ChildTaskIDs) != 2 {
		t.Fatalf("expected 2 materialized child tasks (fan-out), got %v: a sub_tasks plan must not run in a single sandbox", res.ChildTaskIDs)
	}
	for _, cid := range res.ChildTaskIDs {
		ct, err := s.f.execSvc.Task(s.f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.ParentTaskID != res.Record.TaskID || ct.State != domain.TaskSucceeded {
			t.Fatalf("child task %s unexpected: parent=%s (want %s) state=%s", cid, ct.ParentTaskID, res.Record.TaskID, ct.State)
		}
	}
	if n := s.containerCount(t); n < 2 {
		t.Fatalf("expected at least 2 sandbox containers (one per child), mock Docker created %d", n)
	}
	if len(reg.ActiveAttempts()) != 0 {
		t.Fatalf("WatcherRegistry leaked active attempts: %v", reg.ActiveAttempts())
	}
}

func TestParentFreezeKillsAllChildSandboxes(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Slow child 0", DoneWhen: "done", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Slow child 1", DoneWhen: "done", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	s := readyFanOutStage(t, subTasks, `
      sleep 15
`)
	parentAttempt := s.startParentAttempt(t)
	reg := teb.NewWatcherRegistry()
	impl := s.implementer(t, reg, 40*time.Millisecond)

	runCtx, cancel := context.WithCancel(s.f.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := impl.runFanOutAttempt(runCtx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
			10*time.Minute, s.input(subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
		done <- err
	}()

	deadline := time.Now().Add(8 * time.Second)
	for len(reg.ActiveAttempts()) < 2 && time.Now().Before(deadline) {
		select {
		case earlyErr := <-done:
			t.Fatalf("fanout exited before both child sandboxes became active: %v", earlyErr)
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := len(reg.ActiveAttempts()); got != 2 {
		cancel()
		<-done
		t.Fatalf("expected 2 concurrent active child attempts in WatcherRegistry before freeze, got %d", got)
	}

	freezeAt := time.Now()
	cancel()
	err := <-done
	elapsed := time.Since(freezeAt)
	if err == nil {
		t.Fatal("expected cancelled fanout to fail")
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("parent freeze kill took %s (>= 5s bound)", elapsed)
	}
	if _, statErr := os.Stat(filepath.Join(s.stateDir, "export.done")); !os.IsNotExist(statErr) {
		t.Fatal("expected zero Step-2 bundle export after freeze kill")
	}
}

func TestOverlappingChildEditsFailClosed(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Child 0 touches shared.go", DoneWhen: "done"},
		{Objective: "Child 1 touches shared.go", DoneWhen: "done"},
	}
	s := readyFanOutStage(t, subTasks, `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      printf 'package main\nvar Who = "%s"\n' "$child_obj" > "$ws_src/shared.go"
      git -C "$ws_src" add shared.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "conflict $child_obj"
`)
	parentAttempt := s.startParentAttempt(t)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)

	_, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, s.input(subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if !errors.Is(err, repoworkspace.ErrOverlappingChildEdits) {
		t.Fatalf("expected ErrOverlappingChildEdits on conflicting child edits, got err=%v", err)
	}
}

// TestPrepareRefusesStoredSubTasksPlan drives the full production chain
// (Prepare -> loadInput) against a stored sub_tasks plan whose
// implementation task has not finished, and locks the F49 refusal end to
// end. Prepare holds the case before MaterializeTask/StartAttempt, so no
// attempt is consumed (no sandbox, no child tasks, no attempt row), and the
// case is BLOCKED with one assessment instead of failing on every tick.
//
// The refusal happens before any agentic-mode branching in
// tryPrepareAgentic, so it must hold for every mode: required, preferred,
// off, and no WithAgentic at all.
func TestPrepareRefusesStoredSubTasksPlan(t *testing.T) {
	modes := []struct {
		name        string
		mode        string // agentic Mode; ignored when withAgentic is false
		withAgentic bool
	}{
		{name: "required", mode: "required", withAgentic: true},
		{name: "preferred", mode: "preferred", withAgentic: true},
		{name: "off", mode: "off", withAgentic: true},
		{name: "no-agentic-config", withAgentic: false},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			subTasks := []PlanSubTask{
				{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
				{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
			}
			s := readyFanOutStage(t, subTasks, `true`)
			var impl *Implementer
			if tc.withAgentic {
				impl = s.implementerMode(t, teb.NewWatcherRegistry(), 50*time.Millisecond, tc.mode)
			} else {
				impl = newFanoutImplementer(t, s.f)
			}

			res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
			if err != nil {
				t.Fatalf("Prepare must hold a stored sub_tasks plan without an error in mode %q, got: %v", tc.name, err)
			}
			if !res.Held || res.EvidenceID != s.planObj || res.HeldReason != SubTasksRefusedImplementationReason {
				t.Fatalf("Prepare must report the case held on the plan in mode %q, got %+v", tc.name, res)
			}
			if res.Record != nil {
				t.Fatalf("refusal must not produce an implementation record in mode %q, got %+v", tc.name, res.Record)
			}
			held, err := s.f.cases.Get(s.f.ctx, s.c.ID)
			if err != nil {
				t.Fatal(err)
			}
			if held.State != workflowcase.Blocked {
				t.Fatalf("refused case must be BLOCKED in mode %q, got %s", tc.name, held.State)
			}
			records, err := s.f.cases.ListAssessments(s.f.ctx, s.c.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) == 0 || !strings.Contains(records[len(records)-1].RequestJSON, SubTasksRefusedImplementationReason) {
				t.Fatalf("hold must record %q in mode %q", SubTasksRefusedImplementationReason, tc.name)
			}
			// The next tick skips the held case instead of failing again.
			if _, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir()); !errors.Is(err, ErrCaseNotAtStage) {
				t.Fatalf("second Prepare on a held case must be a stage skip in mode %q, got: %v", tc.name, err)
			}
			if n := s.containerCount(t); n != 0 {
				t.Fatalf("refusal must not start any sandbox in mode %q, mock Docker created %d containers", tc.name, n)
			}
			var childCount int
			if err := s.f.store.DB().QueryRowContext(s.f.ctx,
				`SELECT count(*) FROM tasks WHERE parent_task_id = ?`, s.parentTask.ID).Scan(&childCount); err != nil {
				t.Fatal(err)
			}
			if childCount != 0 {
				t.Fatalf("refusal must not materialize child tasks in mode %q, found %d", tc.name, childCount)
			}
			var attemptCount int
			if err := s.f.store.DB().QueryRowContext(s.f.ctx,
				`SELECT count(*) FROM attempts WHERE task_id = ?`, s.parentTask.ID).Scan(&attemptCount); err != nil {
				t.Fatal(err)
			}
			if attemptCount != 0 {
				t.Fatalf("refusal before StartAttempt must not start any attempt in mode %q, found %d", tc.name, attemptCount)
			}
		})
	}
}

// TestPathInOwnerScopeIgnoresSubTaskScope pins the F49 review fix in
// pathInOwnerScope: sub_task AllowedPaths/AllowedPrefixes are model-written
// scope, not owner scope, so a path covered only by a sub_task must not
// validate a stored implementation record until F02 intersects the scopes.
func TestPathInOwnerScopeIgnoresSubTaskScope(t *testing.T) {
	impl := NewImplementer(nil, nil, nil, nil, nil)
	plan := Plan{
		Source: &PlanSource{AllowedPaths: []string{"README.md"}},
		PlanOutput: PlanOutput{
			SubTasks: []PlanSubTask{{Objective: "Write pkg/alpha", DoneWhen: "done", AllowedPrefixes: []string{"pkg/alpha/"}}},
		},
	}
	if !impl.pathInOwnerScope(plan, "README.md") {
		t.Fatal("owner allowed_paths must stay in scope")
	}
	if impl.pathInOwnerScope(plan, "pkg/alpha/a.go") {
		t.Fatal("a path covered only by a sub_task prefix must not be in owner scope (F49; requires F02)")
	}
}

// TestPathInOwnerScopeAcceptsConfiguredAllowedPaths pins that the operator's
// agentic AllowedPaths are owner scope: the sandbox (and every fan-out child
// that inherits them) may write them, so replay must accept them too.
func TestPathInOwnerScopeAcceptsConfiguredAllowedPaths(t *testing.T) {
	impl := NewImplementer(nil, nil, nil, nil, nil).WithAgentic(AgenticConfig{AllowedPaths: []string{"README.md"}, AllowedPrefixes: []string{"internal/"}})
	plan := Plan{Source: &PlanSource{}}
	for _, p := range []string{"README.md", "internal/x.go"} {
		if !impl.pathInOwnerScope(plan, p) {
			t.Fatalf("%s is configured owner scope and must be accepted", p)
		}
	}
	if impl.pathInOwnerScope(plan, "docs/x.md") {
		t.Fatal("a path outside the configured owner scope must be refused")
	}
	if !impl.subTaskInOwnerScope(plan, PlanSubTask{AllowedPaths: []string{"README.md"}}) {
		t.Fatal("a sub_task limited to a configured owner path is inside owner scope")
	}
}

// TestLoadInputAcceptsStoredSubTasksPlan pins that the shared loader does
// not refuse sub_tasks: code review and publication reach it through
// loadInput, and a pre-F49 fan-out whose work is already done must still be
// reviewed and published. The refusals sit in reviewCase and Prepare.
func TestLoadInputAcceptsStoredSubTasksPlan(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	input, planID, _, _, err := newFanoutImplementer(t, s.f).loadInput(s.f.ctx, s.c)
	if err != nil {
		t.Fatalf("loadInput must accept a stored sub_tasks plan for later stages: %v", err)
	}
	if planID != s.planObj || len(input.Plan.SubTasks) != 1 {
		t.Fatalf("loadInput returned plan %s with %d sub_tasks, want %s with 1", planID, len(input.Plan.SubTasks), s.planObj)
	}
}

// TestPrepareDoesNotHoldFinishedSubTasksImplementation pins that a pre-F49
// implementation task that already finished is not held: replay only
// re-reads its record, so the case can go on to code review.
func TestPrepareDoesNotHoldFinishedSubTasksImplementation(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := newFanoutImplementer(t, s.f)
	if _, err := s.f.store.DB().ExecContext(s.f.ctx, `UPDATE tasks SET state=? WHERE task_id=?`, string(domain.TaskSucceeded), s.parentTask.ID); err != nil {
		t.Fatal(err)
	}
	held, err := impl.holdSubTasksPlan(s.f.ctx, s.c, s.planObj)
	if err != nil || held {
		t.Fatalf("finished implementation must not be held: held=%v err=%v", held, err)
	}
	c, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != workflowcase.Active {
		t.Fatalf("finished implementation must leave the case ACTIVE, got %s", c.State)
	}
}

// TestFanOutRefusesSubTaskOutsideOwnerScope covers the non-greenfield case:
// a child must not write under a model-written prefix outside the owner
// prefixes, or the fresh run would pass while replay/resumeStaged later
// reject the same record as exceeding owner scope.
func TestFanOutRefusesSubTaskOutsideOwnerScope(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "done", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	impl.agentic.Greenfield = false
	impl.agentic.AllowedPrefixes = []string{"internal/"}
	parentAttempt := s.startParentAttempt(t)

	_, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, s.input(subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if !errors.Is(err, ErrSubTasksRefused) || !strings.Contains(err.Error(), "sub_task 1") {
		t.Fatalf("expected ErrSubTasksRefused for sub_task 1, got: %v", err)
	}
	if n := s.containerCount(t); n != 0 {
		t.Fatalf("refusal must not start any sandbox, mock Docker created %d containers", n)
	}
	var childCount int
	if err := s.f.store.DB().QueryRowContext(s.f.ctx,
		`SELECT count(*) FROM tasks WHERE parent_task_id = ?`, s.parentTask.ID).Scan(&childCount); err != nil {
		t.Fatal(err)
	}
	if childCount != 0 {
		t.Fatalf("refusal must not create child tasks, found %d", childCount)
	}
}

func TestSubTaskInOwnerScope(t *testing.T) {
	plan := Plan{Source: &PlanSource{AllowedPaths: []string{"README.md"}}}
	nonGreen := NewImplementer(nil, nil, nil, nil, nil).WithAgentic(AgenticConfig{AllowedPrefixes: []string{"internal/"}})
	green := NewImplementer(nil, nil, nil, nil, nil).WithAgentic(AgenticConfig{Greenfield: true})
	noAgentic := NewImplementer(nil, nil, nil, nil, nil)
	var nilImpl *Implementer
	cases := []struct {
		name string
		impl *Implementer
		st   PlanSubTask
		want bool
	}{
		{"inherits owner scope", nonGreen, PlanSubTask{}, true},
		{"prefix inside owner prefix", nonGreen, PlanSubTask{AllowedPrefixes: []string{"internal/alpha/"}}, true},
		{"prefix equal to owner prefix", nonGreen, PlanSubTask{AllowedPrefixes: []string{"internal"}}, true},
		{"prefix outside owner prefix", nonGreen, PlanSubTask{AllowedPrefixes: []string{"pkg/alpha/"}}, false},
		{"prefix sharing only a name start", nonGreen, PlanSubTask{AllowedPrefixes: []string{"internalx/"}}, false},
		{"owner path", nonGreen, PlanSubTask{AllowedPaths: []string{"README.md"}}, true},
		{"path outside owner scope", nonGreen, PlanSubTask{AllowedPaths: []string{"pkg/a.go"}}, false},
		{"greenfield prefix", green, PlanSubTask{AllowedPrefixes: []string{"pkg/alpha/"}}, true},
		// Thread 12: with no agentic config the guard must not approve a
		// sub_task just because there is nothing to check it against.
		// pathInOwnerScope returns false for the same input, so the guard
		// agreeing would reopen the gap it was meant to close.
		{"nil agentic with prefixes", noAgentic, PlanSubTask{AllowedPrefixes: []string{"pkg/alpha/"}}, false},
		{"nil agentic without scope", noAgentic, PlanSubTask{}, true},
		{"nil implementer with prefixes", nilImpl, PlanSubTask{AllowedPrefixes: []string{"pkg/alpha/"}}, false},
		{"nil implementer without scope", nilImpl, PlanSubTask{}, true},
	}
	for _, tc := range cases {
		if got := tc.impl.subTaskInOwnerScope(plan, tc.st); got != tc.want {
			t.Errorf("%s: subTaskInOwnerScope = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ownerPrefixesImplementer returns the fan-out implementer with a
// non-greenfield owner scope limited to cmd/, the shape Opus's thread 9
// scenario uses: owner prefixes ["cmd/"], sub_task prefixes ["internal/"].
func (s *fanoutStage) ownerPrefixesImplementer(t *testing.T) *Implementer {
	t.Helper()
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	impl.agentic.Greenfield = false
	impl.agentic.AllowedPrefixes = []string{"cmd/"}
	return impl
}

// storePreF49ImplementationRecord stores a fabricated pre-F49 implementation
// record for the parent attempt: its ChangedPaths are covered only by the
// sub_task prefix, not by the owner scope. The record binds to the stored
// plan, the attempt and its fence exactly like a real fan-out record, so
// replay/resumeStaged accept it on every field except the scope check under
// test. workspace is the staged checkout the record cites; replay ignores
// it, resumeStaged verifies the candidate against it.
func (s *fanoutStage) storePreF49ImplementationRecord(t *testing.T, attempt domain.Attempt, workspace string, candidate repoworkspace.Candidate) domain.ID {
	t.Helper()
	task, err := s.f.execSvc.Task(s.f.ctx, s.parentTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := ImplementationRecord{
		Schema: ImplementationVersion, CaseID: s.c.ID, WorkID: s.c.CurrentWorkID,
		PlanEvidenceID: s.planObj, ContextEvidenceID: s.srcObj, ReviewEvidenceID: s.revObj,
		TaskID: s.parentTask.ID, AttemptID: attempt.ID, Fence: task.CurrentFence,
		BaseSHA: s.cfg.Source.Commit, SourceStateHash: s.sourceState, Workspace: workspace,
		Commands:  []repoworkspace.CommandResult{{Argv: []string{"true"}, ExitCode: 0, Passed: true}},
		AllPassed: true,
	}
	record.Candidate = candidate
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	object, err := s.f.evidenceStore.Put(s.f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "application/json", Kind: KindImplementation, Subject: string(attempt.ID)})
	if err != nil {
		t.Fatal(err)
	}
	return object.ID
}

// stagedWorkspace clones the fixture source repo and commits internal/x.go
// on top of the base commit, returning the workspace dir and the candidate
// repoworkspace.inspectCandidate computes for it, so a staged record citing
// this workspace passes VerifyCandidate.
func stagedWorkspace(t *testing.T, sourceRepo, baseSHA string) (string, repoworkspace.Candidate) {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "staged-ws")
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("", "clone", "-q", sourceRepo, ws)
	run(ws, "config", "user.name", "Owner")
	run(ws, "config", "user.email", "owner@example.invalid")
	if err := os.MkdirAll(filepath.Join(ws, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "internal", "x.go"), []byte("package internal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(ws, "add", "internal/x.go")
	run(ws, "commit", "-qm", "pre-F49 fan-out change")
	head := run(ws, "rev-parse", "HEAD")
	tree := run(ws, "rev-parse", "HEAD^{tree}")
	// Diff hash exactly as inspectCandidate computes it.
	cmd := exec.Command("git", "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--binary", "--full-index", baseSHA, head, "--")
	cmd.Dir = ws
	cmd.Env = env
	diffOut, err := cmd.Output()
	if err != nil {
		t.Fatalf("git diff for candidate hash: %v", err)
	}
	sum := sha256.Sum256(diffOut)
	return ws, repoworkspace.Candidate{
		BaseSHA: baseSHA, CandidateSHA: head, TreeSHA: tree,
		DiffHash: hex.EncodeToString(sum[:]), ChangedPaths: []string{"internal/x.go"},
	}
}

// registerNewerRevision registers a newer revision of the same issue, so the
// fixture case's stored plan is superseded: any Assess with
// RequireLatestRevision on it must fail.
func (f *fanoutFixture) registerNewerRevision(t *testing.T) {
	t.Helper()
	newerRevision := "2026-09-28T11:00:00Z"
	_, issue, err := ghissue.ParseObjectID(fanoutIssue)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Snapshot{Repo: "o/r", Issue: issue, Title: "Crash on save", Body: "it crashes",
		Author: "maintainer", Labels: []string{"bug"}, Triage: "bug", UpdatedAt: newerRevision}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshotObject, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "application/json", Kind: ghissue.SnapshotKind})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cases.Ensure(f.ctx, workflowcase.Observation{
		MissionID: f.missionID, Source: SourceGitHub, ObjectID: fanoutIssue,
		RevisionID: newerRevision, EvidenceID: string(snapshotObject.ID),
		FirstWork: workflow.WorkProposal{
			Kind:                 TaskClass,
			RequiredCapabilities: []string{RequiredCapability},
			AuthorityCeiling:     []string{RequiredCapability},
			ProposedActions:      []string{"github.issue.read"},
		},
		Grant:           workflow.Grant{Capabilities: []string{RequiredCapability}, Actions: []string{"github.issue.read"}},
		MaxSteps:        3,
		RemainingBudget: 10,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPrepareReplaysFinishedSubTasksImplementationOutsideOwnerScope is the
// thread 9 scenario: owner prefixes ["cmd/"], a pre-F49 plan with a
// sub_task allowed_prefixes ["internal/"], fan-out finished with
// ChangedPaths ["internal/x.go"] (task Succeeded). Replay must re-read the
// stored record instead of failing every tick with "record exceeds owner
// scope".
func TestPrepareReplaysFinishedSubTasksImplementationOutsideOwnerScope(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := s.ownerPrefixesImplementer(t)
	attempt := s.startParentAttempt(t)
	recordID := s.storePreF49ImplementationRecord(t, attempt, "", repoworkspace.Candidate{
		BaseSHA: s.cfg.Source.Commit, CandidateSHA: s.cfg.Source.Commit, TreeSHA: s.cfg.Source.Commit,
		DiffHash: strings.Repeat("b", 64), ChangedPaths: []string{"internal/x.go"},
	})
	if _, err := s.f.verifSvc.CompleteAttempt(s.f.ctx, attempt.ID, verification.CompletionManifest{EvidenceIDs: []domain.ID{recordID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.f.verifSvc.AcceptTask(s.f.ctx, s.parentTask.ID, verification.AcceptanceRequest{
		VerifierID: domain.ID("box-implementation-verifier"), VerifierType: "BOX",
		CriteriaMet: true, EvidenceIDs: []domain.ID{recordID},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare must replay a finished pre-F49 fan-out instead of failing it: %v", err)
	}
	if !res.Reused || res.Record == nil || len(res.Record.ChangedPaths) != 1 || res.Record.ChangedPaths[0] != "internal/x.go" {
		t.Fatalf("Prepare must reuse the stored record with its sub_task-scope path, got %+v", res)
	}
}

// TestPrepareResumesInflightSubTasksAttemptBeforeHolding is the thread 10
// scenario with a staged record: the pre-F49 fan-out emitted its record
// and crashed before CompleteAttempt, so the task is still Executing with a
// CurrentAttemptID. Prepare must resume the staged record instead of
// holding the case and orphaning the attempt.
func TestPrepareResumesInflightSubTasksAttemptBeforeHolding(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := s.ownerPrefixesImplementer(t)
	attempt := s.startParentAttempt(t)
	ws, candidate := stagedWorkspace(t, s.sourceRepo, s.cfg.Source.Commit)
	s.storePreF49ImplementationRecord(t, attempt, ws, candidate)
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare must resume the staged pre-F49 record instead of failing it: %v", err)
	}
	if !res.Reused || res.Record == nil || len(res.Record.ChangedPaths) != 1 || res.Record.ChangedPaths[0] != "internal/x.go" {
		t.Fatalf("Prepare must resume the staged record with its sub_task-scope path, got %+v", res)
	}
	att, err := s.f.execSvc.Attempt(s.f.ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if att.State != domain.AttemptCompleted {
		t.Fatalf("resumed attempt must be COMPLETED, got %s", att.State)
	}
	task, err := s.f.execSvc.Task(s.f.ctx, s.parentTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != domain.TaskAwaitingVerification {
		t.Fatalf("resumed task must be AWAITING_VERIFICATION, got %s", task.State)
	}
	c, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.State == workflowcase.Blocked {
		t.Fatal("resumed case must not be held")
	}
}

// TestPrepareWaitsForLeaseExpiryBeforeHoldingInflightSubTasksAttempt is the
// thread 10 scenario with no staged record. While the attempt's lease is
// live it may belong to a run that is still going (another process or a
// manual summa42-box implement), so Prepare must return Busy and leave the
// attempt alone. Once the lease has expired and RecoverExpiredLeases has made
// the task Eligible, the next Prepare holds the case.
func TestPrepareWaitsForLeaseExpiryBeforeHoldingInflightSubTasksAttempt(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := newFanoutImplementer(t, s.f)
	attempt := s.startParentAttempt(t)
	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil || !res.Busy || res.Held {
		t.Fatalf("a live in-flight sub_tasks attempt must be Busy, not held or failed: res=%+v err=%v", res, err)
	}
	att, err := s.f.execSvc.Attempt(s.f.ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if att.State == domain.AttemptFailed {
		t.Fatal("Prepare must not fail an attempt whose lease is still live")
	}
	if c, err := s.f.cases.Get(s.f.ctx, s.c.ID); err != nil || c.State == workflowcase.Blocked {
		t.Fatalf("case must not be held while the attempt is live: state=%s err=%v", c.State, err)
	}

	s.f.clock.Advance(10*time.Minute + time.Second)
	if _, err := wake.New(s.f.store, s.f.clock, nil).RecoverExpiredLeases(s.f.ctx); err != nil {
		t.Fatal(err)
	}
	res, err = impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil || !res.Held {
		t.Fatalf("after lease recovery the sub_tasks case must be held: res=%+v err=%v", res, err)
	}
	task, err := s.f.execSvc.Task(s.f.ctx, s.parentTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State == domain.TaskExecuting {
		t.Fatalf("recovered task must not stay EXECUTING, got %s", task.State)
	}
	held, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held.State != workflowcase.Blocked {
		t.Fatalf("recovered in-flight case must be BLOCKED, got %s", held.State)
	}
}

// TestHoldSubTasksPlanKeepsProgressSignature pins that the hold carries the
// case's stored ProgressSignature, like the plan-review holds: Assess writes
// the request's signature, so without it the hold would clear the signature
// and no-progress detection would have nothing to compare against after an
// operator unblocks the case.
func TestHoldSubTasksPlanKeepsProgressSignature(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	if _, err := s.f.store.DB().ExecContext(s.f.ctx, `UPDATE workflow_cases SET progress_signature=? WHERE case_id=?`, "sig-before-hold", s.c.ID); err != nil {
		t.Fatal(err)
	}
	c, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	held, err := newFanoutImplementer(t, s.f).holdSubTasksPlan(s.f.ctx, c, s.planObj)
	if err != nil || !held {
		t.Fatalf("hold: held=%v err=%v", held, err)
	}
	after, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != workflowcase.Blocked || after.ProgressSignature != "sig-before-hold" {
		t.Fatalf("hold must block and keep the progress signature: state=%s signature=%q", after.State, after.ProgressSignature)
	}
}

// TestHoldSubTasksPlanOnSupersededRevision is the thread 11 scenario at
// the site Opus flagged: the issue already has a newer revision, so Assess
// with RequireLatestRevision would fail. The hold must still land — like
// the plan-review hold, it carries no revision requirement — and must not
// be reported as a policy refusal.
//
// Note: this tests the hold itself, not Prepare end to end. Prepare on a
// superseded case still fails earlier, in loadInput/loadPlan with
// "newer issue revision exists", for every plan (not only sub_tasks ones);
// that pre-existing path is out of scope here, and the driver supersedes
// such cases on its own tick.
func TestHoldSubTasksPlanOnSupersededRevision(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	s.f.registerNewerRevision(t)
	impl := newFanoutImplementer(t, s.f)
	held, err := impl.holdSubTasksPlan(s.f.ctx, s.c, s.planObj)
	if err != nil {
		t.Fatalf("hold must land even on a superseded revision, got: %v", err)
	}
	if errors.Is(err, ErrSubTasksRefused) {
		t.Fatal("a stale-revision hold must not be labelled a policy refusal")
	}
	if !held {
		t.Fatal("superseded-revision sub_tasks case must be held")
	}
	heldCase, err := s.f.cases.Get(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if heldCase.State != workflowcase.Blocked {
		t.Fatalf("superseded-revision sub_tasks case must be BLOCKED, got %s", heldCase.State)
	}
	records, err := s.f.cases.ListAssessments(s.f.ctx, s.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 || !strings.Contains(records[len(records)-1].RequestJSON, SubTasksRefusedImplementationReason) {
		t.Fatalf("hold must record %q", SubTasksRefusedImplementationReason)
	}
}
