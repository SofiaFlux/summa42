package ghtriage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/approvals"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/ghpublish"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/operations"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

// greenfieldRepo builds a repository on branch main; a nil setup makes the
// one --allow-empty commit spec §3.1 requires.
func greenfieldRepo(t *testing.T, setup func(dir string)) (string, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, raw, err)
		}
		return strings.TrimSpace(string(raw))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	if setup != nil {
		setup(dir)
		run("add", "-A")
		run("commit", "-qm", "base")
	} else {
		run("commit", "-q", "--allow-empty", "-m", "empty")
	}
	return dir, run("rev-parse", "HEAD")
}

func writeRepoFile(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0600); err != nil {
		t.Fatal(err)
	}
}

func greenfieldGrounding(dir, commit string) ghtriage.GroundingConfig {
	return ghtriage.GroundingConfig{
		Source:             repoworkspace.Config{LocalPath: dir, Repository: "o/r", Commit: commit},
		Greenfield:         true,
		ValidationCommands: [][]string{{"test", "-f", "code.go"}},
	}
}

func greenfieldResolver(manifest *ghtriage.AgenticConfig) ghtriage.ManifestResolver {
	return func(context.Context, string) (*ghtriage.AgenticConfig, error) { return manifest, nil }
}

type sequencedPlanModel struct {
	outputs []ghtriage.PlanOutput
	inputs  []ghtriage.PlanInput
}

func (m *sequencedPlanModel) Plan(_ context.Context, input ghtriage.PlanInput) (ghtriage.PlanOutput, error) {
	m.inputs = append(m.inputs, input)
	i := len(m.inputs) - 1
	if i >= len(m.outputs) {
		i = len(m.outputs) - 1
	}
	return m.outputs[i], nil
}

func greenfieldPlanOutput(paths ...string) ghtriage.PlanOutput {
	out := validPlannerOutput()
	out.AllowedPaths = paths
	return out
}

