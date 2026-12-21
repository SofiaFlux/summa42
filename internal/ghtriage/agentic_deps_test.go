package ghtriage_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/purpose"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readyDependencyImplementation(t *testing.T, gomodBody string, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID, *attention.Service) {
	t.Helper()
	f, plannerModel := readyPlannerFixture(t)
	// Production wires the board (runtime/box.go); without it a hold cannot
	// move the card to HELD and the F24b assertions would test nothing.
	boardSvc := board.NewService(f.store, f.clock, purpose.New(f.store, f.clock), f.evidenceStore)
	f.cases.WithBoard(boardSvc)
	// Intake creates the card in production; the fixture case has none yet.
	fixtureCase := f.casesByRev[fixtureRevision]
	if _, _, err := boardSvc.SyncItem(f.ctx, board.Item{
		MissionID: f.missionID, Source: fixtureCase.Source, SourceID: fixtureCase.ObjectID,
		RevisionID: fixtureCase.RevisionID, Title: "dependency fixture",
	}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git: %s %v", raw, err)
		}
		return strings.TrimSpace(string(raw))
	}
	run("init", "-q")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "code.go"), []byte("package test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomodBody), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "code.go", "go.mod")
	run("commit", "-qm", "base")

	cfg := ghtriage.GroundingConfig{
		Source: repoworkspace.Config{
			LocalPath:  dir,
			Repository: "o/r",
			Commit:     run("rev-parse", "HEAD"),
			Paths:      []string{"code.go", "go.mod"},
		},
		AllowedPaths:       []string{"code.go", "go.mod"},
		ValidationCommands: [][]string{{"test", "-f", "code.go"}},
	}
	if len(commands) > 0 {
		cfg.ValidationCommands = commands
	}

	c := f.casesByRev[fixtureRevision]
	_, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`, `{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, plannerModel)
	if err := planner.SetGrounding(cfg); err != nil {
		t.Fatal(err)
	}
	out, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || out.Planned != 1 {
		t.Fatalf("plan %+v %v", out, err)
	}
	review := &planReviewModel{output: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "scope fits"}}
	reviewed, err := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, review).Tick(f.ctx, f.missionID)
	if err != nil || reviewed.Reviewed != 1 || len(reviewed.Failures) != 0 {
		t.Fatalf("review %+v %v", reviewed, err)
	}
	attn := attention.NewService(f.store, f.clock, domain.ID("owner"))
	return f, cfg, c.ID, attn
}

