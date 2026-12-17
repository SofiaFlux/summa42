package ghtriage_test

import (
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
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readyDependencyImplementation(t *testing.T, gomodBody string, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID, *attention.Service) {
	t.Helper()
	f, plannerModel := readyPlannerFixture(t)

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

	// Verify case is BLOCKED waiting Owner decision.
	updatedCase, err := f.cases.Get(f.ctx, caseID)
	if err != nil || updatedCase.State != workflowcase.Blocked {
		t.Fatalf("expected case state BLOCKED, got %v (err=%v)", updatedCase.State, err)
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
