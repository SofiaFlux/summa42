package ghtriage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const KindDependencyGate = "implementation.dependency_gate.v1"

// KindDependencyHoldBundle is the stored bundle of a held candidate (F24b):
// the exact candidate the Owner is asked about, kept in evidence so an
// approval resumes it instead of re-running a sandbox.
const KindDependencyHoldBundle = "implementation.dependency_hold.bundle.v1"

// KindDependencyHoldReleased records that a held candidate was resumed from
// its stored bundle and validated (F24b).
const KindDependencyHoldReleased = "implementation.dependency_hold.released.v1"

// ErrDependencyRejected reports that the Owner rejected a held candidate's
// dependency (or withdrew a tuple approval it relied on): the case is
// BLOCKED and the command exits 1, without a sandbox (F24b).
var ErrDependencyRejected = errors.New("implementation-held:dependency-rejected")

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
	// CanonicalName, ApprovalScope and ApprovalMajor are the F24a approval
	// key, recorded so resume can look the decision up without re-deriving
	// it from a candidate that no longer exists on disk.
	CanonicalName string    `json:"canonical_name,omitempty"`
	ApprovalScope string    `json:"approval_scope,omitempty"`
	ApprovalMajor int       `json:"approval_major,omitempty"`
	ReleasedBy    domain.ID `json:"released_by,omitempty"`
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
	// Hold fields (F24b), set only when the candidate is held: the stored
	// bundle and the identity resume must reproduce exactly.
	BundleEvidenceID domain.ID   `json:"bundle_evidence_id,omitempty"`
	TreeSHA          string      `json:"tree_sha,omitempty"`
	ChangedPaths     []string    `json:"changed_paths,omitempty"`
	Repository       string      `json:"repository,omitempty"`
	PlanEvidenceID   domain.ID   `json:"plan_evidence_id,omitempty"`
	ChildTaskIDs     []domain.ID `json:"child_task_ids,omitempty"`
	ChildEvidenceIDs []domain.ID `json:"child_evidence_ids,omitempty"`
	CreatedAt        time.Time   `json:"created_at"`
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

// dependencyHold is the gate's extra context: the plan the candidate belongs
// to, the fan-out children waiting on it, and, on resume, the hold record
// whose exact change set the gate must reproduce (F24b).
type dependencyHold struct {
	planEvidenceID   domain.ID
	childTaskIDs     []domain.ID
	childEvidenceIDs []domain.ID
	resumed          *DependencyGateRecord
	resumedID        domain.ID
}