func TestNewDependencyHoldsCandidate(t *testing.T) {
	baseMod := "module example.com/demo\n\ngo 1.24\n\nrequire github.com/example/existing v1.2.3\n"
	f, cfg, caseID, attn := readyDependencyImplementation(t, baseMod)
	digest := strings.Repeat("d", 64)

	newMod := "module example.com/demo\n\ngo 1.24\n\nrequire (\n\tgithub.com/example/existing v1.2.3\n\tgithub.com/pkg/errors v0.9.1\n\tgithub.com/google/uuid v1.6.0\n)\n"
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + newMod + `GOMOD
      cat <<'GOCODE' > "$ws_src/code.go"
package test
import (
	"github.com/google/uuid"
	"github.com/pkg/errors"
)
var _ = errors.New
var _ = uuid.New
GOCODE
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "add errors and uuid deps"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"license":"MIT","licenses":["MIT"],"advisories":[]}`
		if strings.Contains(req.URL.String(), "pkg%2Ferrors") || strings.Contains(req.URL.String(), "pkg/errors") {
			body = `{"licenses":["BSD-2-Clause"],"advisories":[{"id":"GO-2022-0001","summary":"example advisory"}]}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	impl := newImplementer(t, f, &implementationModel{}).
		WithAttention(attn).
		WithAgentic(ghtriage.AgenticConfig{
			ProviderRoutes: testProviderRoutes(),
			Mode:           "required",
			DockerBinary:   mockDocker,
			Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
			Entrypoint:     "/usr/local/bin/s42-entrypoint",
			CostControl:    "PREPAID_QUOTA",
			Model:          "claude-sonnet-4-5",
			AllowedPaths:   cfg.AllowedPaths,
			Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			UsageSink:      &nopUsageSink{},
			WatchInterval:  50 * time.Millisecond,
			Fetch: &teb.MediatedFetchConfig{
				DataClass:        "public",
				Allowlist:        []string{"api.deps.dev"},
				Transport:        tr,
				EvidenceRecorder: &nopUsageSink{},
			},
			ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
				return []string{"-p", "--model", model}, nil
			},
		})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare with new dependency failed: %v", err)
	}
	if !res.Held || res.Record != nil || !strings.HasPrefix(res.HeldReason, "implementation-held:new-dependency") {
		t.Fatalf("expected Held=true and Record=nil, got %+v", res)
	}
	if len(res.DependencyPackets) != 2 {
		t.Fatalf("expected 1 Owner packet per new dependency (2), got %d: %v", len(res.DependencyPackets), res.DependencyPackets)
	}

	// F24b: the case stays ACTIVE with its board card HELD while the
	// Owner decides; it is not BLOCKED.
	updatedCase, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updatedCase.State != workflowcase.Active {
		t.Fatalf("expected case state ACTIVE, got %v (err=%v)", updatedCase.State, err)
	}
	card, err := f.cases.Board().GetCardBySource(f.ctx, updatedCase.MissionID, updatedCase.Source, updatedCase.ObjectID)
	if err != nil || card.Column != board.ColumnHeld {
		t.Fatalf("expected board card HELD, got %v (err=%v)", card.Column, err)
	}

	// Inspect persisted Owner packets for name, version, licence, vulnerabilities, and UsedFor.
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) != 2 {
		t.Fatalf("expected 2 pending Owner packets, got %d (err=%v)", len(summary.PendingSovereignItems), err)
	}
	pkts := summary.PendingSovereignItems
	byName := map[string]map[string]any{}
	for _, p := range pkts {
		name, _ := p.ProposedAction.Parameters["name"].(string)
		byName[name] = p.ProposedAction.Parameters
	}
	errPkt := byName["github.com/pkg/errors"]
	if errPkt["version"] != "v0.9.1" || errPkt["licence"] != "BSD-2-Clause" || !strings.Contains(errPkt["used_for"].(string), "code.go") || !strings.Contains(errPkt["known_vulnerabilities"].(string), "GO-2022-0001") {
		t.Fatalf("unexpected pkg/errors Owner packet parameters: %#v", errPkt)
	}
	uuidPkt := byName["github.com/google/uuid"]
	if uuidPkt["version"] != "v1.6.0" || uuidPkt["licence"] != "MIT" || !strings.Contains(uuidPkt["used_for"].(string), "code.go") {
		t.Fatalf("unexpected google/uuid Owner packet parameters: %#v", uuidPkt)
	}
}

func TestPatchUpdateDoesNotHold(t *testing.T) {
	baseMod := "module example.com/demo\n\ngo 1.24\n\nrequire github.com/example/existing v1.2.3\n"
	f, cfg, caseID, attn := readyDependencyImplementation(t, baseMod)
	digest := strings.Repeat("d", 64)

	patchedMod := "module example.com/demo\n\ngo 1.24\n\nrequire github.com/example/existing v1.2.9\n"
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + patchedMod + `GOMOD
      printf 'package test\nfunc Patched() {}\n' > "$ws_src/code.go"
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "patch bump existing dependency"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).
		WithAttention(attn).
		WithAgentic(ghtriage.AgenticConfig{
			ProviderRoutes: testProviderRoutes(),
			Mode:           "required",
			DockerBinary:   mockDocker,
			Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
			Entrypoint:     "/usr/local/bin/s42-entrypoint",
			CostControl:    "PREPAID_QUOTA",
			Model:          "claude-sonnet-4-5",
			AllowedPaths:   cfg.AllowedPaths,
			Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			UsageSink:      &nopUsageSink{},
			WatchInterval:  50 * time.Millisecond,
			ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
				return []string{"-p", "--model", model}, nil
			},
		})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare with same-major patch update failed: %v", err)
	}
	if res.Held {
		t.Fatalf("same-major patch update must NOT hold candidate: %+v", res)
	}
	if res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("expected certified ImplementationRecord, got %+v", res)
	}
	if len(res.DependencyPackets) != 0 {
		t.Fatalf("expected 0 Owner dependency packets, got %v", res.DependencyPackets)
	}
}

