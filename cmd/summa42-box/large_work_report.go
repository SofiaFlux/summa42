package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/casereport"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
)

// largeWorkReport is the shadow calibration view (F58a Part 1): each
// case's estimate next to structured facts that already exist. It
// labels nothing and matches no error text; whether a case was large
// in fact is the calibration note's call, approved by the Owner.
type largeWorkReport struct {
	MissionID string             `json:"mission_id"`
	Mode      string             `json:"mode"`
	Estimates int                `json:"estimates"`
	Gaps      int                `json:"gaps"`
	Cases     []largeWorkCaseRow `json:"cases"`
	Notes     []string           `json:"notes"`
}

type largeWorkCaseRow struct {
	CaseID   string                   `json:"case_id"`
	Object   string                   `json:"object"`
	Revision string                   `json:"revision"`
	Gap      bool                     `json:"gap"`
	Estimate *ghtriage.EstimateRecord `json:"estimate"`
	Facts    largeWorkCaseFacts       `json:"facts"`
}

type largeWorkCaseFacts struct {
	State                string   `json:"state"`
	Phase                string   `json:"phase,omitempty"`
	LastAssessmentReason string   `json:"last_assessment_reason,omitempty"`
	PlanFailure          bool     `json:"plan_failure"`
	StageFailure         bool     `json:"stage_failure"`
	DependencyGate       bool     `json:"dependency_gate"`
	CollectionOversized  *bool    `json:"collection_oversized"`
	PlanReviewVerdicts   []string `json:"plan_review_verdicts"`
	ModelCalls           int      `json:"model_calls"`
	InputTokens          int64    `json:"input_tokens"`
	OutputTokens         int64    `json:"output_tokens"`
}

// evidenceByCase decodes every record of one kind that carries a
// case_id, grouped by case. The scan is bounded and fails closed past
// the bound rather than reporting a partial view as complete.
func evidenceByCase[T any](ctx context.Context, box *summa42runtime.Box, kind string, caseIDOf func(T) string) (map[string][]T, error) {
	const maxRecords = 100_000
	rows, err := box.Store.DB().QueryContext(ctx,
		`SELECT evidence_id FROM evidence_objects WHERE kind = ? ORDER BY created_at, evidence_id LIMIT ?`,
		kind, maxRecords+1)
	if err != nil {
		return nil, fmt.Errorf("list %s evidence: %w", kind, err)
	}
	defer rows.Close()
	var ids []domain.ID
	for rows.Next() {
		var id domain.ID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > maxRecords {
		return nil, fmt.Errorf("more than %d %s records; refusing a partial report", maxRecords, kind)
	}
	out := map[string][]T{}
	for _, id := range ids {
		_, raw, err := box.Evidence.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		var record T
		if err := json.Unmarshal(raw, &record); err != nil {
			continue // a record that does not decode carries no case fact
		}
		if caseID := caseIDOf(record); caseID != "" {
			out[caseID] = append(out[caseID], record)
		}
	}
	return out, nil
}

func runLargeWorkReport(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	var mission string
	flags := flag.NewFlagSet("large-work-report", flag.ContinueOnError)
	flags.StringVar(&mission, "mission", "", "mission ID whose shadow estimates are reported")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(mission) == "" || flags.NArg() != 0 {
		return errors.New("large-work-report requires --mission and no positional arguments")
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHTriageDriverBox(ctx, summa42runtime.Config{
		StatePath: cfg.DatabasePath, EvidencePath: cfg.EvidencePath,
		CollectiveID: cfg.CollectiveID, OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine: material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()

	cases := box.WorkflowCases()
	missionID := domain.ID(strings.TrimSpace(mission))
	missionCases, err := cases.ListBySource(ctx, missionID, ghtriage.SourceGitHub)
	if err != nil {
		return err
	}
	type caseRecord struct {
		CaseID string `json:"case_id"`
	}
	estimates, err := evidenceByCase(ctx, box, ghtriage.KindPlanEstimate,
		func(r ghtriage.EstimateRecord) string { return string(r.CaseID) })
	if err != nil {
		return err
	}
	planFailures, err := evidenceByCase(ctx, box, ghtriage.KindPlanFailure,
		func(r caseRecord) string { return r.CaseID })
	if err != nil {
		return err
	}
	stageFailures, err := evidenceByCase(ctx, box, ghtriage.KindStageFailure,
		func(r caseRecord) string { return r.CaseID })
	if err != nil {
		return err
	}
	dependencyGates, err := evidenceByCase(ctx, box, ghtriage.KindDependencyGate,
		func(r caseRecord) string { return r.CaseID })
	if err != nil {
		return err
	}
	planReviews, err := evidenceByCase(ctx, box, ghtriage.KindPlanReview,
		func(r ghtriage.PlanReviewRecord) string { return string(r.CaseID) })
	if err != nil {
		return err
	}
	implementations, err := evidenceByCase(ctx, box, ghtriage.KindImplementation,
		func(r ghtriage.ImplementationRecord) string { return string(r.CaseID) })
	if err != nil {
		return err
	}

	report := largeWorkReport{
		MissionID: string(missionID), Mode: "shadow", Cases: []largeWorkCaseRow{},
		Notes: []string{
			"Shadow mode: estimates hold nothing and label nothing. A case without an estimate record is a gap and counts against the exit criteria.",
			"collection_oversized is derived from the implementation record's changed paths against the export path limit; the collection byte measure is not persisted, so a byte-only oversized collection reads false, and no implementation record reads null.",
		},
	}
	for _, c := range missionCases {
		caseReport, err := casereport.BuildWithEvidence(ctx, box.Store, cases, box.Evidence, c.ID, time.Now())
		if err != nil {
			return err
		}
		row := largeWorkCaseRow{
			CaseID: string(c.ID), Object: c.ObjectID, Revision: c.RevisionID, Gap: true,
			Facts: largeWorkCaseFacts{
				State: caseReport.State, Phase: caseReport.Phase,
				PlanFailure:        len(planFailures[string(c.ID)]) > 0,
				StageFailure:       len(stageFailures[string(c.ID)]) > 0,
				DependencyGate:     len(dependencyGates[string(c.ID)]) > 0,
				PlanReviewVerdicts: []string{},
				ModelCalls:         caseReport.ModelTotal.Calls,
				InputTokens:        caseReport.ModelTotal.InputTokens,
				OutputTokens:       caseReport.ModelTotal.OutputTokens,
			},
		}
		if stages := caseReport.Stages; len(stages) > 0 {
			row.Facts.LastAssessmentReason = stages[len(stages)-1].Reason
		}
		for _, review := range planReviews[string(c.ID)] {
			row.Facts.PlanReviewVerdicts = append(row.Facts.PlanReviewVerdicts, review.Verdict)
		}
		if records := implementations[string(c.ID)]; len(records) > 0 {
			oversized := len(records[len(records)-1].ChangedPaths) > repoworkspace.MaxExportPaths
			row.Facts.CollectionOversized = &oversized
		}
		if records := estimates[string(c.ID)]; len(records) > 0 {
			latest := records[len(records)-1]
			row.Estimate = &latest
			row.Gap = false
			report.Estimates++
		} else {
			report.Gaps++
		}
		report.Cases = append(report.Cases, row)
	}
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		return fmt.Errorf("encode large-work report: %w", err)
	}
	return nil
}
