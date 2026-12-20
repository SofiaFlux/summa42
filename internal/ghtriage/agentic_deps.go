package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const KindDependencyGate = "implementation.dependency_gate.v1"

// DependencyPacketEntry records one new or major-upgraded dependency held for Owner review.
type DependencyPacketEntry struct {
	Ecosystem            string    `json:"ecosystem"`
	Name                 string    `json:"name"`
	Version              string    `json:"version"`
	PreviousVersion      string    `json:"previous_version,omitempty"`
	ChangeKind           string    `json:"change_kind"`
	ManifestPath         string    `json:"manifest_path"`
	UsedFor              string    `json:"used_for"`
	Licence              string    `json:"licence"`
	LicenceNote          string    `json:"licence_note,omitempty"`
	KnownVulnerabilities string    `json:"known_vulnerabilities"`
	FetchURL             string    `json:"fetch_url,omitempty"`
	FetchSHA256          string    `json:"fetch_sha256,omitempty"`
	PacketID             domain.ID `json:"packet_id,omitempty"`
}

// DependencyGateRecord persists why an implementation candidate was held for new dependencies,
// or which Owner-signed decisions released it (ReleasedBy, F24a).
type DependencyGateRecord struct {
	Schema       string                  `json:"schema"`
	CaseID       domain.ID               `json:"case_id"`
	WorkID       domain.ID               `json:"work_id"`
	TaskID       domain.ID               `json:"task_id"`
	AttemptID    domain.ID               `json:"attempt_id"`
	BaseSHA      string                  `json:"base_sha"`
	CandidateSHA string                  `json:"candidate_sha"`
	Dependencies []DependencyPacketEntry `json:"dependencies"`
	ReleasedBy   []domain.ID             `json:"released_by,omitempty"`
	CreatedAt    time.Time               `json:"created_at"`
}

// exactDependencyVersion returns the exact version an exact pin names,
// stripping a leading ==, = or v (F24a re-review m1): deps.dev keys versions
// by the bare version, so a pinned pypi "==6.0.1" in the URL 404s and the
// packet loses licence/vulnerability data. Go keeps its canonical v, which
// is part of the version deps.dev knows. A range, wildcard or empty spec
// names no exact version and reports ok false.
func exactDependencyVersion(ecosystem, spec string) (string, bool) {
	v := strings.TrimSpace(spec)
	for _, prefix := range []string{"==", "="} {
		if strings.HasPrefix(v, prefix) {
			v = strings.TrimSpace(strings.TrimPrefix(v, prefix))
			break
		}
	}
	if ecosystem != "go" {
		v = strings.TrimPrefix(v, "v")
	}
	if !exactVersionRE.MatchString(v) {
		return "", false
	}
	return v, true
}

var exactVersionRE = regexp.MustCompile(`^v?\d+(\.\d+)*([-+][0-9A-Za-z.+-]*)?$`)

func dependencyMetadataURL(dep repoworkspace.DependencyChange) string {
	switch dep.Ecosystem {
	case "go", "pypi", "npm", "cargo", "nuget", "maven":
		if version, ok := exactDependencyVersion(dep.Ecosystem, dep.Version); ok {
			return fmt.Sprintf("https://api.deps.dev/v3/systems/%s/packages/%s/versions/%s",
				url.PathEscape(dep.Ecosystem), url.PathEscape(dep.Name), url.PathEscape(version))
		}
	}
	return fmt.Sprintf("https://api.deps.dev/v3/systems/%s/packages/%s",
		url.PathEscape(dep.Ecosystem), url.PathEscape(dep.Name))
}

