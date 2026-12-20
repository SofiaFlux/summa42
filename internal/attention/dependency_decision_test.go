package attention_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

type depDecisionSigner struct {
	id  domain.ID
	key ed25519.PrivateKey
}

func (s depDecisionSigner) PrincipalID() domain.ID { return s.id }
func (s depDecisionSigner) Sign(message []byte) ([]byte, error) {
	return ed25519.Sign(s.key, message), nil
}

const depDecisionCollective = domain.ID("collective-1")

// seedDependencyOwner makes ownerID the Collective's Owner with a real key
// and returns a signer for it plus its public key.
func seedDependencyOwner(t *testing.T, store *state.Store, ownerID domain.ID) (depDecisionSigner, ed25519.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := domain.FormatTime(time.Now().UTC())
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO principals(principal_id, principal_kind, public_key, custody_profile, created_at) VALUES (?, 'HUMAN', ?, 'LOCAL', ?)`, []any{ownerID, []byte(public), now}},
		{`INSERT INTO constitutions(version, content, content_hash, signature, signer_principal_id, active, created_at) VALUES (1, X'00', 'hash-1', X'00', ?, 1, ?)`, []any{ownerID, now}},
		{`INSERT INTO collective_metadata(singleton, collective_id, owner_principal_id, cube_principal_id, constitutional_root_principal_id, active_constitution_version, created_at)
		  VALUES (1, ?, ?, ?, ?, 1, ?)`, []any{depDecisionCollective, ownerID, ownerID, ownerID, now}},
	} {
		if _, err := store.DB().Exec(statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return depDecisionSigner{id: ownerID, key: private}, public
}

func dependencyPacketParams() map[string]any {
	return map[string]any{
		"case_id":               "case-1",
		"repository":            "o/r",
		"ecosystem":             "go",
		"name":                  "github.com/google/uuid",
		"canonical_name":        "github.com/google/uuid",
		"version":               "v1.6.0",
		"previous_version":      "",
		"change_kind":           "added",
		"manifest_path":         "go.mod",
		"licence":               "MIT",
		"licence_note":          "",
		"known_vulnerabilities": "none reported",
		"used_for":              "declared in go.mod",
		"approval_scope":        "major",
		"approval_major":        1,
		"hold_evidence_id":      "evidence_hold1",
	}
}

func submitDependencyPacket(t *testing.T, svc *attention.Service, action string, category attention.DecisionCategory, units int) attention.DecisionPacket {
	t.Helper()
	pkt, err := svc.SubmitDecisionGroup(context.Background(), attention.SubmitGroupRequest{
		Title:                   "Approve new go dependency github.com/google/uuid@v1.6.0",
		Category:                category,
		Urgency:                 attention.UrgencyHigh,
		EstimatedAttentionUnits: units,
		Summary:                 "New go dependency github.com/google/uuid@v1.6.0",
		EvidenceIDs:             []domain.ID{"evidence_hold1"},
		ProposedAction:          attention.ProposedAction{ActionType: action, Parameters: dependencyPacketParams()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pkt
}

func dependencyDecisionFixture(t *testing.T) (*state.Store, *fixedClock, domain.ID, *attention.Service, *evidence.Store, depDecisionSigner, ed25519.PublicKey) {
	t.Helper()
	store, clk, ownerID, svc := setupAttentionSuite(t)
	signer, public := seedDependencyOwner(t, store, ownerID)
	evStore, err := evidence.New(store, t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	return store, clk, ownerID, svc, evStore, signer, public
}

func packetStatus(t *testing.T, store *state.Store, packetID domain.ID) string {
	t.Helper()
	var status string
	if err := store.DB().QueryRow(`SELECT status FROM owner_decision_packets WHERE packet_id = ?`, packetID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestDependencyDecisionSignatureVerifies(t *testing.T) {
	ctx := context.Background()
	store, clk, ownerID, svc, evStore, signer, public := dependencyDecisionFixture(t)
	pkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 5)

	decision, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if decision.Repository != "o/r" || decision.Ecosystem != "go" || decision.CanonicalName != "github.com/google/uuid" ||
		decision.Scope != "major" || decision.Major != 1 || decision.HoldEvidenceID != "evidence_hold1" ||
		decision.PrincipalID != ownerID {
		t.Fatalf("decision tuple does not come from the packet: %+v", decision)
	}

	// A changed major or repository breaks the signature.
	for name, mutate := range map[string]func(*attention.DependencyDecision){
		"changed major":      func(d *attention.DependencyDecision) { d.Major = 2 },
		"changed repository": func(d *attention.DependencyDecision) { d.Repository = "o/other" },
	} {
		tampered := decision
		mutate(&tampered)
		if _, err := svc.RecordDependencyDecision(ctx, evStore, tampered); err == nil {
			t.Fatalf("%s: RecordDependencyDecision succeeded, want refusal", name)
		}
	}
	// Another key, even claiming the Owner principal, does not verify.
	_, strangerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := attention.NewDependencyDecision(depDecisionSigner{id: ownerID, key: strangerKey}, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, stranger); err == nil {
		t.Fatal("decision signed by another key was recorded")
	}
	// The Owner key under a non-Owner principal does not verify either.
	imposter, err := attention.NewDependencyDecision(depDecisionSigner{id: "mallory", key: signer.key}, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, imposter); err == nil {
		t.Fatal("decision by a non-Owner principal was recorded")
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusPending) {
		t.Fatalf("packet status after refusals = %s, want PENDING", status)
	}

	id, err := svc.RecordDependencyDecision(ctx, evStore, decision)
	if err != nil {
		t.Fatalf("record Owner decision: %v", err)
	}
	if id == "" {
		t.Fatal("record returned no evidence ID")
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusApproved) {
		t.Fatalf("packet status = %s, want APPROVED", status)
	}
	recorded, recordedID, found, err := svc.DependencyDecisionForPacket(ctx, evStore, pkt.PacketID)
	if err != nil || !found || recordedID != id {
		t.Fatalf("DependencyDecisionForPacket = %+v, %s, found=%v, err=%v", recorded, recordedID, found, err)
	}
	if !ed25519.Verify(public, attention.DependencyDecisionSigningMessage(depDecisionCollective, recorded), recorded.Signature) {
		t.Fatal("recorded decision signature does not verify against the Owner key")
	}
	newest, newestID, found, err := svc.NewestDependencyDecision(ctx, evStore, "o/r", "go", "github.com/google/uuid", 1)
	if err != nil || !found || newestID != id || newest.Decision != attention.StatusApproved {
		t.Fatalf("NewestDependencyDecision = %+v, %s, found=%v, err=%v", newest, newestID, found, err)
	}
}

func TestDependencyDecisionMustMatchPacket(t *testing.T) {
	ctx := context.Background()
	store, clk, _, svc, evStore, signer, _ := dependencyDecisionFixture(t)

	sign := func(d attention.DependencyDecision) attention.DependencyDecision {
		t.Helper()
		d.EventID = domain.NewID("depdecision")
		d.PrincipalID = signer.id
		d.IssuedAt = clk.Now()
		sig, err := signer.Sign(attention.DependencyDecisionSigningMessage(depDecisionCollective, d))
		if err != nil {
			t.Fatal(err)
		}
		d.Signature = sig
		return d
	}
	base := func(pkt attention.DecisionPacket) attention.DependencyDecision {
		d, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	// Signed fields that differ from the packet parameters are refused,
	// even with a valid Owner signature over the differing fields.
	pkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 5)
	for name, mutate := range map[string]func(*attention.DependencyDecision){
		"repository":     func(d *attention.DependencyDecision) { d.Repository = "o/other" },
		"canonical name": func(d *attention.DependencyDecision) { d.CanonicalName = "github.com/evil/uuid" },
		"major":          func(d *attention.DependencyDecision) { d.Major = 2 },
		"scope":          func(d *attention.DependencyDecision) { d.Scope = "candidate"; d.Major = 0 },
		"hold evidence":  func(d *attention.DependencyDecision) { d.HoldEvidenceID = "evidence_other" },
		"version":        func(d *attention.DependencyDecision) { d.Version = "v1.6.1" },
		"licence":        func(d *attention.DependencyDecision) { d.Licence = "GPL-3.0" },
	} {
		d := base(pkt)
		mutate(&d)
		if _, err := svc.RecordDependencyDecision(ctx, evStore, sign(d)); err == nil {
			t.Fatalf("signed %s differing from the packet was recorded", name)
		}
	}

	// A packet whose action is not APPROVE_DEPENDENCY is refused.
	otherAction := submitDependencyPacket(t, svc, "RETRY_OPERATION", attention.CategoryExposureThreshold, 5)
	if _, err := svc.RecordDependencyDecision(ctx, evStore, sign(base(otherAction))); err == nil {
		t.Fatal("decision for a non-APPROVE_DEPENDENCY packet was recorded")
	}

	// A packet that is not sovereign-required is refused.
	delegated := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryDelegatedAutonomous, 5)
	if delegated.SovereignRequired {
		t.Fatal("delegated packet unexpectedly sovereign-required")
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, sign(base(delegated))); err == nil {
		t.Fatal("decision for a non-sovereign packet was recorded")
	}

	// An issued_at older than 5 minutes is refused.
	stale := base(pkt)
	stale.IssuedAt = clk.Now().Add(-6 * time.Minute)
	sig, err := signer.Sign(attention.DependencyDecisionSigningMessage(depDecisionCollective, stale))
	if err != nil {
		t.Fatal(err)
	}
	stale.Signature = sig
	if _, err := svc.RecordDependencyDecision(ctx, evStore, stale); err == nil {
		t.Fatal("stale decision was recorded")
	}

	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusPending) {
		t.Fatalf("packet status = %s, want PENDING after refusals", status)
	}
	if _, _, found, err := svc.DependencyDecisionForPacket(ctx, evStore, pkt.PacketID); err != nil || found {
		t.Fatalf("a refused decision was linked: found=%v err=%v", found, err)
	}
}

func TestDependencyDecisionIdempotentPerPacket(t *testing.T) {
	ctx := context.Background()
	store, clk, _, svc, evStore, signer, _ := dependencyDecisionFixture(t)
	pkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 5)

	first, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := svc.RecordDependencyDecision(ctx, evStore, first)
	if err != nil {
		t.Fatal(err)
	}

	second, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok again", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := svc.RecordDependencyDecision(ctx, evStore, second)
	if err != nil {
		t.Fatalf("idempotent second call: %v", err)
	}
	if secondID != firstID {
		t.Fatalf("second call returned %s, want the first record %s", secondID, firstID)
	}
	var records int
	if err := store.DB().QueryRow(`SELECT count(*) FROM evidence_objects WHERE kind = ?`, attention.KindDependencyDecision).Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 1 {
		t.Fatalf("decision records = %d, want exactly 1", records)
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusApproved) {
		t.Fatalf("packet status = %s, want APPROVED", status)
	}

	different, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusRejected, "changed my mind", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, different); err == nil {
		t.Fatal("a different decision for the same packet was recorded")
	}
	if err := store.DB().QueryRow(`SELECT count(*) FROM evidence_objects WHERE kind = ?`, attention.KindDependencyDecision).Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 1 {
		t.Fatalf("decision records after refused change = %d, want 1", records)
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusApproved) {
		t.Fatalf("packet status = %s, want APPROVED", status)
	}
}

// A refusal at the resolve step (attention budget) leaves a valid signed
// decision and a pending packet; the next call resolves the packet to the
// first record's decision without writing a second record.
func TestDependencyDecisionBudgetRefusalLeavesDecisionForNextCall(t *testing.T) {
	ctx := context.Background()
	store, clk, _, svc, evStore, signer, _ := dependencyDecisionFixture(t)
	pkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 500)

	decision, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	id, err := svc.RecordDependencyDecision(ctx, evStore, decision)
	if err == nil {
		t.Fatal("record over the attention budget succeeded, want a resolve refusal")
	}
	if id == "" {
		t.Fatal("budget refusal returned no decision evidence ID")
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusPending) {
		t.Fatalf("packet status = %s, want PENDING", status)
	}
	recorded, recordedID, found, err := svc.DependencyDecisionForPacket(ctx, evStore, pkt.PacketID)
	if err != nil || !found || recordedID != id || recorded.Decision != attention.StatusApproved {
		t.Fatalf("linked decision = %+v, %s, found=%v, err=%v", recorded, recordedID, found, err)
	}

	if _, err := store.DB().Exec(`UPDATE owner_attention_budgets SET daily_budget_units = 1000 WHERE singleton = 1`); err != nil {
		t.Fatal(err)
	}
	again, err := attention.NewDependencyDecision(signer, depDecisionCollective, pkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	againID, err := svc.RecordDependencyDecision(ctx, evStore, again)
	if err != nil {
		t.Fatalf("second call after budget raised: %v", err)
	}
	if againID != id {
		t.Fatalf("second call returned %s, want %s", againID, id)
	}
	if status := packetStatus(t, store, pkt.PacketID); status != string(attention.StatusApproved) {
		t.Fatalf("packet status = %s, want APPROVED", status)
	}
}

// Replaying the bytes of an old approval after a later rejection must not
// restore APPROVED: the gate only counts a record linked to its packet, and
// an unlinked matching record fails closed.
func TestDependencyDecisionReplayDoesNotUndoReject(t *testing.T) {
	ctx := context.Background()
	_, clk, _, svc, evStore, signer, _ := dependencyDecisionFixture(t)

	approvePkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 5)
	approval, err := attention.NewDependencyDecision(signer, depDecisionCollective, approvePkt, attention.StatusApproved, "ok", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, approval); err != nil {
		t.Fatal(err)
	}

	clk.Advance(time.Minute)
	rejectPkt := submitDependencyPacket(t, svc, "APPROVE_DEPENDENCY", attention.CategoryExposureThreshold, 5)
	rejection, err := attention.NewDependencyDecision(signer, depDecisionCollective, rejectPkt, attention.StatusRejected, "no", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordDependencyDecision(ctx, evStore, rejection); err != nil {
		t.Fatal(err)
	}
	newest, _, found, err := svc.NewestDependencyDecision(ctx, evStore, "o/r", "go", "github.com/google/uuid", 1)
	if err != nil || !found || newest.Decision != attention.StatusRejected {
		t.Fatalf("after reject: %+v found=%v err=%v", newest, found, err)
	}

	clk.Advance(time.Minute)
	raw, err := json.MarshalIndent(approval, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evStore.Put(ctx, bytes.NewReader(raw), evidence.Metadata{Kind: attention.KindDependencyDecision, MediaType: "application/json"}); err != nil {
		t.Fatal(err)
	}
	newest, _, found, err = svc.NewestDependencyDecision(ctx, evStore, "o/r", "go", "github.com/google/uuid", 1)
	if err == nil && found && newest.Decision == attention.StatusApproved {
		t.Fatal("replayed approval restored APPROVED after a later rejection")
	}
	if err == nil {
		t.Fatalf("replayed unlinked approval: newest=%+v found=%v, want fail-closed error", newest, found)
	}
}