// enforceDependencyGate holds a candidate that adds a dependency or crosses a
// major version, unless the newest Owner-signed decision for the change's
// (repository, ecosystem, canonical name, major) tuple is APPROVED (F24a).
// A decision that does not verify fails the gate: the error returns to
// finalize, which fails the Attempt, and the candidate is neither validated
// nor recorded. With no attention service the gate cannot consult decisions
// and holds as before, without packets.
//
// A hold stores the candidate as a bundle in evidence before any packet is
// submitted (F24b): there is no hold without a stored bundle, so a bundle or
// record failure fails the Attempt. The case stays ACTIVE with its board
// card HELD; a later Prepare resumes the stored bundle once every packet is
// approved. On resume (hold.resumed set) the gate instead requires exactly
// the held changes, each still approved, and writes no new hold.
func (i *Implementer) enforceDependencyGate(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	attempt domain.Attempt,
	repository, boxRepo, baseSHA string,
	collected repoworkspace.CollectBundleResult,
	hold dependencyHold,
) (res ImplementationResult, held bool, err error) {
	changes, err := repoworkspace.AnalyzeDependencyChanges(ctx, boxRepo, baseSHA, collected.Candidate.CandidateSHA)
	if err != nil {
		return ImplementationResult{}, false, err
	}
	repository = strings.TrimSpace(repository)
	if repository == "" && len(changes) > 0 {
		return ImplementationResult{}, true, fmt.Errorf("dependency gate: repository is required to scope Owner approvals")
	}
	if hold.resumed != nil {
		return i.enforceResumedDependencyGate(ctx, c, task, attempt, repository, baseSHA, collected, changes, hold)
	}
	if len(changes) == 0 {
		return ImplementationResult{}, false, nil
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
	releasedEntry := make([]domain.ID, len(changes))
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
			releasedEntry[idx] = decisionID
			releasedBy = append(releasedBy, decisionID)
		}
	}

	entries := make([]DependencyPacketEntry, 0, len(changes))
	for idx, ch := range changes {
		entry := i.enrichDependencyViaFetch(ctx, attempt.ID, ch)
		entry.CanonicalName = keys[idx].name
		entry.ApprovalScope = keys[idx].scope
		entry.ApprovalMajor = keys[idx].major
		entry.ReleasedBy = releasedEntry[idx]
		entries = append(entries, entry)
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
		Repository:   repository,
		CreatedAt:    time.Now().UTC(),
	}
	if len(releasedBy) == len(changes) {
		// Every change is released by an Owner-signed decision the gate
		// record cites: no packets, no bundle, and validation proceeds.
		if _, err := i.putDependencyGateRecord(ctx, gateRec); err != nil {
			return ImplementationResult{}, true, err
		}
		return ImplementationResult{}, false, nil
	}

	// Hold: store the exact candidate before any packet, so the Owner's
	// approval can resume it. A bundle that cannot be stored fails the
	// Attempt; a hold the Box cannot resume is worse than no hold.
	bundle, err := repoworkspace.CreateCleanCheckpointBundle(ctx, boxRepo, baseSHA, collected.Candidate.CandidateSHA)
	if err != nil {
		return ImplementationResult{}, true, fmt.Errorf("dependency gate: store held candidate bundle: %w", err)
	}
	bundleObj, err := i.evidence.Put(ctx, bytes.NewReader(bundle), evidence.Metadata{
		Kind:      KindDependencyHoldBundle,
		Subject:   string(attempt.ID),
		MediaType: "application/octet-stream",
	})
	if err != nil {
		return ImplementationResult{}, true, err
	}
	gateRec.BundleEvidenceID = bundleObj.ID
	gateRec.TreeSHA = collected.Candidate.TreeSHA
	gateRec.ChangedPaths = append([]string(nil), collected.Candidate.ChangedPaths...)
	gateRec.PlanEvidenceID = hold.planEvidenceID
	gateRec.ChildTaskIDs = hold.childTaskIDs
	gateRec.ChildEvidenceIDs = hold.childEvidenceIDs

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
				EvidenceIDs:             []domain.ID{bundleObj.ID},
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
						"hold_evidence_id":      string(bundleObj.ID),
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
	// One hold record, stored once the packet IDs exist so resume reads a
	// complete record; the packets cite the bundle as hold_evidence_id.
	gateRec.Dependencies = entries
	gateObj, err := i.putDependencyGateRecord(ctx, gateRec)
	if err != nil {
		return ImplementationResult{}, true, err
	}

	if fErr := i.exec.FailAttempt(ctx, attempt.ID, domain.FailureExecution, "implementation:dependency-gate", nil); fErr != nil {
		return ImplementationResult{}, true, fErr
	}
	reason := fmt.Sprintf("implementation-held:new-dependency (%d new dependency packets)", heldCount)
	if i.attention == nil {
		// No packets were submitted, so the Owner has nothing to answer
		// and a HELD card would wait forever: block the case visibly, as
		// before F24b. BLOCKED cannot be unblocked, so this hold will not
		// resume; the stored bundle remains as evidence of the exact
		// candidate that was refused, and the command still exits 4.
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
	} else if err := moveBoardColumn(ctx, i.cases.Board(), c, board.ColumnHeld, "system:implement", reason, gateObj.ID); err != nil {
		return ImplementationResult{}, true, err
	}

	return ImplementationResult{
		Held:              true,
		HeldReason:        reason,
		EvidenceID:        gateObj.ID,
		DependencyPackets: packetIDs,
		ChildTaskIDs:      hold.childTaskIDs,
	}, true, nil
}

// dependencyHoldSubjectPrefix scopes hold-record subject links to one case,
// so the resume lookup's newest-first window covers only this case's holds
// and other cases' gate records cannot push the hold out of it (F24b review
// minor). The attempt ID makes each hold's subject unique.
func dependencyHoldSubjectPrefix(caseID domain.ID) string {
	return "dependency-hold:" + string(caseID) + ":"
}

