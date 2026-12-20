package attention

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/project"
)

// KindDependencyDecision is the evidence kind of an Owner-signed dependency
// decision (F24a). The gate re-verifies the signature on every read; a
// record that does not verify is an error, never a skip to an older record.
const KindDependencyDecision = "attention.dependency_decision.v1"

const dependencyDecisionDomain = "summa42.dependency.decision.v1"

// Approval scopes a dependency decision can carry. Scope "major" approves
// (repository, ecosystem, canonical name, major); scope "candidate" binds to
// one held candidate (its hold evidence plus the exact change) only.
const (
	DependencyScopeMajor     = "major"
	DependencyScopeCandidate = "candidate"
)

// Signer signs dependency decisions for one principal. The Owner's local
// Ed25519 key (identity.NewLocalEd25519) satisfies it.
type Signer interface {
	PrincipalID() domain.ID
	Sign(message []byte) ([]byte, error)
}

// DependencyDecision is the Owner's signed answer to one APPROVE_DEPENDENCY
// packet. The tuple fields are copied from the packet parameters the gate
// wrote at hold time, so the scope and major derivation lives in one place
// (repoworkspace.DependencyApprovalKey).
type DependencyDecision struct {
	EventID        domain.ID    `json:"event_id"`
	PacketID       domain.ID    `json:"packet_id"`
	Decision       PacketStatus `json:"decision"`
	Repository     string       `json:"repository"`
	Ecosystem      string       `json:"ecosystem"`
	CanonicalName  string       `json:"canonical_name"`
	Scope          string       `json:"approval_scope"`
	Major          int          `json:"approval_major"`
	HoldEvidenceID domain.ID    `json:"hold_evidence_id"`
	Version        string       `json:"version"`
	ManifestPath   string       `json:"manifest_path"`
	ChangeKind     string       `json:"change_kind"`
	Licence        string       `json:"licence"`
	Reason         string       `json:"reason"`
	PrincipalID    domain.ID    `json:"principal_id"`
	IssuedAt       time.Time    `json:"issued_at"`
	Signature      []byte       `json:"signature"`
}

// DependencyDecisionSigningMessage builds the canonical byte sequence the
// Owner key signs: the domain, the collective ID, then every field of the
// decision except the signature, one per line.
func DependencyDecisionSigningMessage(collectiveID domain.ID, d DependencyDecision) []byte {
	return []byte(strings.Join([]string{
		dependencyDecisionDomain,
		string(collectiveID),
		string(d.EventID),
		string(d.PacketID),
		string(d.Decision),
		d.Repository,
		d.Ecosystem,
		d.CanonicalName,
		d.Scope,
		strconv.Itoa(d.Major),
		string(d.HoldEvidenceID),
		d.Version,
		d.ManifestPath,
		d.ChangeKind,
		d.Licence,
		d.Reason,
		string(d.PrincipalID),
		d.IssuedAt.UTC().Format(time.RFC3339Nano),
	}, "\n"))
}

