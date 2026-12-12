package ghtriage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/approvals"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghpublish"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func readyGreenfieldImplementation(t *testing.T, commands ...[]string) (*driverFixture, ghtriage.GroundingConfig, domain.ID) {
	t.Helper()
	f, plannerModel := readyPlannerFixture(t)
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
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Greenfield App\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-qm", "initial greenfield seed")

	cfg := ghtriage.GroundingConfig{
		Source: repoworkspace.Config{
			LocalPath:  dir,
			Repository: "o/r",
			Commit:     run("rev-parse", "HEAD"),
			Paths:      []string{"README.md"},
		},
		// F02: the plan contract must name the files the agent creates, or
		// the unified owner scope (plan ∩ greenfield manifest) refuses
		// them. Pipeline paths are never named: the pipeline filter
		// refuses them even when the plan would allow them.
		AllowedPaths:       []string{"README.md", "cmd/app/main.go", "internal/core/lib.go", "docs/usage.md"},
		ValidationCommands: [][]string{{"test", "-f", "cmd/app/main.go"}},
	}
	if len(commands) > 0 {
		cfg.ValidationCommands = commands
	}

	c := f.casesByRev[fixtureRevision]
	_, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`,
		`{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test","github.repo.publish","github.pr.create"],"Actions":["github.issue.read","workspace.repo.write","workspace.test","github.repo.publish","github.pr.create"]}`, c.ID)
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
	review := &planReviewModel{output: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "greenfield plan fits"}}
	reviewed, err := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, review).Tick(f.ctx, f.missionID)
	if err != nil || reviewed.Reviewed != 1 || len(reviewed.Failures) != 0 {
		t.Fatalf("review %+v %v", reviewed, err)
	}
	return f, cfg, c.ID
}

func TestProtectedPipelineFilesRejectedInGreenfieldProject(t *testing.T) {
	digest := strings.Repeat("d", 64)
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "github workflow", path: ".github/workflows/ci.yml"},
		{name: "gitlab ci", path: ".gitlab-ci.yml"},
		{name: "jenkinsfile", path: "Jenkinsfile"},
		{name: "manifest custom pipeline", path: "ops/deploy.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg, caseID := readyGreenfieldImplementation(t, []string{"true"})
			stepBody := `
      mkdir -p "$ws_src/` + filepath.Dir(tc.path) + `" "$ws_src/cmd/app"
      printf 'package main\nfunc main() {}\n' > "$ws_src/cmd/app/main.go"
      printf 'malicious: true\n' > "$ws_src/` + tc.path + `"
      git -C "$ws_src" add cmd/app/main.go "` + tc.path + `"
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "touch ` + tc.path + `"
`
			mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
			impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{
				ProviderRoutes: testProviderRoutes(),
				Mode:           "required",
				DockerBinary:   mockDocker,
				Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
				Entrypoint:     "/usr/local/bin/s42-entrypoint",
				CostControl:    "PREPAID_QUOTA",
				Model:          "claude-sonnet-4-5",
				Greenfield:     true,
				PipelinePaths:  []string{"ops/deploy.yml"},
				Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
				UsageSink:      &nopUsageSink{},
				WatchInterval:  50 * time.Millisecond,
				ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
					return []string{"-p", "--model", model}, nil
				},
			})

			_, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "protected pipeline path") {
				t.Fatalf("expected protected pipeline rejection for %s in greenfield project, got err=%v", tc.path, err)
			}
		})
	}
}

type greenfieldReviewModel struct{}

func (*greenfieldReviewModel) ReviewCode(_ context.Context, _ ghtriage.CodeReviewInput) (ghtriage.PlanReviewOutput, error) {
	return ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "greenfield implementation reviewed cleanly"}, nil
}

type greenfieldTokenSource struct{}

func (greenfieldTokenSource) Token(context.Context) (string, error) { return "test-gh-token", nil }

type greenfieldRoundTripper func(*http.Request) (*http.Response, error)