// dependencyHoldReleasedSubject is the exact subject key of a hold's
// released record, so the spent-hold check never walks a window.
func dependencyHoldReleasedSubject(holdID domain.ID) string {
	return "dependency-hold-released:" + string(holdID)
}

func (i *Implementer) putDependencyGateRecord(ctx context.Context, rec DependencyGateRecord) (evidence.EvidenceObject, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return evidence.EvidenceObject{}, err
	}
	object, err := i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      KindDependencyGate,
		Subject:   string(rec.AttemptID),
		MediaType: "application/json",
	})
	if err != nil {
		return evidence.EvidenceObject{}, err
	}
	if rec.BundleEvidenceID != "" {
		subject := dependencyHoldSubjectPrefix(rec.CaseID) + string(rec.AttemptID)
		if err := i.evidence.LinkSubject(ctx, KindDependencyGate, subject, object.ID); err != nil {
			return evidence.EvidenceObject{}, fmt.Errorf("dependency gate: link hold record: %w", err)
		}
	}
	return object, nil
}

// enforceResumedDependencyGate is the gate on resume: the collected bundle
// must carry exactly the held changes, each still approved by the decision
// its entry names. Anything else is an error and finalize fails the Attempt;
// a resumed candidate is never re-held under new packets.
func (i *Implementer) enforceResumedDependencyGate(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	attempt domain.Attempt,
	repository, baseSHA string,
	collected repoworkspace.CollectBundleResult,
	changes []repoworkspace.DependencyChange,
	hold dependencyHold,
) (ImplementationResult, bool, error) {
	held := hold.resumed
	if len(changes) != len(held.Dependencies) {
		return ImplementationResult{}, true, fmt.Errorf("dependency gate: resumed candidate has %d dependency changes, the hold recorded %d; exactly the held changes are required", len(changes), len(held.Dependencies))
	}
	byKey := make(map[string]DependencyPacketEntry, len(held.Dependencies))
	for _, entry := range held.Dependencies {
		byKey[dependencyChangeKey(entry.Ecosystem, entry.Name, entry.Version, entry.PreviousVersion, entry.ChangeKind, entry.ManifestPath)] = entry
	}
	var releasedBy []domain.ID
	for _, ch := range changes {
		entry, ok := byKey[dependencyChangeKey(ch.Ecosystem, ch.Name, ch.Version, ch.PreviousVersion, ch.ChangeKind, ch.ManifestPath)]
		if !ok {
			return ImplementationResult{}, true, fmt.Errorf("dependency gate: resumed change %s %s@%s was not in the hold; exactly the held changes are required", ch.Ecosystem, ch.Name, ch.Version)
		}
		status, decisionID, err := i.heldEntryDecision(ctx, repository, held.BundleEvidenceID, entry)
		if err != nil {
			return ImplementationResult{}, true, err
		}
		if status != attention.StatusApproved {
			return ImplementationResult{}, true, fmt.Errorf("dependency gate: held change %s %s@%s is %s, not approved", ch.Ecosystem, ch.Name, ch.Version, status)
		}
		releasedBy = append(releasedBy, decisionID)
	}
	rec := DependencyGateRecord{
		Schema:         KindDependencyGate,
		CaseID:         c.ID,
		WorkID:         c.CurrentWorkID,
		TaskID:         task.ID,
		AttemptID:      attempt.ID,
		BaseSHA:        baseSHA,
		CandidateSHA:   collected.Candidate.CandidateSHA,
		Dependencies:   held.Dependencies,
		ReleasedBy:     releasedBy,
		Repository:     repository,
		PlanEvidenceID: hold.planEvidenceID,
		CreatedAt:      time.Now().UTC(),
	}
	if _, err := i.putDependencyGateRecord(ctx, rec); err != nil {
		return ImplementationResult{}, true, err
	}
	return ImplementationResult{}, false, nil
}

func dependencyChangeKey(ecosystem, name, version, previous, kind, manifest string) string {
	return strings.Join([]string{ecosystem, name, version, previous, kind, manifest}, "\x00")
}