func (d DependencyDecision) validate() error {
	if d.EventID == "" || d.PacketID == "" || d.PrincipalID == "" || d.IssuedAt.IsZero() {
		return errors.New("dependency decision needs an event id, packet id, principal and issue time")
	}
	if d.Decision != StatusApproved && d.Decision != StatusRejected {
		return fmt.Errorf("dependency decision must be APPROVED or REJECTED, got %q", d.Decision)
	}
	if d.Scope != DependencyScopeMajor && d.Scope != DependencyScopeCandidate {
		return fmt.Errorf("dependency decision scope must be %q or %q, got %q", DependencyScopeMajor, DependencyScopeCandidate, d.Scope)
	}
	if d.Major < 0 {
		return fmt.Errorf("dependency decision major must not be negative, got %d", d.Major)
	}
	if d.Scope == DependencyScopeCandidate && d.Major != 0 {
		return fmt.Errorf("candidate-scope dependency decision carries no major, got %d", d.Major)
	}
	if strings.TrimSpace(d.Repository) == "" || strings.TrimSpace(d.Ecosystem) == "" ||
		strings.TrimSpace(d.CanonicalName) == "" || strings.TrimSpace(string(d.HoldEvidenceID)) == "" ||
		strings.TrimSpace(d.ManifestPath) == "" || strings.TrimSpace(d.ChangeKind) == "" {
		return errors.New("dependency decision needs a repository, ecosystem, canonical name, hold evidence id, manifest path and change kind")
	}
	if strings.TrimSpace(d.Reason) == "" {
		return errors.New("dependency decision needs a reason")
	}
	// One field per line in the signing message: a newline inside a field
	// would make the signed bytes ambiguous, so refuse it outright.
	for _, field := range []string{
		string(d.EventID), string(d.PacketID), string(d.Decision), d.Repository,
		d.Ecosystem, d.CanonicalName, d.Scope, string(d.HoldEvidenceID), d.Version,
		d.ManifestPath, d.ChangeKind, d.Licence, d.Reason, string(d.PrincipalID),
	} {
		if strings.ContainsAny(field, "\n\r") {
			return errors.New("dependency decision fields must be one line")
		}
	}
	return nil
}