func grantImplementation(t *testing.T, f *driverFixture) domain.ID {
	t.Helper()
	c := f.casesByRev[fixtureRevision]
	_, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_cases SET grant_json=? WHERE case_id=?`,
		`{"Capabilities":["github.issue.read","workspace.repo.write","workspace.test"],"Actions":["github.issue.read","workspace.repo.write","workspace.test"]}`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c.ID
}

// greenfieldPlanned runs the planner over cfg with a greenfield manifest and
// returns the fixture, model and stored plan.
func greenfieldPlanned(t *testing.T, cfg ghtriage.GroundingConfig, model ghtriage.PlanModel, manifest *ghtriage.AgenticConfig) (*driverFixture, ghtriage.Plan) {
	t.Helper()
	f, _ := readyPlannerFixture(t)
	grantImplementation(t, f)
	planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model).
		WithManifestResolver(greenfieldResolver(manifest))
	if err := planner.SetGrounding(cfg); err != nil {
		t.Fatal(err)
	}
	result, err := planner.Tick(f.ctx, f.missionID)
	if err != nil || result.Planned != 1 || len(result.Failures) != 0 {
		t.Fatalf("greenfield plan: %+v %v", result, err)
	}
	p, _ := storedPlan(t, f)
	return f, p
}

func greenfieldReviewed(t *testing.T, f *driverFixture) {
	t.Helper()
	review := &planReviewModel{output: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "scope fits"}}
	reviewer := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, review).
		WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: true}))
	reviewed, err := reviewer.Tick(f.ctx, f.missionID)
	if err != nil || reviewed.Reviewed != 1 || len(reviewed.Failures) != 0 || review.calls != 1 {
		t.Fatalf("greenfield plan review: %+v calls=%d %v", reviewed, review.calls, err)
	}
}

func storedContext(t *testing.T, f *driverFixture, p ghtriage.Plan) repoworkspace.Snapshot {
	t.Helper()
	_, raw, err := f.evidenceStore.Get(f.ctx, p.Source.ContextEvidenceID)
	if err != nil {
		t.Fatal(err)
	}
	var snap repoworkspace.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestGreenfieldEmptyRepositoryPlansAndPublishes(t *testing.T) {
	dir, commit := greenfieldRepo(t, nil)
	cfg := greenfieldGrounding(dir, commit)
	model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
	f, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true})
	id := f.casesByRev[fixtureRevision].ID
	if p.Source == nil || len(p.Source.AllowedPaths) != 1 || p.Source.AllowedPaths[0] != "code.go" || p.Source.BaseSHA != commit {
		t.Fatalf("plan contract = %+v", p.Source)
	}
	snap := storedContext(t, f, p)
	if snap.Schema != repoworkspace.GreenfieldSchema || len(snap.Files) != 0 || len(snap.Omitted) != 0 ||
		snap.TreeSHA != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Fatalf("empty-tree snapshot = %+v", snap)
	}
	if len(model.inputs) != 1 || !strings.Contains(model.inputs[0].Question, ghtriage.GreenfieldPlanNote) {
		t.Fatalf("planner question lacks the greenfield note: %+v", model.inputs)
	}
	greenfieldReviewed(t, f)
	implModel := &implementationModel{}
	impl := newImplementer(t, f, implModel).WithAgentic(ghtriage.AgenticConfig{Greenfield: true})
	got, err := impl.Prepare(f.ctx, id, dir, t.TempDir())
	if err != nil || got.Record == nil || !got.Record.AllPassed {
		t.Fatalf("implement on empty base: %+v %v", got, err)
	}
	reviewModel := &codeReviewModel{verdict: "ACCEPT"}
	reviewed, err := ghtriage.NewCodeReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, reviewModel).
		WithAgentic(ghtriage.AgenticConfig{Greenfield: true}).Review(f.ctx, id, dir)
	if err != nil || !reviewed.Accepted {
		t.Fatalf("code review: %+v %v", reviewed, err)
	}
	grantPublication(t, f, id)
	ops, b, pr := greenfieldPublicationOps(t, f)
	pub, err := ghtriage.NewPublisher(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, ops).
		WithAgentic(ghtriage.AgenticConfig{Greenfield: true}).Publish(f.ctx, id, dir, "main")
	if err != nil || pub.Record == nil || b.writes != 1 || pr.writes != 1 {
		t.Fatalf("publish: %+v %v writes=%d/%d", pub, err, b.writes, pr.writes)
	}
}

func TestGreenfieldScaffoldOnlyGrounding(t *testing.T) {
	dir, commit := greenfieldRepo(t, func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# app\n"))
		writeRepoFile(t, dir, "go.mod", []byte("module app\n"))
		writeRepoFile(t, dir, ".env.example", []byte("SECRET=hunter2\n"))
		writeRepoFile(t, dir, "blob.bin", []byte{0, 1, 2, 3})
		if err := os.Symlink("README.md", filepath.Join(dir, "link")); err != nil {
			t.Skip(err)
		}
	})
	cfg := greenfieldGrounding(dir, commit)
	model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("main.go", "README.md")}}
	f, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true})
	snap := storedContext(t, f, p)
	var files []string
	for _, file := range snap.Files {
		files = append(files, file.Path)
	}
	if fmt.Sprint(files) != "[README.md go.mod]" {
		t.Fatalf("snapshot files = %v", files)
	}
	wantOmitted := map[string]string{".env.example": "sensitive", "blob.bin": "not_text", "link": "not_regular"}
	if len(snap.Omitted) != len(wantOmitted) {
		t.Fatalf("omitted = %+v", snap.Omitted)
	}
	for _, o := range snap.Omitted {
		if wantOmitted[o.Path] != o.Reason {
			t.Fatalf("omitted %+v, want reason %q", o, wantOmitted[o.Path])
		}
	}
	prompt, err := json.Marshal(model.inputs[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(prompt, []byte("hunter2")) {
		t.Fatal("omitted sensitive content reached the planner prompt")
	}
	if !bytes.Contains(prompt, []byte(".env.example")) || !bytes.Contains(prompt, []byte("sensitive")) {
		t.Fatal("planner was not told about the omitted entry")
	}
}

func TestGreenfieldFlagWithoutSignedManifestRefuses(t *testing.T) {
	dir, commit := greenfieldRepo(t, nil)
	rows := []struct {
		name     string
		resolver ghtriage.ManifestResolver
	}{
		{"nil resolver", nil},
		{"resolver error", func(context.Context, string) (*ghtriage.AgenticConfig, error) {
			return nil, errors.New("manifest cannot be verified")
		}},
		{"no manifest", greenfieldResolver(nil)},
		{"greenfield false", greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: false})},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f, _ := readyPlannerFixture(t)
			model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
			planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model)
			if row.resolver != nil {
				planner.WithManifestResolver(row.resolver)
			}
			if err := planner.SetGrounding(greenfieldGrounding(dir, commit)); err != nil {
				t.Fatal(err)
			}
			result, err := planner.Tick(f.ctx, f.missionID)
			if err != nil || result.Planned != 0 || len(result.Failures) != 1 {
				t.Fatalf("result = %+v %v", result, err)
			}
			if len(model.inputs) != 0 {
				t.Fatalf("model called %d times without a greenfield manifest", len(model.inputs))
			}
			c := f.casesByRev[fixtureRevision]
			if _, _, found, err := f.evidenceStore.FindBySubject(f.ctx, ghtriage.KindPlanFailure, string(c.CurrentWorkID)+"#1"); err != nil || found {
				t.Fatalf("configuration refusal counted toward the failure cap: found=%v err=%v", found, err)
			}
		})
	}
}

func TestGreenfieldMarkRemovedStopsLaterStages(t *testing.T) {
	dir, commit := greenfieldRepo(t, nil)
	cfg := greenfieldGrounding(dir, commit)
	plan := func(t *testing.T) (*driverFixture, domain.ID) {
		model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
		f, _ := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true})
		return f, f.casesByRev[fixtureRevision].ID
	}

	t.Run("plan review", func(t *testing.T) {
		f, id := plan(t)
		review := &planReviewModel{output: ghtriage.PlanReviewOutput{Verdict: "ACCEPT", Reason: "scope fits"}}
		reviewer := ghtriage.NewPlanReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, review).
			WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: false}))
		result, err := reviewer.Tick(f.ctx, f.missionID)
		if err != nil || result.Held != 1 || review.calls != 0 {
			t.Fatalf("plan review after mark removal: %+v calls=%d %v", result, review.calls, err)
		}
		c, err := f.cases.Get(f.ctx, id)
		if err != nil || c.State != workflowcase.Blocked {
			t.Fatalf("case = %+v %v, want held", c, err)
		}
	})

	for _, agentic := range []*ghtriage.AgenticConfig{nil, {Greenfield: false}} {
		name := "implement without agentic config"
		if agentic != nil {
			name = "implement with greenfield false"
		}
		t.Run(name, func(t *testing.T) {
			f, id := plan(t)
			greenfieldReviewed(t, f)
			implModel := &implementationModel{}
			impl := newImplementer(t, f, implModel)
			if agentic != nil {
				impl.WithAgentic(*agentic)
			}
			if _, err := impl.Prepare(f.ctx, id, dir, t.TempDir()); err == nil || !strings.Contains(err.Error(), "greenfield") {
				t.Fatalf("implement after mark removal: err = %v", err)
			}
			if implModel.calls.Load() != 0 {
				t.Fatal("implementation model called after mark removal")
			}
		})
	}

	t.Run("code review and publication", func(t *testing.T) {
		f, id := plan(t)
		greenfieldReviewed(t, f)
		impl := newImplementer(t, f, &implementationModel{}).WithAgentic(ghtriage.AgenticConfig{Greenfield: true})
		if got, err := impl.Prepare(f.ctx, id, dir, t.TempDir()); err != nil || got.Record == nil {
			t.Fatalf("implement: %+v %v", got, err)
		}
		reviewModel := &codeReviewModel{verdict: "ACCEPT"}
		if _, err := ghtriage.NewCodeReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, reviewModel).
			Review(f.ctx, id, dir); err == nil || !strings.Contains(err.Error(), "greenfield") {
			t.Fatalf("code review after mark removal: err = %v", err)
		}
		if reviewModel.calls.Load() != 0 {
			t.Fatal("code review model called after mark removal")
		}
		reviewed, err := ghtriage.NewCodeReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, reviewModel).
			WithAgentic(ghtriage.AgenticConfig{Greenfield: true}).Review(f.ctx, id, dir)
		if err != nil || !reviewed.Accepted {
			t.Fatalf("code review with mark: %+v %v", reviewed, err)
		}
		grantPublication(t, f, id)
		ops, b, pr := publicationOps(t, f)
		if _, err := ghtriage.NewPublisher(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, ops).
			Publish(f.ctx, id, dir, "main"); err == nil || !strings.Contains(err.Error(), "greenfield") {
			t.Fatalf("publication after mark removal: err = %v", err)
		}
		if b.writes != 0 || pr.writes != 0 {
			t.Fatalf("publication wrote after mark removal: %d/%d", b.writes, pr.writes)
		}
	})
}

// tamperPlanContext stores a mutated copy of the plan's context snapshot and
// a plan citing it, and points the planning assessment at the new plan, so
// later stages load the mutated snapshot exactly as stored evidence.
func tamperPlanContext(t *testing.T, f *driverFixture, mutate func(*repoworkspace.Snapshot)) {
	t.Helper()
	p, _ := storedPlan(t, f)
	snap := storedContext(t, f, p)
	mutate(&snap)
	raw, err := snap.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	object, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "application/json", Kind: ghtriage.KindSourceContext})
	if err != nil {
		t.Fatal(err)
	}
	p.Source.ContextEvidenceID = object.ID
	p.Source.ContextHash = object.ContentHash
	planRaw, err := p.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	planObject, err := f.evidenceStore.Put(f.ctx, bytes.NewReader(planRaw), evidence.Metadata{MediaType: ghtriage.DecisionMediaType, Kind: ghtriage.KindPlan})
	if err != nil {
		t.Fatal(err)
	}
	c := f.casesByRev[fixtureRevision]
	records, err := f.cases.ListAssessments(f.ctx, c.ID)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %+v %v", records, err)
	}
	var req workflowcase.AssessmentRequest
	if err := json.Unmarshal([]byte(records[0].RequestJSON), &req); err != nil {
		t.Fatal(err)
	}
	req.Assessment.EvidenceIDs = []string{string(planObject.ID)}
	changed, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(f.ctx, `UPDATE workflow_assessments SET request_json=? WHERE assessment_id=?`, string(changed), records[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestGreenfieldPinnedSnapshotCheckedOnReplay(t *testing.T) {
	setup := func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# app\n"))
		writeRepoFile(t, dir, ".env.example", []byte("SECRET=hunter2\n"))
	}
	rows := []struct {
		name   string
		mutate func(*repoworkspace.Snapshot)
	}{
		{"another tree_sha", func(s *repoworkspace.Snapshot) { s.TreeSHA = strings.Repeat("b", 40) }},
		{"missing file", func(s *repoworkspace.Snapshot) { s.Files = []repoworkspace.File{} }},
		{"another omission reason", func(s *repoworkspace.Snapshot) { s.Omitted[0].Reason = "not_text" }},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			dir, commit := greenfieldRepo(t, setup)
			model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
			f, _ := greenfieldPlanned(t, greenfieldGrounding(dir, commit), model, &ghtriage.AgenticConfig{Greenfield: true})
			id := f.casesByRev[fixtureRevision].ID
			tamperPlanContext(t, f, row.mutate)
			greenfieldReviewed(t, f)
			implModel := &implementationModel{}
			impl := newImplementer(t, f, implModel).WithAgentic(ghtriage.AgenticConfig{Greenfield: true})
			if _, err := impl.Prepare(f.ctx, id, dir, t.TempDir()); err == nil || !strings.Contains(err.Error(), "differs") {
				t.Fatalf("implement replayed a mutated snapshot: err = %v", err)
			}
			if implModel.calls.Load() != 0 {
				t.Fatal("implementation model called on a mutated snapshot")
			}
		})
	}
}

func TestGreenfieldPlanPathsRefused(t *testing.T) {
	setup := func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# app\n"))
		writeRepoFile(t, dir, "src/app.go", []byte("package src\n"))
		writeRepoFile(t, dir, ".env.example", []byte("SECRET=hunter2\n"))
		writeRepoFile(t, dir, ".github/workflows/ci.yml", []byte("name: ci\n"))
		writeRepoFile(t, dir, "ci/build.yml", []byte("name: build\n"))
	}
	rows := []struct {
		name     string
		bad      ghtriage.PlanOutput
		good     string
		cfg      func(*ghtriage.GroundingConfig)
		manifest *ghtriage.AgenticConfig
	}{
		{"read request", ghtriage.PlanOutput{ReadRepoFile: []string{"README.md"}}, "code.go", nil, nil},
		{"no paths", greenfieldPlanOutput(), "code.go", nil, nil},
		{"unsafe path", greenfieldPlanOutput("../x.go"), "code.go", nil, nil},
		{"duplicate path", greenfieldPlanOutput("a.go", "a.go"), "code.go", nil, nil},
		{"git component", greenfieldPlanOutput("x/.GIT/config"), "code.go", nil, nil},
		{"protected pipeline path", greenfieldPlanOutput(".github/workflows/ci.yml"), "code.go", nil, nil},
		{"manifest pipeline path", greenfieldPlanOutput("ci/build.yml"), "code.go", nil,
			&ghtriage.AgenticConfig{Greenfield: true, PipelinePaths: []string{"ci/"}}},
		{"omitted entry", greenfieldPlanOutput(".env.example"), "code.go", nil, nil},
		{"collides with tracked directory", greenfieldPlanOutput("src"), "code.go", nil, nil},
		{"beneath tracked file", greenfieldPlanOutput("README.md/x.go"), "code.go", nil, nil},
		{"case collision with tracked", greenfieldPlanOutput("readme.md"), "code.go", nil, nil},
		{"case collision among named", greenfieldPlanOutput("A.go", "a.go"), "code.go", nil, nil},
		{"outside allowed prefixes", greenfieldPlanOutput("other/x.go"), "src/new.go",
			func(cfg *ghtriage.GroundingConfig) { cfg.AllowedPrefixes = []string{"src/"} },
			&ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"src/"}}},
		{"manifest prefix without trailing slash does not widen", greenfieldPlanOutput("internal-evil/x.go"), "internal/x.go", nil,
			&ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"internal"}}},
		{"case collision in tracked directory", greenfieldPlanOutput("SRC/new.go"), "code.go", nil, nil},
		{"case collision beneath tracked file", greenfieldPlanOutput("readme.MD/x.go"), "code.go", nil, nil},
		{"case collision in named directories", greenfieldPlanOutput("Foo/a.go", "foo/b.go"), "code.go", nil, nil},
		{"named parent and child", greenfieldPlanOutput("a", "a/b.go"), "code.go", nil, nil},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			dir, commit := greenfieldRepo(t, setup)
			cfg := greenfieldGrounding(dir, commit)
			if row.cfg != nil {
				row.cfg(&cfg)
			}
			manifest := row.manifest
			if manifest == nil {
				manifest = &ghtriage.AgenticConfig{Greenfield: true}
			}
			model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{row.bad, greenfieldPlanOutput(row.good)}}
			f, p := greenfieldPlanned(t, cfg, model, manifest)
			_ = f
			if len(model.inputs) != 2 {
				t.Fatalf("model calls = %d, want the single re-ask", len(model.inputs))
			}
			if !strings.Contains(model.inputs[1].Question, "refused") {
				t.Fatalf("re-ask does not carry the refusal: %q", model.inputs[1].Question)
			}
			if len(p.Source.AllowedPaths) != 1 || p.Source.AllowedPaths[0] != row.good {
				t.Fatalf("contract = %v, want [%s]", p.Source.AllowedPaths, row.good)
			}
		})
	}

	t.Run("second bad answer is a counted validation failure", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, setup)
		f, _ := readyPlannerFixture(t)
		model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput(".env.example")}}
		planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model).
			WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: true}))
		if err := planner.SetGrounding(greenfieldGrounding(dir, commit)); err != nil {
			t.Fatal(err)
		}
		result, err := planner.Tick(f.ctx, f.missionID)
		if err != nil || result.Planned != 0 || len(result.Failures) != 1 || len(model.inputs) != 2 {
			t.Fatalf("result = %+v calls=%d %v", result, len(model.inputs), err)
		}
		c := f.casesByRev[fixtureRevision]
		_, raw, found, err := f.evidenceStore.FindBySubject(f.ctx, ghtriage.KindPlanFailure, string(c.CurrentWorkID)+"#1")
		if err != nil || !found || !strings.Contains(string(raw), `"class":"validation"`) {
			t.Fatalf("failure record %s found=%v err=%v", raw, found, err)
		}
	})

	t.Run("owner exact paths are the contract", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, setup)
		cfg := greenfieldGrounding(dir, commit)
		cfg.AllowedPaths = []string{"src/app.go", "src/app_test.go"}
		model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{validPlannerOutput()}}
		_, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true, AllowedPaths: cfg.AllowedPaths})
		if fmt.Sprint(p.Source.AllowedPaths) != "[src/app.go src/app_test.go]" {
			t.Fatalf("contract = %v, want the owner exact paths", p.Source.AllowedPaths)
		}
		if len(model.inputs) != 1 {
			t.Fatalf("model calls = %d", len(model.inputs))
		}
		question := model.inputs[0].Question
		if strings.Contains(question, `must also contain "allowed_paths"`) {
			t.Fatalf("exact-paths prompt tells the model to name allowed_paths and not to: %q", question)
		}
		if !strings.Contains(question, "src/app.go") || !strings.Contains(question, "do not name your own") {
			t.Fatalf("exact-paths prompt does not name the Owner contract: %q", question)
		}
	})
}

// The model can only stay inside the Owner's prefixes if the question (and
// the single re-ask) names them; a manifest prefix without a trailing slash
// is shown normalised.
func TestGreenfieldPromptNamesAllowedPrefixes(t *testing.T) {
	dir, commit := greenfieldRepo(t, func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# app\n"))
	})
	cfg := greenfieldGrounding(dir, commit)
	cfg.AllowedPrefixes = []string{"zebra/"}
	model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{
		greenfieldPlanOutput("other/x.go"), greenfieldPlanOutput("zebra/x.go")}}
	_, p := greenfieldPlanned(t, cfg, model,
		&ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"zebra"}})
	if len(model.inputs) != 2 {
		t.Fatalf("model calls = %d, want the single re-ask", len(model.inputs))
	}
	if !strings.Contains(model.inputs[0].Question, "zebra/") {
		t.Fatalf("first question does not name the allowed prefix: %q", model.inputs[0].Question)
	}
	if !strings.Contains(model.inputs[1].Question, "refused") ||
		!strings.Contains(model.inputs[1].Question, "zebra/") {
		t.Fatalf("re-ask does not name the allowed prefix: %q", model.inputs[1].Question)
	}
	if fmt.Sprint(p.Source.AllowedPaths) != "[zebra/x.go]" {
		t.Fatalf("contract = %v", p.Source.AllowedPaths)
	}
}

func TestGreenfieldOutgrownRepository(t *testing.T) {
	manyFiles := func(dir string) {
		writeRepoFile(t, dir, "README.md", []byte("# app\n"))
		for i := 0; i < 33; i++ {
			writeRepoFile(t, dir, fmt.Sprintf("src/f%02d.go", i), []byte("package src\n"))
		}
	}
	refused := func(t *testing.T, cfg ghtriage.GroundingConfig) {
		t.Helper()
		f, _ := readyPlannerFixture(t)
		model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{greenfieldPlanOutput("code.go")}}
		planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model).
			WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: true}))
		if err := planner.SetGrounding(cfg); err != nil {
			t.Fatal(err)
		}
		result, err := planner.Tick(f.ctx, f.missionID)
		if err != nil || result.Planned != 0 || len(result.Failures) != 1 ||
			!strings.Contains(result.Failures[0], "repository has outgrown greenfield grounding; declare allowed_prefixes in the manifest") {
			t.Fatalf("result = %+v %v", result, err)
		}
		if len(model.inputs) != 0 {
			t.Fatal("model called for an outgrown repository")
		}
		c := f.casesByRev[fixtureRevision]
		if _, _, found, err := f.evidenceStore.FindBySubject(f.ctx, ghtriage.KindPlanFailure, string(c.CurrentWorkID)+"#1"); err != nil || found {
			t.Fatalf("outgrown refusal counted toward the failure cap: found=%v err=%v", found, err)
		}
	}

	t.Run("33 entries refuses without prefixes", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, manyFiles)
		refused(t, greenfieldGrounding(dir, commit))
	})
	t.Run("contents over the byte budget refuses", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, func(dir string) {
			writeRepoFile(t, dir, "big.txt", []byte(strings.Repeat("x", repoworkspace.MaxContextBytes+1)))
		})
		refused(t, greenfieldGrounding(dir, commit))
	})
	t.Run("smaller context budget refuses", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, func(dir string) {
			writeRepoFile(t, dir, "big.txt", []byte(strings.Repeat("x", 8192)))
		})
		cfg := greenfieldGrounding(dir, commit)
		cfg.ContextBytes = 4096
		refused(t, cfg)
	})
	t.Run("prefix mode takes over when configured", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, manyFiles)
		cfg := greenfieldGrounding(dir, commit)
		cfg.AllowedPrefixes = []string{"src/"}
		cfg.Source.Paths = []string{"README.md"}
		inner := &plannerModel{output: validPlannerOutput()}
		model := &selectingModel{plannerModel: inner, selection: ghtriage.FileSelection{
			ContextFiles: []string{"src/f00.go"}, AllowedPaths: []string{"src/f00.go", "src/new.go"}}}
		f, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"src/"}})
		if model.selCalls != 1 || inner.calls != 1 {
			t.Fatalf("selection calls=%d plan calls=%d", model.selCalls, inner.calls)
		}
		if fmt.Sprint(p.Source.AllowedPaths) != "[src/f00.go src/new.go]" {
			t.Fatalf("contract = %v, want the prefix-mode selection", p.Source.AllowedPaths)
		}
		if snap := storedContext(t, f, p); snap.Schema != repoworkspace.Schema {
			t.Fatalf("fallback context schema = %s, want v1", snap.Schema)
		}
	})
	t.Run("manifest prefix without trailing slash takes over normalised", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, manyFiles)
		cfg := greenfieldGrounding(dir, commit)
		cfg.Source.Paths = []string{"README.md"}
		inner := &plannerModel{output: validPlannerOutput()}
		model := &selectingModel{plannerModel: inner, selection: ghtriage.FileSelection{
			ContextFiles: []string{"src/f00.go"}, AllowedPaths: []string{"src/f00.go", "src/new.go"}}}
		_, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"src"}})
		if fmt.Sprint(model.selInput.AllowedPrefixes) != "[src/]" {
			t.Fatalf("selection prefixes = %v, want normalised [src/]", model.selInput.AllowedPrefixes)
		}
		if fmt.Sprint(p.Source.AllowedPaths) != "[src/f00.go src/new.go]" {
			t.Fatalf("contract = %v, want the prefix-mode selection", p.Source.AllowedPaths)
		}
	})
	t.Run("malformed manifest prefix refuses the fallback", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, manyFiles)
		cfg := greenfieldGrounding(dir, commit)
		cfg.Source.Paths = []string{"README.md"}
		f, _ := readyPlannerFixture(t)
		inner := &plannerModel{output: validPlannerOutput()}
		model := &selectingModel{plannerModel: inner, selection: ghtriage.FileSelection{
			ContextFiles: []string{"src/f00.go"}, AllowedPaths: []string{"src/f00.go"}}}
		planner := ghtriage.NewPlanner(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, model).
			WithManifestResolver(greenfieldResolver(&ghtriage.AgenticConfig{Greenfield: true, AllowedPrefixes: []string{"../evil"}}))
		if err := planner.SetGrounding(cfg); err != nil {
			t.Fatal(err)
		}
		result, err := planner.Tick(f.ctx, f.missionID)
		if err != nil || result.Planned != 0 || len(result.Failures) != 1 ||
			!strings.Contains(result.Failures[0], "manifest allowed_prefixes") {
			t.Fatalf("result = %+v %v", result, err)
		}
		if model.selCalls != 0 || inner.calls != 0 {
			t.Fatalf("model called with a malformed manifest prefix: selection=%d plan=%d", model.selCalls, inner.calls)
		}
	})
	t.Run("exact mode takes over when configured", func(t *testing.T) {
		dir, commit := greenfieldRepo(t, manyFiles)
		cfg := greenfieldGrounding(dir, commit)
		cfg.AllowedPaths = []string{"src/f00.go"}
		cfg.Source.Paths = []string{"README.md"}
		model := &sequencedPlanModel{outputs: []ghtriage.PlanOutput{validPlannerOutput()}}
		f, p := greenfieldPlanned(t, cfg, model, &ghtriage.AgenticConfig{Greenfield: true, AllowedPaths: cfg.AllowedPaths})
		if fmt.Sprint(p.Source.AllowedPaths) != "[src/f00.go]" {
			t.Fatalf("contract = %v, want the exact paths", p.Source.AllowedPaths)
		}
		if snap := storedContext(t, f, p); snap.Schema != repoworkspace.Schema {
			t.Fatalf("fallback context schema = %s, want v1", snap.Schema)
		}
	})
}

// greenfieldPublicationOps is publicationOps plus the push provider:
// greenfield work always publishes by git push, never the per-file API.
func greenfieldPublicationOps(t *testing.T, f *driverFixture) (*operations.Service, *publicationProvider, *publicationProvider) {
	t.Helper()
	if _, err := f.store.DB().ExecContext(f.ctx, `INSERT INTO policy_sets(policy_set_id,version,module_name,module,policy_hash,capabilities_hash,active,created_at) VALUES ('publication_policy',1,'fixture','package fixture','publication-v1','publication-caps',1,?)`, f.clock.Now().Format("2006-01-02T15:04:05Z07:00")); err != nil {
		t.Fatal(err)
	}
	b := &publicationProvider{name: ghpublish.PushBranchProviderName, cap: "github.repo.publish"}
	pr := &publicationProvider{name: ghpublish.PRProviderName, cap: "github.pr.create"}
	return operations.New(f.store, f.clock, f.execSvc, publicationPolicy{}, resources.New(f.store, f.clock), approvals.New(f.store, f.clock), "publication_collective", b, pr), b, pr
}