// heldEntryDecision resolves one held entry to its current decision: the
// packet's signed decision, or, for an entry released by a tuple (or held
// without a packet), the newest tuple decision. StatusPending means no
// decision exists yet. A decision that does not verify is an error.
func (i *Implementer) heldEntryDecision(ctx context.Context, repository string, bundleID domain.ID, entry DependencyPacketEntry) (attention.PacketStatus, domain.ID, error) {
	if i.attention == nil {
		return attention.StatusPending, "", nil
	}
	if entry.PacketID != "" {
		decision, decisionID, found, err := i.attention.DependencyDecisionForPacket(ctx, i.evidence, entry.PacketID)
		if err != nil {
			return "", "", fmt.Errorf("dependency gate: %w", err)
		}
		if !found {
			return attention.StatusPending, "", nil
		}
		// The signed decision must be about this held change, not merely
		// linked to a packet the record names.
		if decision.Repository != repository || decision.Ecosystem != entry.Ecosystem ||
			decision.Version != entry.Version || decision.HoldEvidenceID != bundleID ||
			(entry.CanonicalName != "" && decision.CanonicalName != entry.CanonicalName) {
			return "", "", fmt.Errorf("dependency gate: decision %s does not match held change %s %s@%s", decisionID, entry.Ecosystem, entry.Name, entry.Version)
		}
		if decision.Decision == attention.StatusApproved &&
			entry.ApprovalScope == attention.DependencyScopeMajor && entry.CanonicalName != "" {
			// A packet approval does not outrank a newer tuple decision:
			// the fresh gate consults the newest decision for the tuple,
			// so a later rejection withdraws this approval on resume too
			// (F24b review minor). Only a downgrade applies here; a packet
			// rejection stays a rejection whatever the tuple says.
			newest, newestID, found, err := i.attention.NewestDependencyDecision(ctx, i.evidence, repository, entry.Ecosystem, entry.CanonicalName, entry.ApprovalMajor)
			if err != nil {
				return "", "", fmt.Errorf("dependency gate: %w", err)
			}
			if found && newestID != decisionID && newest.Decision == attention.StatusRejected {
				return attention.StatusRejected, newestID, nil
			}
		}
		return decision.Decision, decisionID, nil
	}
	if entry.ApprovalScope != "major" || entry.CanonicalName == "" {
		// A candidate-scope change held without a packet has no decision
		// path; it stays pending rather than releasing on a tuple.
		return attention.StatusPending, "", nil
	}
	decision, decisionID, found, err := i.attention.NewestDependencyDecision(ctx, i.evidence, repository, entry.Ecosystem, entry.CanonicalName, entry.ApprovalMajor)
	if err != nil {
		return "", "", fmt.Errorf("dependency gate: %w", err)
	}
	if !found {
		return attention.StatusPending, "", nil
	}
	return decision.Decision, decisionID, nil
}

