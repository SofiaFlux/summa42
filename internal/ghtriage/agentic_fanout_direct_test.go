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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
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
func (f *fanoutFixture) fanoutStage(t *testing.T, cfg GroundingConfig, subTasks []PlanSubTask) (workflowcase.Case, domain.Task, domain.ID, domain.ID, domain.ID, domain.ID, string) {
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
	return c3, parentTask, object.ID, srcObj.ID, revObj.ID, decisionID, srcObj.ContentHash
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
    if grep -q 's42-probe-' "$argsfile" 2>/dev/null; then
      # Probe container: the inspect-fail control file makes its inspect
      # fail, so the pre-start inspect evidence is missing (F01).
      if [ -f "$STATE/inspect-fail" ]; then echo "inspect failed (test control)" >&2; exit 1; fi
    fi
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    plan_src=$(grep -o 'src=[^,]*,dst=/task/plan.md[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    # F12 ownership/cleanup helpers: exactly /workspace + /out, both rw.
    if grep -q -- '--label=summa42.role=ownership' "$argsfile" 2>/dev/null; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"0:0","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_CHOWN","CAP_DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif grep -q -- '--label=summa42.role=cleanup' "$argsfile" 2>/dev/null; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":[]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$out_src" ]; then
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/bin/sh"],"Env":["GIT_CONFIG_GLOBAL=/dev/null","GIT_CONFIG_NOSYSTEM=1","GIT_NO_REPLACE_OBJECTS=1"]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":false},{"Type":"bind","Source":"$out_src","Destination":"/out","RW":true}]}]
EOF
    elif [ -n "$proxy_src" ]; then
      plan_mount=""
      if [ -n "$plan_src" ]; then plan_mount=",{\"Type\":\"bind\",\"Source\":\"$plan_src\",\"Destination\":\"/task/plan.md\",\"RW\":false}"; fi
      plan_env=""
      if grep -q 'SUMMA42_PLAN_PATH=/task/plan.md' "$argsfile"; then plan_env=',"SUMMA42_PLAN_PATH=/task/plan.md"'; fi
      cat <<EOF