func TestUnknownLicenceIsReportedAsUnknown(t *testing.T) {
	baseMod := "module example.com/demo\n\ngo 1.24\n"
	f, cfg, caseID, attn := readyDependencyImplementation(t, baseMod)
	digest := strings.Repeat("d", 64)

	newMod := "module example.com/demo\n\ngo 1.24\n\nrequire github.com/obscure/lib v0.1.0\n"
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + newMod + `GOMOD
      printf 'package test\nimport _ "github.com/obscure/lib"\n' > "$ws_src/code.go"
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "add obscure lib"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	failingTransport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("upstream metadata unreachable")
	})

	impl := newImplementer(t, f, &implementationModel{}).
		WithAttention(attn).
		WithAgentic(ghtriage.AgenticConfig{
			ProviderRoutes: testProviderRoutes(),
			Mode:           "required",
			DockerBinary:   mockDocker,
			Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
			Entrypoint:     "/usr/local/bin/s42-entrypoint",
			CostControl:    "PREPAID_QUOTA",
			Model:          "claude-sonnet-4-5",
			AllowedPaths:   cfg.AllowedPaths,
			Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			UsageSink:      &nopUsageSink{},
			WatchInterval:  50 * time.Millisecond,
			Fetch: &teb.MediatedFetchConfig{
				DataClass:        "public",
				Allowlist:        []string{"api.deps.dev"},
				Transport:        failingTransport,
				EvidenceRecorder: &nopUsageSink{},
			},
			ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
				return []string{"-p", "--model", model}, nil
			},
		})

	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if !res.Held || len(res.DependencyPackets) != 1 {
		t.Fatalf("expected Held=true with 1 Owner packet, got %+v", res)
	}

	_, rawEv, err := f.evidenceStore.Get(f.ctx, res.EvidenceID)
	if err != nil {
		t.Fatal(err)
	}
	var gate ghtriage.DependencyGateRecord
	if err := json.Unmarshal(rawEv, &gate); err != nil {
		t.Fatal(err)
	}
	if len(gate.Dependencies) != 1 || gate.Dependencies[0].Licence != "unknown" || !strings.Contains(gate.Dependencies[0].LicenceNote, "could not be fetched") {
		t.Fatalf("expected Licence='unknown' and clear fetch note without guessing, got %+v", gate.Dependencies)
	}
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) != 1 {
		t.Fatalf("expected 1 pending Owner packet, got %d (err=%v)", len(summary.PendingSovereignItems), err)
	}
	pkts := summary.PendingSovereignItems
	if pkts[0].ProposedAction.Parameters["licence"] != "unknown" {
		t.Fatalf("expected Owner packet licence='unknown', got %#v", pkts[0].ProposedAction.Parameters)
	}
}

// --- F24a: Owner-signed dependency decisions ---

type depGateSigner struct {
	id  domain.ID
	key ed25519.PrivateKey
}

func (s depGateSigner) PrincipalID() domain.ID { return s.id }
func (s depGateSigner) Sign(message []byte) ([]byte, error) {
	return ed25519.Sign(s.key, message), nil
}

const depGateCollective = domain.ID("collective-1")

// seedDependencyGateOwner makes "owner" (the principal readyDependencyImplementation
// gives the attention service) the Collective's Owner with a real key.
func seedDependencyGateOwner(t *testing.T, f *driverFixture) depGateSigner {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := domain.FormatTime(f.clock.Now())
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO principals(principal_id, principal_kind, public_key, custody_profile, created_at) VALUES ('owner', 'HUMAN', ?, 'LOCAL', ?)`, []any{[]byte(public), now}},
		{`INSERT INTO constitutions(version, content, content_hash, signature, signer_principal_id, active, created_at) VALUES (1, X'00', 'hash-1', X'00', 'owner', 1, ?)`, []any{now}},
		{`INSERT INTO collective_metadata(singleton, collective_id, owner_principal_id, cube_principal_id, constitutional_root_principal_id, active_constitution_version, created_at)
		  VALUES (1, ?, 'owner', 'owner', 'owner', 1, ?)`, []any{depGateCollective, now}},
	} {
		if _, err := f.store.DB().ExecContext(f.ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return depGateSigner{id: "owner", key: private}
}

// recordDependencyDecision submits a packet carrying the F24a parameters and
// records the Owner's signed decision for it, as `summa42 dependency
// approve|reject` does. It returns the decision's evidence ID.
func recordDependencyDecision(t *testing.T, f *driverFixture, attn *attention.Service, signer depGateSigner, params map[string]any, decision attention.PacketStatus) domain.ID {
	t.Helper()
	pkt, err := attn.SubmitDecisionGroup(f.ctx, attention.SubmitGroupRequest{
		Title:                   "Approve new dependency",
		Category:                attention.CategoryExposureThreshold,
		Urgency:                 attention.UrgencyHigh,
		EstimatedAttentionUnits: 5,
		Summary:                 "dependency packet",
		EvidenceIDs:             []domain.ID{"evidence_hold1"},
		ProposedAction:          attention.ProposedAction{ActionType: "APPROVE_DEPENDENCY", Parameters: params},
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := attention.NewDependencyDecision(signer, depGateCollective, pkt, decision, "ok", f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	id, err := attn.RecordDependencyDecision(f.ctx, f.evidenceStore, signed)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func uuidApprovalParams(repository string, major int) map[string]any {
	return map[string]any{
		"repository":            repository,
		"ecosystem":             "go",
		"name":                  "github.com/google/uuid",
		"canonical_name":        "github.com/google/uuid",
		"version":               "v1.6.0",
		"previous_version":      "",
		"change_kind":           "added",
		"manifest_path":         "go.mod",
		"licence":               "MIT",
		"licence_note":          "",
		"known_vulnerabilities": "none reported",
		"used_for":              "declared in go.mod",
		"approval_scope":        "major",
		"approval_major":        major,
		"hold_evidence_id":      "evidence_hold1",
	}
}

// runDependencyCandidate runs one agentic Prepare whose sandbox rewrites
// go.mod to newMod and code.go to code, mirroring TestNewDependencyHoldsCandidate.
func runDependencyCandidate(t *testing.T, f *driverFixture, cfg ghtriage.GroundingConfig, caseID domain.ID, attn *attention.Service, newMod, code string) (ghtriage.ImplementationResult, error) {
	t.Helper()
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + newMod + `GOMOD
      cat <<'GOCODE' > "$ws_src/code.go"
` + code + `GOCODE
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "candidate"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := newImplementer(t, f, &implementationModel{}).
		WithAttention(attn).
		WithAgentic(ghtriage.AgenticConfig{
			ProviderRoutes: testProviderRoutes(),
			Mode:           "required",
			DockerBinary:   mockDocker,
			Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("d", 64),
			Entrypoint:     "/usr/local/bin/s42-entrypoint",
			CostControl:    "PREPAID_QUOTA",
			Model:          "claude-sonnet-4-5",
			AllowedPaths:   cfg.AllowedPaths,
			Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			UsageSink:      &nopUsageSink{},
			WatchInterval:  50 * time.Millisecond,
			ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
				return []string{"-p", "--model", model}, nil
			},
		})
	return impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
}

const depGateBaseMod = "module example.com/demo\n\ngo 1.24\n"
const depGateUUIDMod = "module example.com/demo\n\ngo 1.24\n\nrequire github.com/google/uuid v1.6.0\n"
const depGateUUIDCode = "package test\nimport \"github.com/google/uuid\"\nvar _ = uuid.New\n"

func TestApprovedDependencyTupleReleasesGate(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	decisionID := recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/r", 1), attention.StatusApproved)

	res, err := runDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode)
	if err != nil {
		t.Fatalf("Prepare with an approved dependency tuple: %v", err)
	}
	if res.Held || res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("approved tuple must release the gate, got %+v", res)
	}
	if len(res.DependencyPackets) != 0 {
		t.Fatalf("released candidate submitted packets: %v", res.DependencyPackets)
	}
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) != 0 {
		t.Fatalf("pending packets = %d (err=%v), want none", len(summary.PendingSovereignItems), err)
	}
	_, raw, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindDependencyGate, 10,
		func(_ evidence.EvidenceObject, _ []byte) bool { return true })
	if err != nil || !found {
		t.Fatalf("gate record found=%v err=%v", found, err)
	}
	var gate ghtriage.DependencyGateRecord
	if err := json.Unmarshal(raw, &gate); err != nil {
		t.Fatal(err)
	}
	if len(gate.ReleasedBy) != 1 || gate.ReleasedBy[0] != decisionID {
		t.Fatalf("gate record released_by = %v, want [%s]", gate.ReleasedBy, decisionID)
	}
}

func TestApprovalScopedToRepositoryAndMajor(t *testing.T) {
	t.Run("other repository", func(t *testing.T) {
		f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
		signer := seedDependencyGateOwner(t, f)
		recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/other", 1), attention.StatusApproved)

		res, err := runDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Held || len(res.DependencyPackets) != 1 {
			t.Fatalf("approval for o/other must not release o/r, got %+v", res)
		}
	})
	t.Run("other major", func(t *testing.T) {
		f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
		signer := seedDependencyGateOwner(t, f)
		recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/r", 1), attention.StatusApproved)

		uuidV2Mod := "module example.com/demo\n\ngo 1.24\n\nrequire github.com/google/uuid v2.0.0\n"
		res, err := runDependencyCandidate(t, f, cfg, caseID, attn, uuidV2Mod, depGateUUIDCode)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Held || len(res.DependencyPackets) != 1 {
			t.Fatalf("major 1 approval must not release a major 2 change, got %+v", res)
		}
	})
}

func TestCandidateScopeApprovalNeverReleasesAFreshRun(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	params := uuidApprovalParams("o/r", 0)
	params["name"] = "example.com/evil"
	params["canonical_name"] = "example.com/evil"
	params["version"] = "git+https://example.invalid/evil.git"
	params["approval_scope"] = "candidate"
	recordDependencyDecision(t, f, attn, signer, params, attention.StatusApproved)

	evilMod := "module example.com/demo\n\ngo 1.24\n\nrequire example.com/evil git+https://example.invalid/evil.git\n"
	res, err := runDependencyCandidate(t, f, cfg, caseID, attn, evilMod, "package test\n")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Held || len(res.DependencyPackets) != 1 {
		t.Fatalf("candidate-scope approval must not release a fresh run, got %+v", res)
	}
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) != 1 {
		t.Fatalf("pending packets = %d (err=%v), want 1", len(summary.PendingSovereignItems), err)
	}
	if scope := summary.PendingSovereignItems[0].ProposedAction.Parameters["approval_scope"]; scope != "candidate" {
		t.Fatalf("held packet approval_scope = %v, want candidate", scope)
	}
}

func TestForgedDependencyDecisionFailsClosed(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	seedDependencyGateOwner(t, f)
	forged := attention.DependencyDecision{
		EventID:        domain.NewID("depdecision"),
		PacketID:       "pkt_forged",
		Decision:       attention.StatusApproved,
		Repository:     "o/r",
		Ecosystem:      "go",
		CanonicalName:  "github.com/google/uuid",
		Scope:          "major",
		Major:          1,
		HoldEvidenceID: "evidence_hold1",
		Version:        "v1.6.0",
		ManifestPath:   "go.mod",
		ChangeKind:     "added",
		Licence:        "MIT",
		Reason:         "trust me",
		PrincipalID:    "owner",
		IssuedAt:       f.clock.Now(),
		Signature:      make([]byte, ed25519.SignatureSize),
	}
	raw, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind: attention.KindDependencyDecision, MediaType: "application/json",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := runDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode)
	if err == nil {
		t.Fatalf("forged decision released or held the candidate without an error: %+v", res)
	}
	if res.Record != nil {
		t.Fatalf("forged decision produced a recorded candidate: %+v", res.Record)
	}
	if _, _, found, ferr := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 10,
		func(_ evidence.EvidenceObject, _ []byte) bool { return true }); ferr != nil || found {
		t.Fatalf("implementation record after forged decision: found=%v err=%v", found, ferr)
	}
}

func TestNewestTupleDecisionWins(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/r", 1), attention.StatusApproved)
	f.clock.Advance(time.Minute)
	recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/r", 1), attention.StatusRejected)

	res, err := runDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Held || len(res.DependencyPackets) != 1 {
		t.Fatalf("a later reject must withdraw the approval, got %+v", res)
	}
}

func TestHoldPacketCarriesApprovalKey(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	seedDependencyGateOwner(t, f)

	res, err := runDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Held || len(res.DependencyPackets) != 1 {
		t.Fatalf("expected a held candidate with one packet, got %+v", res)
	}
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) != 1 {
		t.Fatalf("pending packets = %d (err=%v), want 1", len(summary.PendingSovereignItems), err)
	}
	params := summary.PendingSovereignItems[0].ProposedAction.Parameters
	// F24b: the packet cites the stored bundle as hold_evidence_id; the
	// gate record (res.EvidenceID) is stored after the packets so it can
	// carry their IDs for resume.
	gate := gateRecord(t, f, res.EvidenceID)
	if params["repository"] != "o/r" || params["canonical_name"] != "github.com/google/uuid" ||
		params["approval_scope"] != "major" || params["approval_major"] != float64(1) ||
		params["hold_evidence_id"] != string(gate.BundleEvidenceID) {
		t.Fatalf("packet parameters lack the approval key: %#v", params)
	}
}

// --- F24b: held candidate stored, resumed from its bundle ---

const depGateTwoMod = "module example.com/demo\n\ngo 1.24\n\nrequire (\n\tgithub.com/google/uuid v1.6.0\n\tgithub.com/pkg/errors v0.9.1\n)\n"
const depGateTwoCode = "package test\nimport (\n\t\"github.com/google/uuid\"\n\t\"github.com/pkg/errors\"\n)\nvar _ = errors.New\nvar _ = uuid.New\n"

// dependencyImplementer builds an agentic implementer on a caller-owned mock
// docker, so one test can Prepare repeatedly and count sandbox containers.
func dependencyImplementer(t *testing.T, f *driverFixture, attn *attention.Service, mockDocker string, allowed []string) *ghtriage.Implementer {
	t.Helper()
	return newImplementer(t, f, &implementationModel{}).
		WithAttention(attn).
		WithAgentic(ghtriage.AgenticConfig{
			ProviderRoutes: testProviderRoutes(),
			Mode:           "required",
			DockerBinary:   mockDocker,
			Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("d", 64),
			Entrypoint:     "/usr/local/bin/s42-entrypoint",
			CostControl:    "PREPAID_QUOTA",
			Model:          "claude-sonnet-4-5",
			AllowedPaths:   allowed,
			Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
			UsageSink:      &nopUsageSink{},
			WatchInterval:  50 * time.Millisecond,
			ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
				return []string{"-p", "--model", model}, nil
			},
		})
}

// holdDependencyCandidate runs one Prepare whose sandbox rewrites go.mod and
// code.go, expecting a dependency hold. It returns the result, the mock
// docker binary and its state dir (one .args file per container created).
func holdDependencyCandidate(t *testing.T, f *driverFixture, cfg ghtriage.GroundingConfig, caseID domain.ID, attn *attention.Service, newMod, code, root string) (ghtriage.ImplementationResult, string, string) {
	t.Helper()
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + newMod + `GOMOD
      cat <<'GOCODE' > "$ws_src/code.go"
` + code + `GOCODE
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "candidate"
`
	mockDocker, stateDir := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, root)
	if err != nil {
		t.Fatalf("Prepare (hold): %v", err)
	}
	if !res.Held || res.Record != nil {
		t.Fatalf("expected a held candidate, got %+v", res)
	}
	return res, mockDocker, stateDir
}

func containerCount(t *testing.T, stateDir string) int {
	t.Helper()
	entries, err := os.ReadDir(stateDir)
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

func attemptCount(t *testing.T, f *driverFixture) int {
	t.Helper()
	var n int
	if err := f.store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM attempts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// decideHeldPackets signs the Owner decision for every pending dependency
// packet, as `summa42 dependency approve|reject` does.
func decideHeldPackets(t *testing.T, f *driverFixture, attn *attention.Service, signer depGateSigner, decision attention.PacketStatus) {
	t.Helper()
	summary, err := attn.GetOwnerSummary(f.ctx)
	if err != nil || len(summary.PendingSovereignItems) == 0 {
		t.Fatalf("pending packets = %d (err=%v), want some", len(summary.PendingSovereignItems), err)
	}
	for _, pkt := range summary.PendingSovereignItems {
		signed, err := attention.NewDependencyDecision(signer, depGateCollective, pkt, decision, "ok", f.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := attn.RecordDependencyDecision(f.ctx, f.evidenceStore, signed); err != nil {
			t.Fatal(err)
		}
	}
}

func gateRecord(t *testing.T, f *driverFixture, id domain.ID) ghtriage.DependencyGateRecord {
	t.Helper()
	_, raw, err := f.evidenceStore.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var gate ghtriage.DependencyGateRecord
	if err := json.Unmarshal(raw, &gate); err != nil {
		t.Fatal(err)
	}
	return gate
}

// putGateFixture stores a mutated hold record the way the gate stores its
// own: linked under the case's hold subject prefix, so the scoped resume
// lookup sees it as the newest hold.
func putGateFixture(t *testing.T, f *driverFixture, caseID domain.ID, gate ghtriage.DependencyGateRecord) {
	t.Helper()
	raw, err := json.Marshal(gate)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)
	object, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind: ghtriage.KindDependencyGate, Subject: string(gate.AttemptID) + ":fixture", MediaType: "application/json",
	})
	if err != nil {
		t.Fatal(err)
	}
	subject := "dependency-hold:" + string(caseID) + ":" + string(gate.AttemptID) + ":fixture"
	if err := f.evidenceStore.LinkSubject(f.ctx, ghtriage.KindDependencyGate, subject, object.ID); err != nil {
		t.Fatal(err)
	}
}

func TestHeldCandidateStoresBundle(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	seedDependencyGateOwner(t, f)
	res, _, _ := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())

	gate := gateRecord(t, f, res.EvidenceID)
	if gate.BundleEvidenceID == "" || gate.TreeSHA == "" || gate.Repository != "o/r" || gate.PlanEvidenceID == "" {
		t.Fatalf("gate record lacks hold fields: %+v", gate)
	}
	if len(gate.ChangedPaths) != 2 {
		t.Fatalf("gate changed_paths = %v, want code.go and go.mod", gate.ChangedPaths)
	}
	bundleObj, bundleBytes, err := f.evidenceStore.Get(f.ctx, gate.BundleEvidenceID)
	if err != nil || bundleObj.Kind != ghtriage.KindDependencyHoldBundle {
		t.Fatalf("bundle evidence kind=%q err=%v", bundleObj.Kind, err)
	}
	exportDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(exportDir, "candidate.bundle"), bundleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	collected, err := repoworkspace.CollectBundleCandidate(f.ctx, repoworkspace.CollectBundleOptions{
		SourceRepo: cfg.Source.LocalPath, BaseSHA: cfg.Source.Commit,
		ExportDir: exportDir, WorkRepoDir: filepath.Join(t.TempDir(), "box"),
		AllowedPaths: cfg.AllowedPaths,
	})
	if err != nil {
		t.Fatalf("collect stored bundle: %v", err)
	}
	if collected.Candidate.TreeSHA != gate.TreeSHA {
		t.Fatalf("collected tree %s != hold tree %s", collected.Candidate.TreeSHA, gate.TreeSHA)
	}
	attempt, err := f.execSvc.Attempt(f.ctx, gate.AttemptID)
	if err != nil || attempt.State != domain.AttemptFailed {
		t.Fatalf("held attempt state = %v (err=%v), want FAILED", attempt.State, err)
	}
	updated, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updated.State != workflowcase.Active {
		t.Fatalf("case state = %v (err=%v), want ACTIVE", updated.State, err)
	}
	card, err := f.cases.Board().GetCardBySource(f.ctx, updated.MissionID, updated.Source, updated.ObjectID)
	if err != nil || card.Column != board.ColumnHeld {
		t.Fatalf("board card = %v (err=%v), want HELD", card.Column, err)
	}
}

func TestHeldCandidatePendingDoesNotRunSandbox(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	seedDependencyGateOwner(t, f)
	res, mockDocker, stateDir := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
	containers, attempts := containerCount(t, stateDir), attemptCount(t, f)

	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	again, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("second Prepare while pending: %v", err)
	}
	if !again.Held || again.Record != nil ||
		again.HeldReason != "implementation-held:awaiting-owner (1 of 1 pending)" {
		t.Fatalf("expected awaiting-owner hold, got %+v", again)
	}
	if len(again.DependencyPackets) != 1 || again.DependencyPackets[0] != res.DependencyPackets[0] {
		t.Fatalf("pending packets = %v, want %v", again.DependencyPackets, res.DependencyPackets)
	}
	if got := containerCount(t, stateDir); got != containers {
		t.Fatalf("sandbox containers %d -> %d while pending", containers, got)
	}
	if got := attemptCount(t, f); got != attempts {
		t.Fatalf("attempts %d -> %d while pending", attempts, got)
	}
}

func TestHeldCandidateResumesFromStoredBundle(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	root := t.TempDir()
	res, mockDocker, stateDir := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateTwoMod, depGateTwoCode, root)
	if len(res.DependencyPackets) != 2 {
		t.Fatalf("packets = %v, want 2", res.DependencyPackets)
	}
	gate := gateRecord(t, f, res.EvidenceID)
	decideHeldPackets(t, f, attn, signer, attention.StatusApproved)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	containers := containerCount(t, stateDir)

	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	resumed, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("resume Prepare: %v", err)
	}
	if resumed.Held || resumed.Record == nil || !resumed.Record.AllPassed {
		t.Fatalf("expected a validated resumed record, got %+v", resumed)
	}
	if resumed.Record.TreeSHA != gate.TreeSHA {
		t.Fatalf("resumed tree %s != hold tree %s", resumed.Record.TreeSHA, gate.TreeSHA)
	}
	if resumed.Record.AttemptID == gate.AttemptID {
		t.Fatalf("resume reused the held attempt %s", gate.AttemptID)
	}
	if len(resumed.Record.Commands) == 0 {
		t.Fatal("resumed record has no validation commands")
	}
	if got := containerCount(t, stateDir); got != containers {
		t.Fatalf("sandbox containers %d -> %d on resume", containers, got)
	}
	updated, err := f.cases.Get(f.ctx, caseID)
	if err != nil {
		t.Fatal(err)
	}
	card, err := f.cases.Board().GetCardBySource(f.ctx, updated.MissionID, updated.Source, updated.ObjectID)
	if err != nil || card.Column != board.ColumnReview {
		t.Fatalf("board card = %v (err=%v), want REVIEW", card.Column, err)
	}
	if _, _, found, err := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindDependencyHoldReleased, 10,
		func(_ evidence.EvidenceObject, _ []byte) bool { return true }); err != nil || !found {
		t.Fatalf("released record found=%v err=%v", found, err)
	}
}

func TestResumeRefusesNarrowedScopeOrOtherTree(t *testing.T) {
	t.Run("narrowed scope", func(t *testing.T) {
		f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
		signer := seedDependencyGateOwner(t, f)
		_, mockDocker, _ := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
		decideHeldPackets(t, f, attn, signer, attention.StatusApproved)

		impl := dependencyImplementer(t, f, attn, mockDocker, []string{"go.mod"})
		res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
		if err == nil || res.Record != nil {
			t.Fatalf("narrowed scope resume: res=%+v err=%v, want refusal", res, err)
		}
		if _, _, found, ferr := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 10,
			func(_ evidence.EvidenceObject, _ []byte) bool { return true }); ferr != nil || found {
			t.Fatalf("implementation record after refused resume: found=%v err=%v", found, ferr)
		}
	})
	t.Run("other tree", func(t *testing.T) {
		f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
		signer := seedDependencyGateOwner(t, f)
		res, mockDocker, _ := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
		decideHeldPackets(t, f, attn, signer, attention.StatusApproved)

		gate := gateRecord(t, f, res.EvidenceID)
		gate.TreeSHA = strings.Repeat("a", 40)
		gate.Dependencies[0].PacketID = res.DependencyPackets[0]
		putGateFixture(t, f, caseID, gate)
		impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
		out, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
		if err == nil || out.Record != nil {
			t.Fatalf("other-tree resume: res=%+v err=%v, want refusal", out, err)
		}
	})
}

func TestRejectedDependencyBlocksHeldCase(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	_, mockDocker, stateDir := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
	decideHeldPackets(t, f, attn, signer, attention.StatusRejected)
	containers, attempts := containerCount(t, stateDir), attemptCount(t, f)

	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if !errors.Is(err, ghtriage.ErrDependencyRejected) || res.Record != nil {
		t.Fatalf("rejected resume: res=%+v err=%v, want ErrDependencyRejected", res, err)
	}
	updated, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updated.State != workflowcase.Blocked {
		t.Fatalf("case state = %v (err=%v), want BLOCKED", updated.State, err)
	}
	if got := containerCount(t, stateDir); got != containers {
		t.Fatalf("sandbox containers %d -> %d on rejection", containers, got)
	}
	if got := attemptCount(t, f); got != attempts {
		t.Fatalf("attempts %d -> %d on rejection", attempts, got)
	}
}

func TestResumedGateRequiresExactlyHeldChanges(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	res, mockDocker, _ := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateTwoMod, depGateTwoCode, t.TempDir())
	decideHeldPackets(t, f, attn, signer, attention.StatusApproved)

	gate := gateRecord(t, f, res.EvidenceID)
	gate.Dependencies = gate.Dependencies[:1]
	gate.Dependencies[0].PacketID = res.DependencyPackets[0]
	putGateFixture(t, f, caseID, gate)
	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	out, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err == nil || out.Record != nil {
		t.Fatalf("changed-set resume: res=%+v err=%v, want refusal", out, err)
	}
	if _, _, found, ferr := f.evidenceStore.FindByKind(f.ctx, ghtriage.KindImplementation, 10,
		func(_ evidence.EvidenceObject, _ []byte) bool { return true }); ferr != nil || found {
		t.Fatalf("implementation record after refused resume: found=%v err=%v", found, ferr)
	}
}

func TestHeldWithoutAttentionBlocksCase(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	_ = attn
	stepBody := `
      cat <<'GOMOD' > "$ws_src/go.mod"
` + depGateUUIDMod + `GOMOD
      cat <<'GOCODE' > "$ws_src/code.go"
` + depGateUUIDCode + `GOCODE
      git -C "$ws_src" add go.mod code.go
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "candidate"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	impl := dependencyImplementer(t, f, nil, mockDocker, cfg.AllowedPaths)
	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil || !res.Held || len(res.DependencyPackets) != 0 {
		t.Fatalf("hold without attention: res=%+v err=%v", res, err)
	}
	updated, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updated.State != workflowcase.Blocked {
		t.Fatalf("case state = %v (err=%v), want BLOCKED without attention", updated.State, err)
	}
}

// F24b review minor: a packet approval must not outrank a newer tuple
// rejection for the same (repository, ecosystem, name, major). The fresh
// gate consults the newest tuple decision; resume must too, or a withdrawn
// approval would still release the held candidate.
func TestLaterTupleRejectionBlocksResume(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	_, mockDocker, stateDir := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
	decideHeldPackets(t, f, attn, signer, attention.StatusApproved)
	f.clock.Advance(time.Minute)
	recordDependencyDecision(t, f, attn, signer, uuidApprovalParams("o/r", 1), attention.StatusRejected)
	containers, attempts := containerCount(t, stateDir), attemptCount(t, f)

	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if !errors.Is(err, ghtriage.ErrDependencyRejected) || res.Record != nil {
		t.Fatalf("resume after later tuple rejection: res=%+v err=%v, want ErrDependencyRejected", res, err)
	}
	updated, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updated.State != workflowcase.Blocked {
		t.Fatalf("case state = %v (err=%v), want BLOCKED", updated.State, err)
	}
	if got := containerCount(t, stateDir); got != containers {
		t.Fatalf("sandbox containers %d -> %d on withdrawn approval", containers, got)
	}
	if got := attemptCount(t, f); got != attempts {
		t.Fatalf("attempts %d -> %d on withdrawn approval", attempts, got)
	}
}

// F24b review minor: the hold lookup window must be scoped to this case.
// Gate records of other cases, however many, must not push this case's hold
// out of the newest-first window and lose the resume.
func TestHoldLookupSurvivesOtherCasesGateRecords(t *testing.T) {
	f, cfg, caseID, attn := readyDependencyImplementation(t, depGateBaseMod)
	signer := seedDependencyGateOwner(t, f)
	_, mockDocker, _ := holdDependencyCandidate(t, f, cfg, caseID, attn, depGateUUIDMod, depGateUUIDCode, t.TempDir())
	f.clock.Advance(time.Minute)
	for i := 0; i < 130; i++ {
		other := ghtriage.DependencyGateRecord{
			Schema:           ghtriage.KindDependencyGate,
			CaseID:           domain.ID("case-other"),
			BundleEvidenceID: domain.ID("evidence-other-bundle"),
			CreatedAt:        f.clock.Now(),
		}
		raw, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{
			Kind: ghtriage.KindDependencyGate, MediaType: "application/json",
		}); err != nil {
			t.Fatal(err)
		}
	}
	decideHeldPackets(t, f, attn, signer, attention.StatusApproved)

	impl := dependencyImplementer(t, f, attn, mockDocker, cfg.AllowedPaths)
	resumed, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("resume Prepare behind 130 other-case gate records: %v", err)
	}
	if resumed.Held || resumed.Record == nil || !resumed.Record.AllPassed {
		t.Fatalf("expected a validated resumed record, got %+v", resumed)
	}
}