// tryResumeHeldCandidate is Prepare's F24b step, before any sandbox: if the
// newest dependency hold for this case/work/task/plan/base stored a bundle,
// the held candidate — not a fresh run — decides what happens next. Pending
// packets return Held, a rejection blocks the case, and full approval
// resumes the stored bundle under a new Attempt without a sandbox.
func (i *Implementer) tryResumeHeldCandidate(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	input ImplementationInput,
	sourceRepo, root string,
	expected ImplementationRecord,
	cfg repoworkspace.Config,
	sourceState string,
) (res ImplementationResult, handled bool, err error) {
	var hold DependencyGateRecord
	var holdID domain.ID
	// Scoped to this case's hold subjects: the 128 window covers only this
	// case's holds, so other cases' gate records cannot lose the resume
	// (F24b review minor).
	_, _, found, err := i.evidence.FindBySubjectPrefix(ctx, KindDependencyGate, dependencyHoldSubjectPrefix(c.ID), 128, func(obj evidence.EvidenceObject, raw []byte) bool {
		var rec DependencyGateRecord
		if json.Unmarshal(raw, &rec) != nil {
			return false
		}
		if rec.Schema != KindDependencyGate || rec.BundleEvidenceID == "" ||
			rec.CaseID != c.ID || rec.WorkID != c.CurrentWorkID || rec.TaskID != task.ID ||
			rec.PlanEvidenceID != expected.PlanEvidenceID || rec.BaseSHA != cfg.Commit ||
			rec.Repository != strings.TrimSpace(input.Plan.Repository) {
			return false
		}
		hold, holdID = rec, obj.ID
		return true
	})
	if err != nil || !found {
		return ImplementationResult{}, false, err
	}
	// A hold already released by a resume is spent, even if the task ever
	// returns to ELIGIBLE under the same plan and base. The released record
	// is linked under the hold's ID, so this is an exact lookup with no
	// newest-first window to fall out of (F24b review minor).
	_, _, released, err := i.evidence.FindBySubject(ctx, KindDependencyHoldReleased, dependencyHoldReleasedSubject(holdID))
	if err != nil {
		return ImplementationResult{}, false, err
	}
	if released {
		return ImplementationResult{}, false, nil
	}

	pending := 0
	var pendingPackets, decisionIDs []domain.ID
	rejected := false
	for _, entry := range hold.Dependencies {
		status, decisionID, dErr := i.heldEntryDecision(ctx, hold.Repository, hold.BundleEvidenceID, entry)
		if dErr != nil {
			return ImplementationResult{}, true, dErr
		}
		switch {
		case status == attention.StatusApproved:
			decisionIDs = append(decisionIDs, decisionID)
		case status == attention.StatusRejected:
			rejected = true
			decisionIDs = append(decisionIDs, decisionID)
		case entry.ReleasedBy != "":
			// Released by a tuple at hold time and no longer approved:
			// the approval was withdrawn, which blocks like a rejection.
			rejected = true
			if decisionID != "" {
				decisionIDs = append(decisionIDs, decisionID)
			}
		default:
			pending++
			if entry.PacketID != "" {
				pendingPackets = append(pendingPackets, entry.PacketID)
			}
		}
	}
	if rejected {
		reason := "implementation-held:dependency-rejected"
		evidenceIDs := make([]string, 0, len(decisionIDs))
		for _, id := range decisionIDs {
			evidenceIDs = append(evidenceIDs, string(id))
		}
		if len(evidenceIDs) == 0 {
			evidenceIDs = []string{string(holdID)}
		}
		if _, aErr := i.cases.Assess(ctx, workflowcase.AssessmentRequest{
			CaseID:                c.ID,
			WorkID:                c.CurrentWorkID,
			RemainingBudget:       c.RemainingBudget,
			RequireLatestRevision: true,
			Assessment: workflow.Assessment{
				Verdict:     workflow.Unknown,
				Reason:      reason,
				EvidenceIDs: evidenceIDs,
			},
		}); aErr != nil {
			return ImplementationResult{}, true, aErr
		}
		return ImplementationResult{Held: true, HeldReason: reason, EvidenceID: holdID}, true, ErrDependencyRejected
	}
	if pending > 0 {
		reason := fmt.Sprintf("implementation-held:awaiting-owner (%d of %d pending)", pending, len(hold.Dependencies))
		return ImplementationResult{
			Held:              true,
			HeldReason:        reason,
			EvidenceID:        holdID,
			DependencyPackets: pendingPackets,
			ChildTaskIDs:      hold.ChildTaskIDs,
		}, true, nil
	}
	res, err = i.resumeHeldCandidate(ctx, c, task, input, sourceRepo, root, expected, cfg, sourceState, hold, holdID)
	return res, true, err
}