func (i *Implementer) enrichDependencyViaFetch(ctx context.Context, attemptID domain.ID, dep repoworkspace.DependencyChange) DependencyPacketEntry {
	entry := DependencyPacketEntry{
		Ecosystem:            dep.Ecosystem,
		Name:                 dep.Name,
		Version:              dep.Version,
		PreviousVersion:      dep.PreviousVersion,
		ChangeKind:           dep.ChangeKind,
		ManifestPath:         dep.ManifestPath,
		UsedFor:              dep.UsedFor,
		Licence:              "unknown",
		KnownVulnerabilities: "unknown",
	}
	if i.agentic == nil || i.agentic.Fetch == nil || i.agentic.UsageSink == nil {
		entry.LicenceNote = "could not be fetched (mediated fetch is not configured)"
		return entry
	}
	fetchCfg := *i.agentic.Fetch
	if fetchCfg.EvidenceRecorder == nil {
		if rec, ok := i.agentic.UsageSink.(teb.FetchEvidenceRecorder); ok {
			fetchCfg.EvidenceRecorder = rec
		}
	}
	targetURL := dependencyMetadataURL(dep)
	entry.FetchURL = targetURL

	ev, body, err := teb.MediatedFetchURL(ctx, attemptID, i.agentic.CostControl, i.agentic.UsageSink, fetchCfg, targetURL)
	if err != nil {
		entry.LicenceNote = fmt.Sprintf("could not be fetched via /s42/fetch: %v", err)
		return entry
	}
	entry.FetchSHA256 = ev.SHA256

	var payload struct {
		License    string   `json:"license"`
		Licenses   []string `json:"licenses"`
		Advisories []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
		} `json:"advisories"`
		AdvisoryKeys []struct {
			ID string `json:"id"`
		} `json:"advisoryKeys"`
	}
	if jErr := json.Unmarshal(body, &payload); jErr != nil {
		entry.LicenceNote = fmt.Sprintf("could not be fetched cleanly (invalid metadata JSON: %v)", jErr)
		return entry
	}
	if len(payload.Licenses) > 0 && strings.TrimSpace(payload.Licenses[0]) != "" {
		entry.Licence = strings.Join(payload.Licenses, ", ")
	} else if strings.TrimSpace(payload.License) != "" {
		entry.Licence = strings.TrimSpace(payload.License)
	} else {
		entry.LicenceNote = "could not be fetched (upstream metadata contained no licence field)"
	}

	var advs []string
	for _, a := range payload.Advisories {
		if a.ID != "" {
			advs = append(advs, a.ID)
		}
	}
	for _, a := range payload.AdvisoryKeys {
		if a.ID != "" {
			advs = append(advs, a.ID)
		}
	}
	if len(advs) > 0 {
		entry.KnownVulnerabilities = strings.Join(advs, ", ")
	} else if entry.Licence != "unknown" {
		entry.KnownVulnerabilities = "none reported"
	}
	return entry
}