// packetDependencyFields extracts the signed tuple fields from a packet's
// parameters. A packet without the F24a parameters (written before F24a, or
// by something else) cannot be decided: fail closed.
func packetDependencyFields(packet DecisionPacket) (DependencyDecision, error) {
	params := packet.ProposedAction.Parameters
	str := func(key string) (string, error) {
		raw, ok := params[key]
		if !ok {
			return "", fmt.Errorf("dependency packet %s has no %q parameter", packet.PacketID, key)
		}
		switch value := raw.(type) {
		case string:
			return value, nil
		case domain.ID:
			return string(value), nil
		default:
			return "", fmt.Errorf("dependency packet %s parameter %q is %T, want a string", packet.PacketID, key, raw)
		}
	}
	var fields DependencyDecision
	var err error
	if fields.Repository, err = str("repository"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.Ecosystem, err = str("ecosystem"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.CanonicalName, err = str("canonical_name"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.Scope, err = str("approval_scope"); err != nil {
		return DependencyDecision{}, err
	}
	holdID, err := str("hold_evidence_id")
	if err != nil {
		return DependencyDecision{}, err
	}
	fields.HoldEvidenceID = domain.ID(holdID)
	if fields.Version, err = str("version"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.ManifestPath, err = str("manifest_path"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.ChangeKind, err = str("change_kind"); err != nil {
		return DependencyDecision{}, err
	}
	if fields.Licence, err = str("licence"); err != nil {
		return DependencyDecision{}, err
	}
	rawMajor, ok := params["approval_major"]
	if !ok {
		return DependencyDecision{}, fmt.Errorf("dependency packet %s has no %q parameter", packet.PacketID, "approval_major")
	}
	switch major := rawMajor.(type) {
	case float64:
		if major != float64(int(major)) {
			return DependencyDecision{}, fmt.Errorf("dependency packet %s approval_major %v is not an integer", packet.PacketID, major)
		}
		fields.Major = int(major)
	case int:
		fields.Major = major
	case int64:
		fields.Major = int(major)
	case json.Number:
		n, err := major.Int64()
		if err != nil {
			return DependencyDecision{}, fmt.Errorf("dependency packet %s approval_major %q is not an integer", packet.PacketID, major)
		}
		fields.Major = int(n)
	default:
		return DependencyDecision{}, fmt.Errorf("dependency packet %s approval_major is %T, want a number", packet.PacketID, rawMajor)
	}
	return fields, nil
}

// NewDependencyDecision builds and signs the Owner's decision for packet.
// The tuple fields come only from the packet parameters. Whether the packet
// may be decided at all (sovereign-required, APPROVE_DEPENDENCY, still
// pending) is RecordDependencyDecision's check, against the stored packet.
func NewDependencyDecision(signer Signer, collectiveID domain.ID, packet DecisionPacket, decision PacketStatus, reason string, now time.Time) (DependencyDecision, error) {
	if signer == nil {
		return DependencyDecision{}, errors.New("Owner signer is required")
	}
	if strings.TrimSpace(string(collectiveID)) == "" {
		return DependencyDecision{}, errors.New("collective id is required")
	}
	if strings.TrimSpace(string(packet.PacketID)) == "" {
		return DependencyDecision{}, errors.New("dependency packet id is required")
	}
	fields, err := packetDependencyFields(packet)
	if err != nil {
		return DependencyDecision{}, err
	}
	d := fields
	d.EventID = domain.NewID("depdecision")
	d.PacketID = packet.PacketID
	d.Decision = decision
	d.Reason = strings.TrimSpace(reason)
	d.PrincipalID = signer.PrincipalID()
	d.IssuedAt = now.UTC()
	if err := d.validate(); err != nil {
		return DependencyDecision{}, err
	}
	sig, err := signer.Sign(DependencyDecisionSigningMessage(collectiveID, d))
	if err != nil {
		return DependencyDecision{}, fmt.Errorf("sign dependency decision: %w", err)
	}
	d.Signature = sig
	return d, nil
}

func (s *Service) configuredForDependencyDecision(store *evidence.Store) error {
	if s == nil || s.store == nil || s.clock == nil {
		return errors.New("attention service is not configured")
	}
	if store == nil {
		return errors.New("evidence store is required")
	}
	return nil
}

// loadOwnerKey reads the Collective's Owner principal and public key, as
// project.Service.loadOwnerKey does.
func (s *Service) loadOwnerKey(ctx context.Context) (collectiveID, ownerID string, publicKey []byte, err error) {
	err = s.store.DB().QueryRowContext(ctx, `
		SELECT m.collective_id, m.owner_principal_id, p.public_key
		FROM collective_metadata m
		JOIN principals p ON p.principal_id = m.owner_principal_id
		WHERE m.singleton = 1`,
	).Scan(&collectiveID, &ownerID, &publicKey)
	if err != nil {
		return "", "", nil, fmt.Errorf("load the Collective's Owner: %w", err)
	}
	return collectiveID, ownerID, publicKey, nil
}

// verifyDependencyDecision checks the decision's shape, that its principal
// is the Collective's Owner, and that its signature verifies against the
// Owner public key.
func (s *Service) verifyDependencyDecision(ctx context.Context, d DependencyDecision) error {
	if err := d.validate(); err != nil {
		return err
	}
	collectiveID, ownerID, publicKey, err := s.loadOwnerKey(ctx)
	if err != nil {
		return err
	}
	if d.PrincipalID != domain.ID(ownerID) {
		return fmt.Errorf("%w: principal %q is not the Owner", ErrUnauthorized, d.PrincipalID)
	}
	if len(publicKey) != ed25519.PublicKeySize || len(d.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(publicKey, DependencyDecisionSigningMessage(domain.ID(collectiveID), d), d.Signature) {
		return fmt.Errorf("%w: dependency decision signature does not verify", ErrUnauthorized)
	}
	return nil
}

// checkDependencyPacket loads the stored packet and checks it may carry this
// decision: sovereign-required, action APPROVE_DEPENDENCY, and every signed
// tuple field equal to the packet parameters. It returns the packet status.
func (s *Service) checkDependencyPacket(ctx context.Context, d DependencyDecision) (PacketStatus, error) {
	var status string
	var sovereignRequired int
	var proposedActionJSON string
	err := s.store.DB().QueryRowContext(ctx, `
		SELECT status, sovereign_required, proposed_action_json
		FROM owner_decision_packets
		WHERE packet_id = ?`,
		d.PacketID,
	).Scan(&status, &sovereignRequired, &proposedActionJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrPacketNotFound
	}
	if err != nil {
		return "", fmt.Errorf("query decision packet: %w", err)
	}
	if sovereignRequired == 0 {
		return "", ErrNotSovereignDecision
	}
	var action ProposedAction
	if err := json.Unmarshal([]byte(proposedActionJSON), &action); err != nil {
		return "", fmt.Errorf("decode proposed action of packet %s: %w", d.PacketID, err)
	}
	if action.ActionType != "APPROVE_DEPENDENCY" {
		return "", fmt.Errorf("packet %s action is %q, want APPROVE_DEPENDENCY", d.PacketID, action.ActionType)
	}
	fields, err := packetDependencyFields(DecisionPacket{PacketID: d.PacketID, ProposedAction: action})
	if err != nil {
		return "", err
	}
	if fields.Repository != d.Repository || fields.Ecosystem != d.Ecosystem ||
		fields.CanonicalName != d.CanonicalName || fields.Scope != d.Scope ||
		fields.Major != d.Major || fields.HoldEvidenceID != d.HoldEvidenceID ||
		fields.Version != d.Version || fields.ManifestPath != d.ManifestPath ||
		fields.ChangeKind != d.ChangeKind || fields.Licence != d.Licence {
		return "", fmt.Errorf("signed dependency decision does not match packet %s parameters", d.PacketID)
	}
	return PacketStatus(status), nil
}

func decodeDependencyDecision(raw []byte) (DependencyDecision, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var d DependencyDecision
	if err := decoder.Decode(&d); err != nil {
		return DependencyDecision{}, fmt.Errorf("decode dependency decision: %w", err)
	}
	if decoder.More() {
		return DependencyDecision{}, errors.New("decode dependency decision: trailing JSON")
	}
	return d, nil
}

// RecordDependencyDecision stores an Owner-signed dependency decision as
// evidence, links it to its packet, and resolves the packet. Order: verify
// the signature and that the principal is the Owner, freshness, packet
// checks, an existing link for the packet makes it idempotent, Put,
// LinkSubject, ResolveDecision. The gate trusts the signed record, not the
// packet status, so a refusal at the last step (attention budget) returns
// the decision's evidence ID with the error and leaves a valid decision and
// a pending packet, which the next call resolves.
func (s *Service) RecordDependencyDecision(ctx context.Context, store *evidence.Store, d DependencyDecision) (domain.ID, error) {
	if err := s.configuredForDependencyDecision(store); err != nil {
		return "", err
	}
	if err := s.verifyDependencyDecision(ctx, d); err != nil {
		return "", err
	}
	if age := s.clock.Now().UTC().Sub(d.IssuedAt); age > project.CommandMaxAge || age < -project.CommandMaxAge {
		return "", fmt.Errorf("%w: dependency decision issued_at is not recent", project.ErrExpired)
	}
	status, err := s.checkDependencyPacket(ctx, d)
	if err != nil {
		return "", err
	}

	existing, existingID, found, err := s.DependencyDecisionForPacket(ctx, store, d.PacketID)
	if err != nil {
		return "", err
	}
	if found {
		if existing.Decision != d.Decision {
			return "", fmt.Errorf("packet %s already has a %s dependency decision (%s); a different decision is refused",
				d.PacketID, existing.Decision, existingID)
		}
		if err := s.ResolveDecision(ctx, d.PacketID, d.PrincipalID, existing.Decision); err != nil {
			if errors.Is(err, ErrAlreadyResolved) && status == existing.Decision {
				return existingID, nil
			}
			return existingID, err
		}
		return existingID, nil
	}
	if status != StatusPending {
		return "", fmt.Errorf("%w: packet %s is %s with no linked dependency decision", ErrAlreadyResolved, d.PacketID, status)
	}

	raw, err := json.Marshal(d)
	if err != nil {
		return "", fmt.Errorf("encode dependency decision: %w", err)
	}
	object, err := store.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		Kind:      KindDependencyDecision,
		MediaType: "application/json",
	})
	if err != nil {
		return "", err
	}
	if err := store.LinkSubject(ctx, KindDependencyDecision, "packet:"+string(d.PacketID), object.ID); err != nil {
		return object.ID, err
	}
	if err := s.ResolveDecision(ctx, d.PacketID, d.PrincipalID, d.Decision); err != nil {
		return object.ID, err
	}
	return object.ID, nil
}

// DependencyDecisionForPacket returns the decision linked to a packet, with
// its evidence ID. The returned record's signature is re-verified; a record
// that does not verify is an error, not "not found".
func (s *Service) DependencyDecisionForPacket(ctx context.Context, store *evidence.Store, packetID domain.ID) (DependencyDecision, domain.ID, bool, error) {
	if err := s.configuredForDependencyDecision(store); err != nil {
		return DependencyDecision{}, "", false, err
	}
	if strings.TrimSpace(string(packetID)) == "" {
		return DependencyDecision{}, "", false, errors.New("dependency packet id is required")
	}
	object, raw, found, err := store.FindBySubject(ctx, KindDependencyDecision, "packet:"+string(packetID))
	if err != nil || !found {
		return DependencyDecision{}, "", found, err
	}
	d, err := decodeDependencyDecision(raw)
	if err != nil {
		return DependencyDecision{}, "", false, err
	}
	if d.PacketID != packetID {
		return DependencyDecision{}, "", false, fmt.Errorf("dependency decision %s is for packet %s, linked to packet %s", object.ID, d.PacketID, packetID)
	}
	if err := s.verifyDependencyDecision(ctx, d); err != nil {
		return DependencyDecision{}, "", false, err
	}
	return d, object.ID, true, nil
}

// NewestDependencyDecision returns the newest major-scope decision for the
// (repository, ecosystem, canonical name, major) tuple, walking FindByKind
// newest first with a limit of 1024. A decision outside that window is not
// found and the change holds again (fail closed). The returned record's
// signature is re-verified; a matching record that does not verify, or a
// decision record that does not decode, is an error, never a skip to an
// older record.
func (s *Service) NewestDependencyDecision(ctx context.Context, store *evidence.Store, repository, ecosystem, name string, major int) (DependencyDecision, domain.ID, bool, error) {
	if err := s.configuredForDependencyDecision(store); err != nil {
		return DependencyDecision{}, "", false, err
	}
	if strings.TrimSpace(repository) == "" || strings.TrimSpace(ecosystem) == "" ||
		strings.TrimSpace(name) == "" || major < 0 {
		return DependencyDecision{}, "", false, errors.New("dependency tuple needs a repository, ecosystem, canonical name and a non-negative major")
	}
	var match DependencyDecision
	var matchID domain.ID
	var decodeErr error
	object, _, found, err := store.FindByKind(ctx, KindDependencyDecision, 1024,
		func(candidate evidence.EvidenceObject, raw []byte) bool {
			d, err := decodeDependencyDecision(raw)
			if err != nil {
				decodeErr = err
				return true
			}
			if d.Scope != DependencyScopeMajor || d.Repository != repository ||
				d.Ecosystem != ecosystem || d.CanonicalName != name || d.Major != major {
				return false
			}
			match, matchID = d, candidate.ID
			return true
		})
	if err != nil {
		return DependencyDecision{}, "", false, err
	}
	if decodeErr != nil {
		return DependencyDecision{}, "", false, decodeErr
	}
	if !found {
		return DependencyDecision{}, "", false, nil
	}
	if matchID != object.ID {
		return DependencyDecision{}, "", false, fmt.Errorf("dependency decision lookup matched %s, store returned %s", matchID, object.ID)
	}
	if err := s.verifyDependencyDecision(ctx, match); err != nil {
		return DependencyDecision{}, "", false, err
	}
	// Only a record linked to its packet counts. Replaying the bytes of an
	// old approval writes a newer evidence row for the same signed decision;
	// without this check it would outrank a later rejection. A matching
	// record that is not the packet's linked record fails closed.
	linked, _, linkedFound, err := store.FindBySubject(ctx, KindDependencyDecision, "packet:"+string(match.PacketID))
	if err != nil {
		return DependencyDecision{}, "", false, err
	}
	if !linkedFound || linked.ID != matchID {
		return DependencyDecision{}, "", false, fmt.Errorf("dependency decision %s is not the record linked to packet %s; refusing to count it", matchID, match.PacketID)
	}
	return match, matchID, true, nil
}