// resumeHeldCandidate collects the stored bundle under the current owner
// scope and finalizes it like a fresh candidate, minus the sandbox. The
// collected tree and changed paths must equal the hold's exactly.
func (i *Implementer) resumeHeldCandidate(
	ctx context.Context,
	c workflowcase.Case,
	task domain.Task,
	input ImplementationInput,
	sourceRepo, root string,
	expected ImplementationRecord,
	cfg repoworkspace.Config,
	sourceState string,
	hold DependencyGateRecord,
	holdID domain.ID,
) (ImplementationResult, error) {
	if i.agentic == nil || strings.TrimSpace(i.agentic.Mode) == "" || strings.TrimSpace(i.agentic.Mode) == "off" {
		return ImplementationResult{}, errors.New("dependency resume refused: agentic implementation is not configured")
	}
	scope := OwnerScope(input.Plan, i.agentic)
	if scope.Empty() {
		return ImplementationResult{}, errors.New("dependency resume refused: empty owner scope (plan scope and manifest scope do not intersect)")
	}
	lease := ImplementationLease(i.modelTimeout, len(input.Plan.Source.ValidationCommands), i.validator.Timeout())
	attempt, err := i.exec.StartAttempt(ctx, task.ID, "github-issue-dependency-resume", lease)
	if err != nil {
		current, getErr := i.exec.Task(ctx, task.ID)
		if getErr == nil && current.State != domain.TaskEligible {
			return ImplementationResult{Busy: true}, nil
		}
		return ImplementationResult{}, err
	}
	fail := func(cause error) (ImplementationResult, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		cleanupErr := failStage(cleanup, i.cases, i.exec, i.evidence, c, task.ID, attempt.ID, "implementation-dependency-resume", cause)
		return ImplementationResult{}, errors.Join(cause, cleanupErr)
	}

	bundleObj, bundleBytes, err := i.evidence.Get(ctx, hold.BundleEvidenceID)
	if err != nil {
		return fail(fmt.Errorf("dependency resume: load held bundle: %w", err))
	}
	if bundleObj.Kind != KindDependencyHoldBundle {
		return fail(fmt.Errorf("dependency resume: unexpected held bundle kind %q", bundleObj.Kind))
	}
	parent, _, exportDir, err := createAttemptParent(root, attempt.ID)
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(parent)
	if err := os.WriteFile(filepath.Join(exportDir, "candidate.bundle"), bundleBytes, 0o600); err != nil {
		return fail(err)
	}
	boxRepo := filepath.Join(root, "box-"+string(attempt.ID))
	collected, err := repoworkspace.CollectBundleCandidate(ctx, repoworkspace.CollectBundleOptions{
		SourceRepo:           sourceRepo,
		BaseSHA:              cfg.Commit,
		ExportDir:            exportDir,
		WorkRepoDir:          boxRepo,
		AllowedPaths:         scope.Paths,
		AllowedPrefixes:      nil,
		ExtraPipelinePaths:   i.agentic.PipelinePaths,
		AllowExecutableEdits: i.agentic.AllowExecutableEdits,
		Greenfield:           false,
	})
	if err != nil {
		return fail(fmt.Errorf("dependency resume: collect held bundle: %w", err))
	}
	if collected.Candidate.TreeSHA != hold.TreeSHA {
		return fail(fmt.Errorf("dependency resume: collected tree %s differs from the held tree %s", collected.Candidate.TreeSHA, hold.TreeSHA))
	}
	if !slices.Equal(collected.Candidate.ChangedPaths, hold.ChangedPaths) {
		return fail(fmt.Errorf("dependency resume: collected changed paths %v differ from the held paths %v", collected.Candidate.ChangedPaths, hold.ChangedPaths))
	}

	res, err := i.finalizeAgenticCandidate(ctx, c, task, attempt, input, sourceRepo, boxRepo, sourceState, cfg.Commit, expected, collected,
		hold.ChildTaskIDs, hold.ChildEvidenceIDs,
		dependencyHold{planEvidenceID: expected.PlanEvidenceID, childTaskIDs: hold.ChildTaskIDs, childEvidenceIDs: hold.ChildEvidenceIDs, resumed: &hold, resumedID: holdID},
		fail)
	if err != nil || res.Record == nil || !res.Record.AllPassed || res.EvidenceID == "" {
		// Validation did not pass: children stay unaccepted and no
		// released record is written.
		return res, err
	}
	if err := i.acceptFanOutChildren(ctx, hold.ChildTaskIDs, hold.ChildEvidenceIDs, res.EvidenceID); err != nil {
		return res, err
	}
	raw, err := json.Marshal(map[string]any{
		"schema":                     KindDependencyHoldReleased,
		"case_id":                    c.ID,
		"work_id":                    c.CurrentWorkID,
		"task_id":                    task.ID,
		"hold_evidence_id":           holdID,
		"attempt_id":                 attempt.ID,
		"implementation_evidence_id": res.EvidenceID,
		"created_at":                 time.Now().UTC(),
	})
	if err != nil {
		return res, err
	}
	releasedObj, err := i.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      KindDependencyHoldReleased,
		Subject:   string(attempt.ID),
		MediaType: "application/json",
	})
	if err != nil {
		return res, err
	}
	if err := i.evidence.LinkSubject(ctx, KindDependencyHoldReleased, dependencyHoldReleasedSubject(holdID), releasedObj.ID); err != nil {
		return res, fmt.Errorf("dependency resume: link released record: %w", err)
	}
	return res, nil
}