// enforceDependencyGate holds a candidate that adds a dependency or crosses a
// major version, unless the newest Owner-signed decision for the change's
// (repository, ecosystem, canonical name, major) tuple is APPROVED (F24a).
// A decision that does not verify fails the gate: the error returns to
// finalize, which fails the Attempt, and the candidate is neither validated
// nor recorded. With no attention service the gate cannot consult decisions
// and holds as before, without packets.
func (i *Implementer) enforceDependencyGate(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	attempt domain.Attempt,
	repository, boxRepo, baseSHA string,
	collected repoworkspace.CollectBundleResult,
) (res ImplementationResult, held bool, err error) {
	changes, err := repoworkspace.AnalyzeDependencyChanges(ctx, boxRepo, baseSHA, collected.Candidate.CandidateSHA)
	if err != nil || len(changes) == 0 {
		return ImplementationResult{}, false, err
	}
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return ImplementationResult{}, true, fmt.Errorf("dependency gate: repository is required to scope Owner approvals")
	}

	// Consult Owner-signed decisions before enriching or holding: a change
	// is released only by a verified APPROVED major-scope decision for this
	// repository and major. Candidate-scope decisions never release a run.
	type approvalKey struct {
		name  string
		scope string
		major int
	}
	keys := make([]approvalKey, len(changes))
	released := make([]bool, len(changes))
	var releasedBy []domain.ID
	for idx, ch := range changes {
		name, scope, major, ok := repoworkspace.DependencyApprovalKey(ch)
		keys[idx] = approvalKey{name: name, scope: scope, major: major}
		if !ok || i.attention == nil {
			continue
		}
		decision, decisionID, found, dErr := i.attention.NewestDependencyDecision(ctx, i.evidence, repository, ch.Ecosystem, name, major)
		if dErr != nil {
			return ImplementationResult{}, true, fmt.Errorf("dependency gate: %w", dErr)
		}
		if found && decision.Decision == attention.StatusApproved {
			released[idx] = true
			releasedBy = append(releasedBy, decisionID)
		}
	}

	entries := make([]DependencyPacketEntry, 0, len(changes))
	for _, ch := range changes {
		entries = append(entries, i.enrichDependencyViaFetch(ctx, attempt.ID, ch))
	}

	gateRec := DependencyGateRecord{
		Schema:       KindDependencyGate,
		CaseID:       c.ID,
		WorkID:       c.CurrentWorkID,
		TaskID:       task.ID,
		AttemptID:    attempt.ID,
		BaseSHA:      baseSHA,
		CandidateSHA: collected.Candidate.CandidateSHA,
		Dependencies: entries,
		ReleasedBy:   releasedBy,
		CreatedAt:    time.Now().UTC(),
	}
	rawGate, err := json.Marshal(gateRec)
	if err != nil {
		return ImplementationResult{}, true, err
	}
	gateObj, err := i.evidence.Put(ctx, bytes.NewReader(rawGate), evidence.Metadata{
		Kind:      KindDependencyGate,
		Subject:   string(attempt.ID),
		MediaType: "application/json",
	})
	if err != nil {
		return ImplementationResult{}, true, err
	}

	if len(releasedBy) == len(changes) {
		// Every change is released by an Owner-signed decision the gate
		// record cites: no packets, and validation proceeds.
		return ImplementationResult{}, false, nil
	}

	var packetIDs []domain.ID
	heldCount := 0
	if i.attention != nil {
		for idx, dep := range entries {
			if released[idx] {
				continue
			}
			heldCount++
			summary := fmt.Sprintf("New %s dependency %s@%s (%s) in %s; licence: %s; vulnerabilities: %s; used for: %s",
				dep.Ecosystem, dep.Name, dep.Version, dep.ChangeKind, dep.ManifestPath, dep.Licence, dep.KnownVulnerabilities, dep.UsedFor)
			if dep.LicenceNote != "" {
				summary += " (" + dep.LicenceNote + ")"
			}
			pkt, pErr := i.attention.SubmitDecisionGroup(ctx, attention.SubmitGroupRequest{
				Title:                   fmt.Sprintf("Approve new %s dependency %s@%s", dep.Ecosystem, dep.Name, dep.Version),
				Category:                attention.CategoryExposureThreshold,
				Urgency:                 attention.UrgencyHigh,
				EstimatedAttentionUnits: 5,
				Summary:                 summary,
				EvidenceIDs:             []domain.ID{gateObj.ID},
				SubDecisions: []attention.SubDecision{{
					ID:        domain.ID(fmt.Sprintf("dep-%d", idx+1)),
					Type:      "NEW_DEPENDENCY",
					Summary:   summary,
					RiskScore: 70,
				}},
				ProposedAction: attention.ProposedAction{
					ActionType: "APPROVE_DEPENDENCY",
					Parameters: map[string]any{
						"case_id":               c.ID,
						"repository":            repository,
						"ecosystem":             dep.Ecosystem,
						"name":                  dep.Name,
						"canonical_name":        keys[idx].name,
						"version":               dep.Version,
						"previous_version":      dep.PreviousVersion,
						"change_kind":           dep.ChangeKind,
						"manifest_path":         dep.ManifestPath,
						"licence":               dep.Licence,
						"licence_note":          dep.LicenceNote,
						"known_vulnerabilities": dep.KnownVulnerabilities,
						"used_for":              dep.UsedFor,
						"approval_scope":        keys[idx].scope,
						"approval_major":        keys[idx].major,
						"hold_evidence_id":      string(gateObj.ID),
					},
				},
			})
			if pErr != nil {
				return ImplementationResult{}, true, pErr
			}
			entries[idx].PacketID = pkt.PacketID
			packetIDs = append(packetIDs, pkt.PacketID)
		}
	} else {
		heldCount = len(changes) - len(releasedBy)
	}

	if fErr := i.exec.FailAttempt(ctx, attempt.ID, domain.FailureExecution, "implementation:dependency-gate", nil); fErr != nil {
		return ImplementationResult{}, true, fErr
	}
	reason := fmt.Sprintf("implementation-held:new-dependency (%d new dependency packets)", heldCount)
	if _, aErr := i.cases.Assess(ctx, workflowcase.AssessmentRequest{
		CaseID:                c.ID,
		WorkID:                c.CurrentWorkID,
		RemainingBudget:       c.RemainingBudget,
		RequireLatestRevision: true,
		Assessment: workflow.Assessment{
			Verdict:     workflow.Unknown,
			Reason:      reason,
			EvidenceIDs: []string{string(gateObj.ID)},
		},
	}); aErr != nil {
		return ImplementationResult{}, true, aErr
	}

	return ImplementationResult{
		Held:              true,
		HeldReason:        reason,
		EvidenceID:        gateObj.ID,
		DependencyPackets: packetIDs,
	}, true, nil
}
