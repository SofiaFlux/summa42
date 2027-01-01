package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/casereport"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage"
	"github.com/SofiaFlux/summa42/internal/localconfig"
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

// latestEstimatesByCase reads the estimate records through their
// subject links and keeps, per case, the latest one: the first record
// for a work ID sits under the work ID, later different records under
// "<workID>#<n>" (F58a review B2), so within a work ID the highest
// number is the latest even when creation timestamps tie. Across work
// IDs the newest by creation time wins. A record that does not decode
// counts as no record (a gap), never as a report failure. The scan is
// bounded and fails closed past the bound, like evidenceByCase.
func latestEstimatesByCase(ctx context.Context, box *summa42runtime.Box) (map[string]ghtriage.EstimateRecord, error) {
	const maxRecords = 100_000
	rows, err := box.Store.DB().QueryContext(ctx,
		`SELECT s.subject_id, o.evidence_id, o.created_at
		 FROM evidence_subjects s
		 JOIN evidence_objects o ON o.evidence_id = s.evidence_id
		 WHERE s.kind = ?
		 ORDER BY o.created_at, o.evidence_id LIMIT ?`,
		ghtriage.KindPlanEstimate, maxRecords+1)
	if err != nil {
		return nil, fmt.Errorf("list %s evidence: %w", ghtriage.KindPlanEstimate, err)
	}
	defer rows.Close()
	type linked struct {
		subject   string
		id        domain.ID
		createdAt string
	}
	var links []linked
	for rows.Next() {
		var link linked
		if err := rows.Scan(&link.subject, &link.id, &link.createdAt); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(links) > maxRecords {
		return nil, fmt.Errorf("more than %d %s records; refusing a partial report", maxRecords, ghtriage.KindPlanEstimate)
	}
	type candidate struct {
		record    ghtriage.EstimateRecord
		createdAt time.Time
		workID    string
		n         int
	}
	best := map[string]candidate{}
	for _, link := range links {
		_, raw, err := box.Evidence.Get(ctx, link.id)
		if err != nil {
			return nil, err
		}
		var record ghtriage.EstimateRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			continue // undecodable: a gap, not a report failure
		}
		if record.CaseID == "" ||
			(record.Verdict != "small" && record.Verdict != "large" && record.Verdict != "unknown") {
			continue
		}
		n := 1
		if hash := strings.LastIndex(link.subject, "#"); hash >= 0 {
			if parsed, err := strconv.Atoi(link.subject[hash+1:]); err == nil && parsed > 1 {
				n = parsed
			}
		}
		createdAt, err := time.Parse(time.RFC3339Nano, link.createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse estimate created_at %q: %w", link.createdAt, err)
		}
		caseID := string(record.CaseID)
		current, ok := best[caseID]
		newer := !ok || createdAt.After(current.createdAt) ||
			(createdAt.Equal(current.createdAt) && string(record.WorkID) == current.workID && n > current.n)
		if newer {
			best[caseID] = candidate{record: record, createdAt: createdAt, workID: string(record.WorkID), n: n}
		}
	}
	out := map[string]ghtriage.EstimateRecord{}
	for caseID, c := range best {
		out[caseID] = c.record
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
	missionCases, err := cases.ListBySource(ctx, missionID, "", ghtriage.SourceGitHub)
	if err != nil {
		return err
	}
	type caseRecord struct {
		CaseID string `json:"case_id"`
	}
	estimates, err := latestEstimatesByCase(ctx, box)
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
	report := largeWorkReport{
		MissionID: string(missionID), Mode: "shadow", Cases: []largeWorkCaseRow{},
		Notes: []string{
			"Shadow mode: estimates hold nothing and label nothing. A case without an estimate record is a gap and counts against the exit criteria.",
			"collection_oversized reads null: the collection Oversized flag is not persisted, and it cannot be derived from the implementation record, whose changed paths already passed the 64-path plan review cap, so a derived value could never be true.",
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
		// CollectionOversized stays nil (null in JSON): see the notes.
		if latest, ok := estimates[string(c.ID)]; ok {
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
