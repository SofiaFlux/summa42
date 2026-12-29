package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/evidence"
)

// TestLargeWorkReportThroughCmd (F58a Part 1): through cmd/summa42-box,
// the report lists each estimate with the case facts, and a case without
// a record as a gap.
func TestLargeWorkReportThroughCmd(t *testing.T) {
	config := initializedCollective(t)
	f := newTriageDriverFixture(t, config)
	estimated := f.addCaseWithAnUnreplayableTriage(t, "o/r#42", "2026-09-28T10:00:00Z")
	gap := f.addCaseWithAnUnreplayableTriage(t, "o/r#43", "2026-09-28T11:00:00Z")
	record := `{"schema":"large_work.estimate.v1","estimator_version":"1","mode":"shadow","case_id":"` +
		string(estimated) + `","work_id":"work-1","revision":"2026-09-28T10:00:00Z","repository":"o/r",` +
		`"commit":"0000000000000000000000000000000000000000","scope_hash":"abc","verdict":"large",` +
		`"signals":{"scope_files":3},"reasons":[{"signal":"named_outside_scope","value":1,"threshold":0}]}`
	if _, err := f.evidence.Put(context.Background(), strings.NewReader(record), evidence.Metadata{
		MediaType: "application/json", Kind: "github.issue.plan.estimate", Subject: "work-1",
	}); err != nil {
		t.Fatal(err)
	}
	f.Close()

	command, ok := subcommands["large-work-report"]
	if !ok {
		t.Fatal("large-work-report subcommand is not registered")
	}
	readStdout := captureStdout(t)
	if err := command(context.Background(), []string{"--mission", string(f.mission)}); err != nil {
		t.Fatal(err)
	}
	var report struct {
		MissionID string `json:"mission_id"`
		Mode      string `json:"mode"`
		Estimates int    `json:"estimates"`
		Gaps      int    `json:"gaps"`
		Cases     []struct {
			CaseID   string `json:"case_id"`
			Gap      bool   `json:"gap"`
			Estimate *struct {
				Verdict string `json:"verdict"`
			} `json:"estimate"`
			Facts struct {
				State string `json:"state"`
			} `json:"facts"`
		} `json:"cases"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(readStdout())), &report); err != nil {
		t.Fatal(err)
	}
	if report.MissionID != string(f.mission) || report.Mode != "shadow" || report.Estimates != 1 || report.Gaps != 1 {
		t.Fatalf("report header = %+v, want shadow with 1 estimate and 1 gap", report)
	}
	byCase := map[string]int{}
	for i, c := range report.Cases {
		byCase[c.CaseID] = i
	}
	est, ok := byCase[string(estimated)]
	if !ok || report.Cases[est].Gap || report.Cases[est].Estimate == nil || report.Cases[est].Estimate.Verdict != "large" {
		t.Fatalf("estimated case row = %+v", report.Cases)
	}
	gapRow, ok := byCase[string(gap)]
	if !ok || !report.Cases[gapRow].Gap || report.Cases[gapRow].Estimate != nil {
		t.Fatalf("gap case row = %+v, want gap without estimate", report.Cases)
	}
}