[{"Id":"$cid","Config":{"User":"65532:65532","Entrypoint":["/usr/local/bin/s42-entrypoint"],"Env":["ANTHROPIC_AUTH_TOKEN=s42-placeholder"$plan_env]},"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":null,"SecurityOpt":["no-new-privileges"],"Privileged":false,"NetworkMode":"none","PidMode":"","IpcMode":"private","PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":500000000,"ExtraHosts":null,"Dns":null,"Devices":[],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,size=67108864,uid=65532,gid=65532"}},"Mounts":[{"Type":"bind","Source":"$ws_src","Destination":"/workspace","RW":true},{"Type":"bind","Source":"$proxy_src","Destination":"/run/s42-proxy","RW":false}$plan_mount]}]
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
    if grep -q 's42-probe-' "$argsfile" 2>/dev/null; then
      # Probe container (F01): emulate the in-container negative egress
      # probe — GET /s42/probe through the bridge and exit 0 only when
      # direct egress is blocked; the probe-fail control file makes it
      # exit 1. It commits nothing.
      proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
      if [ -n "$proxy_src" ] && [ -S "$proxy_src/proxy.sock" ]; then
        python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect("'"${proxy_src}/proxy.sock"'"); s.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: unix\r\n\r\n"); s.recv(64)'
      fi
      if [ -f "$STATE/probe-fail" ]; then echo "probe failed: direct egress reachable" >&2; exit 1; fi
      echo "PROBE_OK"
      exit 0
    fi
    ws_src=$(grep -o 'src=[^,]*,dst=/workspace[^ ]*' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    proxy_src=$(grep -o 'src=[^,]*,dst=/run/s42-proxy' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    out_src=$(grep -o 'src=[^,]*,dst=/out' "$argsfile" | head -n1 | sed 's/^src=//;s/,dst=.*//' || true)
    if grep -q -- '--label=summa42.role=ownership' "$argsfile" 2>/dev/null || grep -q -- '--label=summa42.role=cleanup' "$argsfile" 2>/dev/null; then
      # F12 helpers: no-op success (real chown/emptying is tested in teb;
      # deleting workspace contents here would break the export/agent mocks).
      echo "OK"
      exit 0
    fi
    if [ -n "$out_src" ]; then
      if git -C "$ws_src" rev-parse --verify HEAD >/dev/null 2>&1 && ! git -C "$ws_src" diff-tree --quiet "` + baseSHA + `" HEAD; then
        rm -f "$out_src/candidate.bundle"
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
func (*fanoutNopUsageSink) CheckAttemptGate(context.Context, domain.ID) error { return nil }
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
	decisionObj domain.ID
	contextHash string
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
	return readyFanOutStageWithPlanPaths(t, subTasks, stepBody, []string{"README.md"}, commands...)
}

// readyFanOutStageWithPlanPaths is readyFanOutStage with an explicit plan
// contract: the stored plan's Source.AllowedPaths is planPaths, so a test
// that drives fan-out through Prepare can give the plan a contract that
// covers the files its sub-tasks write (F02: the unified owner scope is
// plan ∩ manifest, so a plan that never names a file refuses the fan-out
// that would write it).
func readyFanOutStageWithPlanPaths(t *testing.T, subTasks []PlanSubTask, stepBody string, planPaths []string, commands ...[]string) *fanoutStage {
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
		AllowedPaths:       planPaths,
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
	c3, parentTask, planObj, srcObj, revObj, decisionObj, contextHash := f.fanoutStage(t, cfg, subTasks)
	sourceState, err := repoworkspace.SourceState(f.ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	mockDocker, stateDir := writeFanoutMockDocker(t, cfg.Source.Commit, stepBody)
	return &fanoutStage{f: f, c: c3, parentTask: parentTask,
		planObj: planObj, srcObj: srcObj, revObj: revObj, decisionObj: decisionObj, contextHash: contextHash, cfg: cfg, sourceRepo: dir, sourceState: sourceState,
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
				ContextHash:        s.contextHash,
				AllowedPaths:       append([]string(nil), s.cfg.AllowedPaths...),
				ValidationCommands: append([][]string(nil), s.cfg.ValidationCommands...),
			},
			CaseID:             s.c.ID,
			DecisionEvidenceID: s.decisionObj,
			SnapshotEvidenceID: domain.ID(s.c.ObservationEvidenceID),
			Repository:         "o/r",
			Issue:              42,
			Revision:           s.c.RevisionID,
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
		ProviderRoutes:       testCredentialedProviderRoutes(),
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

	// F02: the plan contract must name the files the children write, or
	// the unified owner scope refuses the fan-out before it starts.
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "pkg/alpha/a.go", "pkg/beta/b.go")
	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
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

// TestPrepareFansOutStoredSubTasksPlan guards the fan-out dispatch end to
// end (Opus re-review of #201, 2026-12-09): the dispatch in
// runAgenticAttempt is the only production caller of runFanOutAttempt, and
// F02 removed the refusals that kept a sub_tasks plan from reaching it, so
// the test drives the full production chain — Prepare -> loadInput ->
// stored plan -> fan-out — and asserts the plan fans out into parallel
// child sandboxes instead of running in a single sandbox. Without this
// dispatch a sub_tasks plan would silently run in one sandbox with its
// sub_tasks ignored, and the direct-call fan-out tests would not catch it.
func TestPrepareFansOutStoredSubTasksPlan(t *testing.T) {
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
	// F02: the stored plan's contract names the files the children write,
	// so the unified owner scope admits the fan-out.
	s := readyFanOutStageWithPlanPaths(t, subTasks, stepBody, []string{"README.md", "pkg/alpha/a.go", "pkg/beta/b.go"}, []string{"test", "-f", "pkg/alpha/a.go"}, []string{"test", "-f", "pkg/beta/b.go"})
	reg := teb.NewWatcherRegistry()
	impl := s.implementer(t, reg, 50*time.Millisecond)

	res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare with a sub_tasks plan failed: %v", err)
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

	// F02: the plan contract must cover the sub-task prefixes, or the
	// unified owner scope refuses the fan-out before any child starts.
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "pkg/alpha/a.go", "pkg/beta/b.go")
	runCtx, cancel := context.WithCancel(s.f.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := impl.runFanOutAttempt(runCtx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
			10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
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

	// F02: the plan contract must name the shared file, or the unified
	// owner scope refuses the fan-out before the children can conflict.
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "shared.go")
	_, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if !errors.Is(err, repoworkspace.ErrOverlappingChildEdits) {
		t.Fatalf("expected ErrOverlappingChildEdits on conflicting child edits, got err=%v", err)
	}
}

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
		t.Fatal("a path covered only by a sub_task prefix must not be in owner scope (F02: sub_task scope is not owner scope)")
	}
}

// TestPathInOwnerScopeAcceptsConfiguredAllowedPaths pins the F02
// intersection: the operator's agentic AllowedPaths are owner scope only
// where the plan contract also names them, so replay accepts a path in
// both, and refuses a path the plan names but the manifest does not.
func TestPathInOwnerScopeAcceptsConfiguredAllowedPaths(t *testing.T) {
	impl := NewImplementer(nil, nil, nil, nil, nil).WithAgentic(AgenticConfig{AllowedPaths: []string{"README.md"}, AllowedPrefixes: []string{"internal/"}})
	plan := Plan{Source: &PlanSource{AllowedPaths: []string{"README.md", "internal/x.go", "docs/x.md"}}}
	for _, p := range []string{"README.md", "internal/x.go"} {
		if !impl.pathInOwnerScope(plan, p) {
			t.Fatalf("%s is in plan and manifest scope and must be accepted", p)
		}
	}
	if impl.pathInOwnerScope(plan, "docs/x.md") {
		t.Fatal("a path the plan names but the manifest does not must be refused")
	}
	if !impl.subTaskInOwnerScope(plan, PlanSubTask{AllowedPaths: []string{"README.md"}}) {
		t.Fatal("a sub_task limited to a path in plan and manifest scope is inside owner scope")
	}
}

// TestLoadInputAcceptsStoredSubTasksPlan pins that the shared loader does
// not refuse sub_tasks: code review and publication reach it through
// loadInput, and a pre-F49 fan-out whose work is already done must still be
// reviewed and published, subject to the unified scope at replay. F02
// removed the refusals that used to sit in reviewCase and Prepare; the
// loader itself never refused.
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

// TestFanOutRefusesSubTaskOutsideOwnerScope covers the non-greenfield case:
// a child must not write under a model-written prefix outside the unified
// owner scope (plan ∩ manifest), or the fresh run would pass while
// replay/resumeStaged later reject the same record as exceeding owner
// scope. The refusal is a plain scope error, not the removed F49 refusal.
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

	// F02: the plan contract names the first sub-task's file, so the
	// unified scope admits sub_task 0 and refuses only sub_task 1.
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "internal/alpha/x.go")
	_, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err == nil || !strings.Contains(err.Error(), "sub_task 1 scope exceeds owner scope") {
		t.Fatalf("expected a plain scope refusal for sub_task 1, got: %v", err)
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
	// F02: the owner scope is the plan contract intersected with the
	// manifest scope, so the plan names internal/alpha/x.go (inside the
	// manifest's internal/ prefix) and README.md (plan-only).
	plan := Plan{Source: &PlanSource{AllowedPaths: []string{"internal/alpha/x.go", "README.md"}}}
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
		{"path in plan and manifest", nonGreen, PlanSubTask{AllowedPaths: []string{"internal/alpha/x.go"}}, true},
		{"path in plan only", nonGreen, PlanSubTask{AllowedPaths: []string{"README.md"}}, false},
		{"path outside owner scope", nonGreen, PlanSubTask{AllowedPaths: []string{"pkg/a.go"}}, false},
		{"greenfield plan path", green, PlanSubTask{AllowedPaths: []string{"README.md"}}, true},
		{"greenfield prefix outside plan", green, PlanSubTask{AllowedPrefixes: []string{"pkg/alpha/"}}, false},
		// F02: with no manifest the plan contract alone bounds the scope,
		// so a prefix inside the plan passes and one outside it fails.
		{"nil agentic with plan prefix", noAgentic, PlanSubTask{AllowedPrefixes: []string{"internal/alpha/"}}, true},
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

// TestChildScope (F02 review round): ChildScope is the exact sandbox scope
// of a fan-out child — the sub-task's declared scope intersected with the
// unified owner scope, in owner order. A sub-task without its own scope
// inherits the whole owner scope; a sub-task outside it gets an empty scope
// (fail closed downstream), never the plan scope.
func TestChildScope(t *testing.T) {
	owner := PathScope{Paths: []string{"internal/alpha/x.go", "internal/beta/y.go", "README.md"}}
	cases := []struct {
		name string
		st   PlanSubTask
		want []string
	}{
		{"scopeless sub-task inherits whole owner scope", PlanSubTask{}, []string{"internal/alpha/x.go", "internal/beta/y.go", "README.md"}},
		{"path subset", PlanSubTask{AllowedPaths: []string{"internal/beta/y.go"}}, []string{"internal/beta/y.go"}},
		{"paths keep owner order", PlanSubTask{AllowedPaths: []string{"README.md", "internal/alpha/x.go"}}, []string{"internal/alpha/x.go", "README.md"}},
		{"path in plan but outside owner scope is dropped", PlanSubTask{AllowedPaths: []string{"internal/alpha/x.go", "pkg/a.go"}}, []string{"internal/alpha/x.go"}},
		{"prefix intersection", PlanSubTask{AllowedPrefixes: []string{"internal/alpha/"}}, []string{"internal/alpha/x.go"}},
		{"prefix covering several owner paths", PlanSubTask{AllowedPrefixes: []string{"internal/"}}, []string{"internal/alpha/x.go", "internal/beta/y.go"}},
		{"prefix equal to an owner path", PlanSubTask{AllowedPrefixes: []string{"README.md"}}, []string{"README.md"}},
		{"paths and prefixes combine", PlanSubTask{AllowedPaths: []string{"README.md"}, AllowedPrefixes: []string{"internal/beta/"}}, []string{"internal/beta/y.go", "README.md"}},
		{"paths outside scope give empty scope", PlanSubTask{AllowedPaths: []string{"pkg/a.go"}}, nil},
		{"prefix covering nothing gives empty scope", PlanSubTask{AllowedPrefixes: []string{"pkg/"}}, nil},
		{"prefix sharing only a name start gives empty scope", PlanSubTask{AllowedPrefixes: []string{"internalx/"}}, nil},
	}
	for _, tc := range cases {
		got := owner.ChildScope(tc.st)
		if len(got.Paths) != len(tc.want) {
			t.Errorf("%s: ChildScope = %v, want %v", tc.name, got.Paths, tc.want)
			continue
		}
		for n, p := range tc.want {
			if got.Paths[n] != p {
				t.Errorf("%s: ChildScope = %v, want %v", tc.name, got.Paths, tc.want)
				break
			}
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

// TestPrepareRefusesStagedSubTasksRecordOutsideOwnerScope is the thread 10
// scenario with a staged record: the pre-F49 fan-out emitted its record
// and crashed before CompleteAttempt, so the task is still Executing with a
// CurrentAttemptID. F02 removed the legacy scope that used to resume such
// a record on its sub-task prefix alone: the staged record's paths sit
// outside the unified owner scope, so resumeStaged refuses it instead of
// resuming it, and the case is not held.
func TestPrepareRefusesStagedSubTasksRecordOutsideOwnerScope(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := s.ownerPrefixesImplementer(t)
	attempt := s.startParentAttempt(t)
	ws, candidate := stagedWorkspace(t, s.sourceRepo, s.cfg.Source.Commit)
	s.storePreF49ImplementationRecord(t, attempt, ws, candidate)
	if _, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir()); err == nil || !strings.Contains(err.Error(), "record exceeds owner scope") {
		t.Fatalf("resumeStaged of a record outside the unified scope must fail, got err=%v", err)
	}
	if c, err := s.f.cases.Get(s.f.ctx, s.c.ID); err != nil || c.State == workflowcase.Blocked {
		t.Fatalf("refused case must not be held: state=%s err=%v", c.State, err)
	}
}

// TestPrepareFailsInflightSubTasksAttemptAfterLeaseExpiry is the thread 10
// scenario with no staged record. While the attempt's lease is live it may
// belong to a run that is still going (another process or a manual
// summa42-box implement), so Prepare must return Busy and leave the attempt
// alone. Once the lease has expired and RecoverExpiredLeases has made the
// task Eligible, the next Prepare runs it through the unified owner scope:
// the sub-task prefix sits outside the plan contract, so it fails with a
// scope error instead of being held.
func TestPrepareFailsInflightSubTasksAttemptAfterLeaseExpiry(t *testing.T) {
	subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
	s := readyFanOutStage(t, subTasks, `true`)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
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
	if _, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir()); err == nil || !strings.Contains(err.Error(), "scope exceeds owner scope") {
		t.Fatalf("after lease recovery the out-of-scope sub_tasks case must fail with a scope error, got err=%v", err)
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
	if held.State == workflowcase.Blocked {
		t.Fatalf("recovered out-of-scope case must not be BLOCKED, got %s", held.State)
	}
}

// TestReplayUsesSameScopeAsCollection (F02): replay of a stored
// implementation record uses the same unified owner scope (plan ∩ manifest)
// as collection. A record whose paths sit inside the scope replays; a
// pre-F49 record whose paths were covered only by a sub-task prefix —
// outside the plan contract — is refused instead of replayed.
func TestReplayUsesSameScopeAsCollection(t *testing.T) {
	t.Run("in scope replays", func(t *testing.T) {
		subTasks := []PlanSubTask{{Objective: "Write README", DoneWhen: "done", AllowedPaths: []string{"README.md"}}}
		s := readyFanOutStage(t, subTasks, `true`)
		impl := newFanoutImplementer(t, s.f)
		attempt := s.startParentAttempt(t)
		recordID := s.storePreF49ImplementationRecord(t, attempt, "", repoworkspace.Candidate{
			BaseSHA: s.cfg.Source.Commit, CandidateSHA: s.cfg.Source.Commit, TreeSHA: s.cfg.Source.Commit,
			DiffHash: strings.Repeat("b", 64), ChangedPaths: []string{"README.md"},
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
			t.Fatalf("Prepare must replay a finished record inside the owner scope: %v", err)
		}
		if !res.Reused || res.Record == nil || len(res.Record.ChangedPaths) != 1 || res.Record.ChangedPaths[0] != "README.md" {
			t.Fatalf("Prepare must reuse the stored record, got %+v", res)
		}
	})

	t.Run("out of scope refused", func(t *testing.T) {
		subTasks := []PlanSubTask{{Objective: "Write internal/alpha", DoneWhen: "done", AllowedPrefixes: []string{"internal/"}}}
		s := readyFanOutStage(t, subTasks, `true`)
		impl := newFanoutImplementer(t, s.f)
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
		if _, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir()); err == nil || !strings.Contains(err.Error(), "record exceeds owner scope") {
			t.Fatalf("replay of a record outside the unified scope must fail, got err=%v", err)
		}
	})
}

// testCredentialedProviderRoutes mirrors testProviderRoutes in the external
// test package (F11: no provider route without a credential).
func testCredentialedProviderRoutes() []teb.ProxyRoute {
	upstream, _ := url.Parse("https://api.anthropic.com")
	return []teb.ProxyRoute{{
		Prefix:        "/provider/anthropic",
		Provider:      "anthropic",
		Upstream:      upstream,
		TokenProvider: fanoutStaticToken("test-token"),
		AllowedPaths:  map[string][]string{"/v1/messages": {http.MethodPost}},
	}}
}

type fanoutStaticToken string

func (s fanoutStaticToken) Token(context.Context) (string, error) { return string(s), nil }

// F25 tests.

func fanoutChildIDs(t *testing.T, s *fanoutStage) []domain.ID {
	t.Helper()
	rows, err := s.f.store.DB().QueryContext(s.f.ctx, `SELECT task_id FROM tasks WHERE parent_task_id = ? ORDER BY rowid`, s.parentTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []domain.ID
	for rows.Next() {
		var id domain.ID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func fanoutCommitStep() string {
	return `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      if [ "$child_obj" = "0" ]; then
        mkdir -p "$ws_src/pkg/alpha"
        printf 'package alpha\n' > "$ws_src/pkg/alpha/a.go"
        git -C "$ws_src" add pkg/alpha/a.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 0 alpha"
      else
        mkdir -p "$ws_src/pkg/beta"
        printf 'package beta\n' > "$ws_src/pkg/beta/b.go"
        git -C "$ws_src" add pkg/beta/b.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 1 beta"
      fi
`
}

func fanoutTwoSubTasks() []PlanSubTask {
	return []PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
	}
}

func fanoutInput(s *fanoutStage, subTasks []PlanSubTask) ImplementationInput {
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "pkg/alpha/a.go", "pkg/beta/b.go")
	return in
}

// TestParentLeaseLossCancelsChildren (F25): revoking the parent lease
// through the execution service (not a context cancel) must cancel the
// children and fail the fan-out promptly.
func TestParentLeaseLossCancelsChildren(t *testing.T) {
	subTasks := fanoutTwoSubTasks()
	s := readyFanOutStage(t, subTasks, "\n      sleep 10\n")
	parentAttempt := s.startParentAttempt(t)
	reg := teb.NewWatcherRegistry()
	impl := s.implementer(t, reg, 40*time.Millisecond)
	runCtx, cancel := context.WithCancel(s.f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := impl.runFanOutAttempt(runCtx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
			4*time.Second, fanoutInput(s, subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
		done <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	for len(reg.ActiveAttempts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if got := len(reg.ActiveAttempts()); got != 2 {
		cancel()
		<-done
		t.Fatalf("expected 2 active child attempts before lease loss, got %d", got)
	}
	revokeAt := time.Now()
	if err := s.f.execSvc.RevokeLease(s.f.ctx, parentAttempt.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "parent lease") {
			t.Fatalf("expected parent lease failure, got %v", err)
		}
		if elapsed := time.Since(revokeAt); elapsed >= 5*time.Second {
			t.Fatalf("children took %s to cancel after parent lease loss (>= 5s)", elapsed)
		}
	case <-time.After(6 * time.Second):
		cancel() // cleanup only; the assertion is the timeout above
		<-done
		t.Fatal("fan-out did not fail within 6s of parent lease revocation: children kept running")
	}
	if _, statErr := os.Stat(filepath.Join(s.stateDir, "export.done")); !os.IsNotExist(statErr) {
		t.Fatal("expected zero bundle export after parent lease loss")
	}
	for _, cid := range fanoutChildIDs(t, s) {
		ct, err := s.f.execSvc.Task(s.f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.State == domain.TaskSucceeded {
			t.Fatalf("child %s SUCCEEDED despite parent lease loss", cid)
		}
	}
}

// TestChildrenNotAcceptedBeforeParentValidation (F25): a child is
// completed-but-unaccepted until the parent's combined validation passes;
// acceptance then cites the child candidate and the parent record.
func TestChildrenNotAcceptedBeforeParentValidation(t *testing.T) {
	subTasks := fanoutTwoSubTasks()
	// Combined validation fails: children must stay unaccepted.
	s := readyFanOutStage(t, subTasks, fanoutCommitStep(), []string{"false"})
	parentAttempt := s.startParentAttempt(t)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, fanoutInput(s, subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err != nil || res.Record == nil || res.Record.AllPassed {
		t.Fatalf("expected combined validation AllPassed=false, got err=%v record=%+v", err, res.Record)
	}
	ids := fanoutChildIDs(t, s)
	if len(ids) != 2 {
		t.Fatalf("expected 2 child tasks, got %v", ids)
	}
	for _, cid := range ids {
		ct, err := s.f.execSvc.Task(s.f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.State != domain.TaskAwaitingVerification {
			t.Fatalf("child %s state = %s, want AWAITING_VERIFICATION (not accepted before parent validation)", cid, ct.State)
		}
		var n int
		if err := s.f.store.DB().QueryRowContext(s.f.ctx,
			`SELECT count(*) FROM acceptance_records WHERE task_id = ?`, cid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("child %s has %d acceptance records before parent validation", cid, n)
		}
	}

	// Combined validation passes: children accepted with parent evidence.
	s2 := readyFanOutStage(t, subTasks, fanoutCommitStep())
	parentAttempt2 := s2.startParentAttempt(t)
	impl2 := s2.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	res, err = impl2.runFanOutAttempt(s2.f.ctx, s2.f.ctx, teb.NewDockerProvider(s2.mockDocker), s2.c, s2.parentTask, parentAttempt2,
		10*time.Minute, fanoutInput(s2, subTasks), s2.sourceRepo, t.TempDir(), s2.expected(), s2.cfg.Source, s2.sourceState, s2.fail(parentAttempt2))
	if err != nil {
		t.Fatalf("fanout run failed: %v", err)
	}
	for _, cid := range res.ChildTaskIDs {
		ct, err := s2.f.execSvc.Task(s2.f.ctx, cid)
		if err != nil {
			t.Fatal(err)
		}
		if ct.State != domain.TaskSucceeded {
			t.Fatalf("child %s state = %s, want SUCCEEDED after parent validation", cid, ct.State)
		}
		rec, found, err := s2.f.verifSvc.FindAcceptance(s2.f.ctx, cid)
		if err != nil || !found {
			t.Fatalf("child %s acceptance: found=%v err=%v", cid, found, err)
		}
		seen := map[domain.ID]bool{}
		for _, id := range rec.EvidenceIDs {
			seen[id] = true
		}
		if !seen[res.EvidenceID] {
			t.Fatalf("child %s acceptance evidence %v does not cite parent record %s", cid, rec.EvidenceIDs, res.EvidenceID)
		}
		if len(rec.EvidenceIDs) < 2 {
			t.Fatalf("child %s acceptance evidence %v must also cite the child candidate", cid, rec.EvidenceIDs)
		}
	}
}

// TestChildCheckpointsEnabled (F25): child sandboxes run with periodic
// checkpoints, so a child that commits and keeps running leaves a
// checkpoint record keyed to the child task.
func TestChildCheckpointsEnabled(t *testing.T) {
	subTasks := fanoutTwoSubTasks()
	s := readyFanOutStage(t, subTasks, fanoutCommitStep()+"\n      sleep 2\n")
	parentAttempt := s.startParentAttempt(t)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 40*time.Millisecond)
	impl.agentic.CheckpointInterval = 40 * time.Millisecond
	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, fanoutInput(s, subTasks), s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err != nil {
		t.Fatalf("fanout run failed: %v", err)
	}
	for _, cid := range res.ChildTaskIDs {
		found := false
		_, _, _, err := s.f.evidenceStore.FindByKind(s.f.ctx, KindAgenticCheckpoint, 128,
			func(_ evidence.EvidenceObject, raw []byte) bool {
				var rec AgenticCheckpointRecord
				if json.Unmarshal(raw, &rec) != nil {
					return false
				}
				if rec.TaskID == cid {
					found = true
				}
				return false
			})
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatalf("no checkpoint record for child task %s: child checkpoints are disabled", cid)
		}
	}
}

// TestChildPlanReachesHarness (F54): a fan-out child must receive the
// accepted plan the same way the parent does (F10) — read-only mount at
// /task/plan.md containing the plan text, harness prompt, and
// SUMMA42_PLAN_PATH env. The fake docker fails the child container
// unless all three are present.
func TestChildPlanReachesHarness(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
	}
	stepBody := `
      plan_mount=$(grep -o -e '--mount=type=bind,src=[^ ]*,dst=/task/plan.md,readonly' "$argsfile" || true)
      if [ -z "$plan_mount" ]; then echo "F54: no read-only /task/plan.md mount in child docker create args" >&2; exit 9; fi
      plan_src=$(printf '%s\n' "$plan_mount" | sed 's/.*src=//;s/,dst=.*//')
      plan_mode=$(stat -c %a "$plan_src")
      if [ "$plan_mode" != "444" ]; then echo "F54: plan file mode $plan_mode, want 444" >&2; exit 9; fi
      if ! grep -q 'Split plan into parallel child tasks' "$plan_src"; then echo "F54: accepted plan text not found in mounted /task/plan.md" >&2; exit 9; fi
      if ! grep -q 'Implement the plan in /task/plan.md' "$argsfile"; then echo "F54: harness task argument missing prompt for /task/plan.md" >&2; exit 9; fi
      if ! grep -q 'SUMMA42_PLAN_PATH=/task/plan.md' "$argsfile"; then echo "F54: SUMMA42_PLAN_PATH env missing" >&2; exit 9; fi
      mkdir -p "$ws_src/pkg/alpha"
      printf 'package alpha\nfunc A() int { return 1 }\n' > "$ws_src/pkg/alpha/a.go"
      git -C "$ws_src" add pkg/alpha/a.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child alpha"
`
	s := readyFanOutStage(t, subTasks, stepBody, []string{"test", "-f", "pkg/alpha/a.go"})
	parentAttempt := s.startParentAttempt(t)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "pkg/alpha/a.go")
	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err != nil {
		t.Fatalf("fanout run failed, plan did not reach child harness: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected passing fanout record, got %+v", res.Record)
	}
}

// TestChildRepairReceivesPriorReviews (F63): on a repair, a fan-out child
// receives the same document as the single-sandbox path: the accepted plan
// with the reviewer's reasons beside it, in the read-only plan mount. The
// fake docker fails the child unless both reasons are in the mounted file.
func TestChildRepairReceivesPriorReviews(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write pkg/alpha", DoneWhen: "pkg/alpha/a.go exists", AllowedPrefixes: []string{"pkg/alpha/"}},
	}
	stepBody := `
      plan_mount=$(grep -o -e '--mount=type=bind,src=[^ ]*,dst=/task/plan.md,readonly' "$argsfile" || true)
      if [ -z "$plan_mount" ]; then echo "F63: no read-only /task/plan.md mount in child docker create args" >&2; exit 9; fi
      plan_src=$(printf '%s\n' "$plan_mount" | sed 's/.*src=//;s/,dst=.*//')
      if ! grep -q 'Split plan into parallel child tasks' "$plan_src"; then echo "F63: accepted plan not in mounted document" >&2; exit 9; fi
      if ! grep -q 'prior_reviews' "$plan_src"; then echo "F63: prior_reviews missing from mounted document" >&2; exit 9; fi
      if ! grep -q 'child repair reason one in full' "$plan_src"; then echo "F63: first reason missing from mounted document" >&2; exit 9; fi
      if ! grep -q 'child repair reason two in full' "$plan_src"; then echo "F63: second reason missing from mounted document" >&2; exit 9; fi
      mkdir -p "$ws_src/pkg/alpha"
      printf 'package alpha\nfunc A() int { return 1 }\n' > "$ws_src/pkg/alpha/a.go"
      git -C "$ws_src" add pkg/alpha/a.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child alpha repair"
`
	s := readyFanOutStage(t, subTasks, stepBody, []string{"test", "-f", "pkg/alpha/a.go"})
	parentAttempt := s.startParentAttempt(t)
	impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond)
	in := s.input(subTasks)
	in.Plan.Source.AllowedPaths = append(in.Plan.Source.AllowedPaths, "pkg/alpha/a.go")
	in.PriorReviews = []PriorReview{
		{Stage: RepairOfCodeReview, Reason: "child repair reason one in full"},
		{Stage: RepairOfCodeReview, Reason: "child repair reason two in full"},
	}
	res, err := impl.runFanOutAttempt(s.f.ctx, s.f.ctx, teb.NewDockerProvider(s.mockDocker), s.c, s.parentTask, parentAttempt,
		10*time.Minute, in, s.sourceRepo, t.TempDir(), s.expected(), s.cfg.Source, s.sourceState, s.fail(parentAttempt))
	if err != nil {
		t.Fatalf("fanout repair run failed, reasons did not reach child harness: %v", err)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected passing fanout record, got %+v", res.Record)
	}
}

// --- F24b: held fan-out children accepted on resume ---

type fanoutDepSigner struct {
	id  domain.ID
	key ed25519.PrivateKey
}

func (s fanoutDepSigner) PrincipalID() domain.ID { return s.id }
func (s fanoutDepSigner) Sign(message []byte) ([]byte, error) {
	return ed25519.Sign(s.key, message), nil
}

// TestHeldFanOutChildrenAcceptedOnResume (F24b, F25 follow-up): a fan-out
// whose merged candidate adds a dependency is held with its children
// completed-but-unaccepted. After the Owner approves, a resume with passing
// validation accepts each child citing [child evidence, resumed record];
// with failing validation they stay unaccepted.
func TestHeldFanOutChildrenAcceptedOnResume(t *testing.T) {
	subTasks := []PlanSubTask{
		{Objective: "Write pkg/alpha and go.mod", DoneWhen: "pkg/alpha/a.go exists", AllowedPaths: []string{"go.mod"}, AllowedPrefixes: []string{"pkg/alpha/"}},
		{Objective: "Write pkg/beta", DoneWhen: "pkg/beta/b.go exists", AllowedPrefixes: []string{"pkg/beta/"}},
	}
	step := `
      child_obj=""
      for a in $(cat "$argsfile"); do
        case "$a" in SUMMA42_SUBTASK_INDEX=*) child_obj="${a#SUMMA42_SUBTASK_INDEX=}" ;; esac
      done
      if [ "$child_obj" = "0" ]; then
        mkdir -p "$ws_src/pkg/alpha"
        printf 'package alpha\n' > "$ws_src/pkg/alpha/a.go"
        printf 'module example.com/demo\n\ngo 1.24\n\nrequire github.com/google/uuid v1.6.0\n' > "$ws_src/go.mod"
        git -C "$ws_src" add pkg/alpha/a.go go.mod
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 0 alpha and uuid"
      else
        mkdir -p "$ws_src/pkg/beta"
        printf 'package beta\n' > "$ws_src/pkg/beta/b.go"
        git -C "$ws_src" add pkg/beta/b.go
        git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "child 1 beta"
      fi
`
	planPaths := []string{"README.md", "go.mod", "pkg/alpha/a.go", "pkg/beta/b.go"}

	run := func(t *testing.T, validation []string) (*fanoutStage, ImplementationResult) {
		t.Helper()
		s := readyFanOutStageWithPlanPaths(t, subTasks, step, planPaths, validation)
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := domain.FormatTime(s.f.clock.Now())
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO principals(principal_id, principal_kind, public_key, custody_profile, created_at) VALUES ('owner', 'HUMAN', ?, 'LOCAL', ?)`, []any{[]byte(public), now}},
			{`INSERT INTO constitutions(version, content, content_hash, signature, signer_principal_id, active, created_at) VALUES (1, X'00', 'hash-1', X'00', 'owner', 1, ?)`, []any{now}},
			{`INSERT INTO collective_metadata(singleton, collective_id, owner_principal_id, cube_principal_id, constitutional_root_principal_id, active_constitution_version, created_at)
			  VALUES (1, 'collective-1', 'owner', 'owner', 'owner', 1, ?)`, []any{now}},
		} {
			if _, err := s.f.store.DB().ExecContext(s.f.ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		attn := attention.NewService(s.f.store, s.f.clock, domain.ID("owner"))
		impl := s.implementer(t, teb.NewWatcherRegistry(), 50*time.Millisecond).WithAttention(attn)

		res, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
		if err != nil || !res.Held || len(res.DependencyPackets) != 1 {
			t.Fatalf("fan-out hold: res=%+v err=%v", res, err)
		}
		ids := fanoutChildIDs(t, s)
		if len(ids) != 2 {
			t.Fatalf("child tasks = %v, want 2", ids)
		}
		for _, cid := range ids {
			ct, err := s.f.execSvc.Task(s.f.ctx, cid)
			if err != nil || ct.State != domain.TaskAwaitingVerification {
				t.Fatalf("held child %s state = %v (err=%v), want AWAITING_VERIFICATION", cid, ct.State, err)
			}
		}
		summary, err := attn.GetOwnerSummary(s.f.ctx)
		if err != nil || len(summary.PendingSovereignItems) != 1 {
			t.Fatalf("pending packets = %d (err=%v)", len(summary.PendingSovereignItems), err)
		}
		signed, err := attention.NewDependencyDecision(
			fanoutDepSigner{id: "owner", key: private}, domain.ID("collective-1"),
			summary.PendingSovereignItems[0], attention.StatusApproved, "ok", s.f.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := attn.RecordDependencyDecision(s.f.ctx, s.f.evidenceStore, signed); err != nil {
			t.Fatal(err)
		}
		containers := s.containerCount(t)
		resumed, err := impl.Prepare(s.f.ctx, s.c.ID, s.sourceRepo, t.TempDir())
		if err != nil {
			t.Fatalf("resume Prepare: %v", err)
		}
		if got := s.containerCount(t); got != containers {
			t.Fatalf("sandbox containers %d -> %d on resume", containers, got)
		}
		return s, resumed
	}

	t.Run("passing validation accepts children", func(t *testing.T) {
		s, resumed := run(t, []string{"true"})
		if resumed.Record == nil || !resumed.Record.AllPassed {
			t.Fatalf("resumed record = %+v, want AllPassed", resumed.Record)
		}
		// The hold record pairs each child task with its own candidate
		// evidence; acceptance cites exactly that child's evidence and the
		// resumed record. The verification service normalizes evidence IDs
		// into sorted order on write, so the stored order is the sorted
		// pair (F24b review minor).
		var hold DependencyGateRecord
		_, _, holdFound, err := s.f.evidenceStore.FindByKind(s.f.ctx, KindDependencyGate, 10,
			func(_ evidence.EvidenceObject, raw []byte) bool {
				var rec DependencyGateRecord
				if json.Unmarshal(raw, &rec) != nil || rec.BundleEvidenceID == "" {
					return false
				}
				hold = rec
				return true
			})
		if err != nil || !holdFound || len(hold.ChildTaskIDs) != len(hold.ChildEvidenceIDs) {
			t.Fatalf("hold record found=%v err=%v children=%v evidence=%v", holdFound, err, hold.ChildTaskIDs, hold.ChildEvidenceIDs)
		}
		childEvidence := make(map[domain.ID]domain.ID, len(hold.ChildTaskIDs))
		for i, cid := range hold.ChildTaskIDs {
			childEvidence[cid] = hold.ChildEvidenceIDs[i]
		}
		for _, cid := range fanoutChildIDs(t, s) {
			ct, err := s.f.execSvc.Task(s.f.ctx, cid)
			if err != nil || ct.State != domain.TaskSucceeded {
				t.Fatalf("child %s state = %v (err=%v), want SUCCEEDED after resume", cid, ct.State, err)
			}
			rec, found, err := s.f.verifSvc.FindAcceptance(s.f.ctx, cid)
			if err != nil || !found {
				t.Fatalf("child %s acceptance: found=%v err=%v", cid, found, err)
			}
			want := []domain.ID{childEvidence[cid], resumed.EvidenceID}
			sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
			if len(rec.EvidenceIDs) != 2 || rec.EvidenceIDs[0] != want[0] || rec.EvidenceIDs[1] != want[1] {
				t.Fatalf("child %s acceptance evidence = %v, want %v in order", cid, rec.EvidenceIDs, want)
			}
		}
	})
	t.Run("failing validation leaves children unaccepted", func(t *testing.T) {
		s, resumed := run(t, []string{"false"})
		if resumed.Record == nil || resumed.Record.AllPassed {
			t.Fatalf("resumed record = %+v, want AllPassed=false", resumed.Record)
		}
		for _, cid := range fanoutChildIDs(t, s) {
			ct, err := s.f.execSvc.Task(s.f.ctx, cid)
			if err != nil || ct.State != domain.TaskAwaitingVerification {
				t.Fatalf("child %s state = %v (err=%v), want AWAITING_VERIFICATION", cid, ct.State, err)
			}
			if _, found, err := s.f.verifSvc.FindAcceptance(s.f.ctx, cid); err != nil || found {
				t.Fatalf("child %s acceptance found=%v err=%v, want none", cid, found, err)
			}
		}
	})
}
