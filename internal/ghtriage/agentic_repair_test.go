package ghtriage_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/teb"
)

// agenticRequiredConfig is the required-mode agentic config the F63 tests
// hand to Prepare, with the mock docker capturing the mounted plan file.
func agenticRequiredConfig(mockDocker string, allowedPaths []string) ghtriage.AgenticConfig {
	return ghtriage.AgenticConfig{
		ProviderRoutes: testProviderRoutes(),
		Mode:           "required",
		DockerBinary:   mockDocker,
		Image:          "ghcr.io/sofiaflux/sandbox@sha256:" + strings.Repeat("c", 64),
		Entrypoint:     "/usr/local/bin/s42-entrypoint",
		CostControl:    "PREPAID_QUOTA",
		Model:          "claude-sonnet-4-5",
		AllowedPaths:   allowedPaths,
		Limits:         teb.ResourceLimits{PIDs: 64, MemoryBytes: 256 << 20, CPUs: 0.5, TmpfsBytes: 64 << 20},
		UsageSink:      &nopUsageSink{},
		WatchInterval:  100 * time.Millisecond,
		ResolveWriteArgs: func(model string, inspectOK, egressOK bool) ([]string, error) {
			if !inspectOK || !egressOK {
				return nil, errors.New("not verified")
			}
			return []string{"-p", "--model", model, "--dangerously-skip-permissions"}, nil
		},
	}
}

// TestAgenticRepairReceivesPriorReviews (F63): after a chunked code review
// REVISE, the agentic repair Attempt's mounted plan file holds both chunk
// reasons in full, beside the accepted plan and the untrusted-data note.
// Before F63 the mount held only the plan, so the repair started blind.
func TestAgenticRepairReceivesPriorReviews(t *testing.T) {
	f, cfg, id, agentic := chunkedFixture(t)
	giveSteps(t, f, id, 20)
	reasonOne := "first chunk reason in full: the save path still drops the error from Flush, and no test covers a partial write"
	reasonTwo := "second chunk reason in full: the retry loop reuses the closed file handle after the first failure"
	m := &scriptedChunkModel{
		chunks: []ghtriage.PlanReviewOutput{
			{Verdict: "REVISE", Reason: reasonOne},
			{Verdict: "REVISE", Reason: reasonTwo},
		},
		errOnChunk: -1,
	}
	r := ghtriage.NewCodeReviewer(f.cases, f.execSvc, f.verifSvc, f.evidenceStore, m).
		WithAgentic(agentic).WithMaxRepairs(2)
	got, err := r.Review(f.ctx, id, cfg.Source.LocalPath)
	if err != nil || got.Record == nil || got.Record.Verdict != "REVISE" {
		t.Fatalf("%+v %v", got, err)
	}

	tmp := t.TempDir()
	dockerLog := filepath.Join(tmp, "agent-repair.log")
	mockDocker := writeAgenticMockDocker(t, tmp, strings.Repeat("c", 64), dockerLog, cfg.Source.Commit, "code.go")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")
	model := &implementationModel{}
	impl := newImplementer(t, f, model).WithAgentic(agenticRequiredConfig(mockDocker, cfg.AllowedPaths))
	res, err := impl.Prepare(f.ctx, id, cfg.Source.LocalPath, t.TempDir())
	if err != nil || res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("agentic repair Prepare: %+v %v", res, err)
	}
	if model.calls.Load() != 0 {
		t.Fatalf("JSON implementation model called %d times in required agentic mode", model.calls.Load())
	}

	mounted, err := os.ReadFile(dockerLog + ".plan")
	if err != nil {
		t.Fatalf("mounted plan file was not captured: %v", err)
	}
	var doc struct {
		Plan         json.RawMessage        `json:"plan"`
		Note         string                 `json:"note"`
		PriorReviews []ghtriage.PriorReview `json:"prior_reviews"`
	}
	if err := json.Unmarshal(mounted, &doc); err != nil {
		t.Fatalf("mounted plan file is not the F63 document: %v\n%s", err, mounted)
	}
	if doc.Note != ghtriage.PriorReviewsNote {
		t.Fatalf("note = %q, want PriorReviewsNote", doc.Note)
	}
	if len(doc.PriorReviews) != 2 {
		t.Fatalf("prior_reviews = %+v, want both chunk reasons", doc.PriorReviews)
	}
	for i, want := range []string{reasonOne, reasonTwo} {
		if doc.PriorReviews[i].Stage != ghtriage.RepairOfCodeReview ||
			!strings.Contains(doc.PriorReviews[i].Reason, want) {
			t.Fatalf("prior_reviews[%d] = %+v, want stage %q and reason holding %q in full",
				i, doc.PriorReviews[i], ghtriage.RepairOfCodeReview, want)
		}
		if !strings.Contains(string(mounted), want) {
			t.Fatalf("mounted file does not hold %q in full", want)
		}
	}
	var plan ghtriage.Plan
	if err := json.Unmarshal(doc.Plan, &plan); err != nil {
		t.Fatalf("plan member does not decode as a Plan: %v", err)
	}
	canonical, err := plan.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSpace(doc.Plan), bytes.TrimSpace(canonical)) {
		t.Fatalf("plan member is not the canonical plan:\n%s\nwant:\n%s", doc.Plan, canonical)
	}
}

// TestAgenticFirstAttemptPlanFileUnchanged (F63): without prior reviews the
// mounted bytes are the canonical plan, exactly as before F63.
func TestAgenticFirstAttemptPlanFileUnchanged(t *testing.T) {
	f, cfg, caseID := readyImplementation(t)
	tmp := t.TempDir()
	dockerLog := filepath.Join(tmp, "agent-first.log")
	mockDocker := writeAgenticMockDocker(t, tmp, strings.Repeat("c", 64), dockerLog, cfg.Source.Commit, "code.go")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-secret")
	impl := newImplementer(t, f, &implementationModel{}).WithAgentic(agenticRequiredConfig(mockDocker, cfg.AllowedPaths))
	res, err := impl.Prepare(f.ctx, caseID, cfg.Source.LocalPath, t.TempDir())
	if err != nil || res.Record == nil || !res.Record.AllPassed {
		t.Fatalf("agentic Prepare: %+v %v", res, err)
	}
	mounted, err := os.ReadFile(dockerLog + ".plan")
	if err != nil {
		t.Fatalf("mounted plan file was not captured: %v", err)
	}
	if strings.Contains(string(mounted), "prior_reviews") {
		t.Fatalf("first attempt plan file carries prior_reviews:\n%s", mounted)
	}
	var plan ghtriage.Plan
	if err := json.Unmarshal(mounted, &plan); err != nil {
		t.Fatalf("mounted file does not decode as a Plan: %v\n%s", err, mounted)
	}
	canonical, err := plan.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mounted, canonical) {
		t.Fatalf("mounted bytes are not the canonical plan:\n%s\nwant:\n%s", mounted, canonical)
	}
}