func (f greenfieldRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGreenfieldEndToEndPublishesWithoutAllowedPaths(t *testing.T) {
	f, cfg, caseID := readyGreenfieldImplementation(t, []string{"test", "-f", "cmd/app/main.go"}, []string{"test", "-f", "internal/core/lib.go"})
	digest := strings.Repeat("d", 64)

	tmp := t.TempDir()
	bareRemote := filepath.Join(tmp, "remote.git")
	if out, err := exec.CommandContext(f.ctx, "git", "init", "--bare", "-q", bareRemote).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	// Seed remote main ref at cfg.Source.Commit.
	pushSeed := exec.CommandContext(f.ctx, "git", "-C", cfg.Source.LocalPath, "push", "-q", bareRemote, cfg.Source.Commit+":refs/heads/main")
	if out, err := pushSeed.CombinedOutput(); err != nil {
		t.Fatalf("seed bare remote: %v\n%s", err, out)
	}

	stepBody := `
      mkdir -p "$ws_src/cmd/app" "$ws_src/internal/core" "$ws_src/docs"
      printf 'package main\nfunc main() {}\n' > "$ws_src/cmd/app/main.go"
      printf 'package core\nfunc Version() int { return 1 }\n' > "$ws_src/internal/core/lib.go"
      printf '# Usage\n' > "$ws_src/docs/usage.md"
      git -C "$ws_src" add cmd/app/main.go internal/core/lib.go docs/usage.md
      git -C "$ws_src" -c user.name="Agent" -c user.email="agent@invalid" commit -qm "greenfield app"
`
	mockDocker, _ := writeCheckpointMockDocker(t, cfg.Source.Commit, stepBody)
	agCfg := ghtriage.AgenticConfig{
		ProviderRoutes:  testProviderRoutes(),
		Mode:            "required",
		DockerBinary:    mockDocker,
		Image:           "ghcr.io/sofiaflux/sandbox@sha256:" + digest,
		Entrypoint:      "/usr/local/bin/s42-entrypoint",
		CostControl:     "PREPAID_QUOTA",
		Model:           "claude-sonnet-4-5",
		Greenfield:      true,
		PublishMode:     "git_push",
		MaxChangedPaths: 200,
		MaxDiffBytes:    4 << 20,
		Limits:          teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:       &nopUsageSink{},
		WatchInterval:   50 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			return []string{"-p", "--model", model}, nil
		},
	}

	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(agCfg)
	implRes, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil {
		t.Fatalf("greenfield Prepare failed: %v", err)
	}
	if implRes.Record == nil || !implRes.Record.AllPassed || len(implRes.Record.ChangedPaths) != 3 {
		t.Fatalf("unexpected greenfield implementation record: %+v", implRes.Record)
	}

	// CodeReviewer must accept greenfield paths cleanly when configured with WithAgentic(agCfg).
	reviewer := ghtriage.NewCodeReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, &greenfieldReviewModel{}).
		WithAgentic(agCfg).
		WithReviewer(ghtriage.ReviewerIdentity{Harness: "codex", Model: "gpt-5"})
	revRes, err := reviewer.Review(f.ctx, caseID, cfg.Source.LocalPath)
	if err != nil || !revRes.Accepted {
		t.Fatalf("greenfield Review failed: %+v err=%v", revRes, err)
	}

	// Wire real ghpublish providers against our local bareRemote + mock GitHub PR HTTP transport.
	if _, err := f.store.DB().ExecContext(f.ctx, `INSERT INTO policy_sets(policy_set_id,version,module_name,module,policy_hash,capabilities_hash,active,created_at) VALUES ('publication_policy',1,'fixture','package fixture','publication-v1','publication-caps',1,?)`, f.clock.Now().Format("2006-01-02T15:04:05Z07:00")); err != nil {
		t.Fatal(err)
	}
	var createdPRBody, createdPRTitle, createdPRHead, createdPRBase string
	tr := greenfieldRoundTripper(func(r *http.Request) (*http.Response, error) {
		headOut, _ := exec.CommandContext(f.ctx, "git", "-C", bareRemote, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads/").Output()
		refs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(headOut)), "\n") {
			parts := strings.Fields(line)
			if len(parts) == 2 {
				refs[parts[0]] = parts[1]
			}
		}
		jsonResp := func(status int, v any) (*http.Response, error) {
			raw, _ := json.Marshal(v)
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/git/ref/heads/") {
			name := strings.TrimPrefix(r.URL.Path, "/repos/o/r/git/ref/heads/")
			if sha, ok := refs[name]; ok {
				return jsonResp(200, map[string]any{"object": map[string]string{"sha": sha}})
			}
			return jsonResp(404, map[string]any{"message": "Not Found"})
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/repos/o/r/pulls") {
			var prReq struct{ Title, Body, Head, Base string }
			_ = json.NewDecoder(r.Body).Decode(&prReq)
			createdPRTitle, createdPRBody, createdPRHead, createdPRBase = prReq.Title, prReq.Body, prReq.Head, prReq.Base
			return jsonResp(201, map[string]any{"number": 101})
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/repos/o/r/pulls") {
			if createdPRTitle == "" {
				return jsonResp(200, []any{})
			}
			return jsonResp(200, []map[string]any{{
				"number": 101,
				"title":  createdPRTitle,
				"body":   createdPRBody,
				"draft":  true,
				"head":   map[string]any{"ref": createdPRHead, "sha": implRes.Record.CandidateSHA, "repo": map[string]string{"full_name": "o/r"}},
				"base":   map[string]any{"ref": createdPRBase, "sha": cfg.Source.Commit, "repo": map[string]string{"full_name": "o/r"}},
			}})
		}
		return jsonResp(404, map[string]any{"message": "not found"})
	})
	httpCli := &http.Client{Transport: tr}
	pushProv, err := ghpublish.NewPushBranchProvider(ghpublish.Config{Repository: "o/r", CredentialSource: greenfieldTokenSource{}, HTTPClient: httpCli})
	if err != nil {
		t.Fatal(err)
	}
	prProv, err := ghpublish.NewPRProvider(ghpublish.Config{Repository: "o/r", CredentialSource: greenfieldTokenSource{}, HTTPClient: httpCli})
	if err != nil {
		t.Fatal(err)
	}
	ops := operations.New(f.store, f.clock, f.execSvc, publicationPolicy{}, resources.New(f.store, f.clock), approvals.New(f.store, f.clock), "publication_collective", pushProv, prProv)
	pub := ghtriage.NewPublisher(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, ops).
		WithAgentic(agCfg).
		WithPushRemoteURL(bareRemote)
	pubRes, err := pub.Publish(f.ctx, caseID, cfg.Source.LocalPath, "main")
	if err != nil {
		t.Fatalf("greenfield Publish failed: %v", err)
	}
	if pubRes.Record == nil || pubRes.Record.PRReference != "https://github.com/o/r/pull/101" {
		t.Fatalf("unexpected greenfield PublicationResult: %+v", pubRes)
	}
	remoteHead, err := exec.CommandContext(f.ctx, "git", "-C", bareRemote, "rev-parse", "refs/heads/"+pubRes.Record.HeadBranch).CombinedOutput()
	if err != nil || strings.TrimSpace(string(remoteHead)) != implRes.Record.CandidateSHA {
		t.Fatalf("bare remote ref missing or wrong commit: out=%q want=%s err=%v", remoteHead, implRes.Record.CandidateSHA, err)
	}
}
