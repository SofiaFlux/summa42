package main

import (
	"context"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

func TestDependencyApproveCommandRecordsSignedDecision(t *testing.T) {
	home, cfg := emergencyCollective(t)
	ctx := context.Background()

	prevTTY := stdinIsTTY
	stdinIsTTY = func() bool { return false }
	t.Cleanup(func() { stdinIsTTY = prevTTY })
	t.Setenv("SUMMA42_APPROVE_NONINTERACTIVE", "1")

	submit := func(name, canonical string, major int) domain.ID {
		t.Helper()
		store, err := state.Open(ctx, cfg.DatabasePath)
		if err != nil {
			t.Fatal(err)
		}
		defer store.DB().Close()
		attn := attention.NewService(store, clock.System{}, cfg.OwnerPrincipalID)
		pkt, err := attn.SubmitDecisionGroup(ctx, attention.SubmitGroupRequest{
			Title:                   "Approve new go dependency " + name,
			Category:                attention.CategoryExposureThreshold,
			Urgency:                 attention.UrgencyHigh,
			EstimatedAttentionUnits: 5,
			Summary:                 "New go dependency " + name,
			EvidenceIDs:             []domain.ID{"evidence_hold1"},
			ProposedAction: attention.ProposedAction{
				ActionType: "APPROVE_DEPENDENCY",
				Parameters: map[string]any{
					"repository":            "o/r",
					"ecosystem":             "go",
					"name":                  name,
					"canonical_name":        canonical,
					"version":               "v1.6.0",
					"previous_version":      "",
					"change_kind":           "added",
					"manifest_path":         "go.mod",
					"licence":               "MIT",
					"licence_note":          "",
					"known_vulnerabilities": "none reported",
					"used_for":              "declared in go.mod",
					"approval_scope":        "major",
					"approval_major":        major,
					"hold_evidence_id":      "evidence_hold1",
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return pkt.PacketID
	}
	approvePacket := submit("github.com/google/uuid", "github.com/google/uuid", 1)
	rejectPacket := submit("github.com/pkg/errors", "github.com/pkg/errors", 0)

	out, err := runCLIOutput(t, "dependency", "list", "--home", home)
	if err != nil {
		t.Fatalf("dependency list: %v\n%s", err, out)
	}
	for _, want := range []string{string(approvePacket), "o/r", "github.com/google/uuid", "major", "1", string(rejectPacket)} {
		if !strings.Contains(out, want) {
			t.Fatalf("dependency list output missing %q:\n%s", want, out)
		}
	}

	// --reason is required.
	if out, err := runCLIOutput(t, "dependency", "approve", string(approvePacket), "--home", home, "--yes"); err == nil {
		t.Fatalf("dependency approve without --reason succeeded:\n%s", out)
	}

	out, err = runCLIOutput(t, "dependency", "approve", string(approvePacket), "--home", home, "--reason", "ok", "--yes")
	if err != nil {
		t.Fatalf("dependency approve: %v\n%s", err, out)
	}
	out, err = runCLIOutput(t, "dependency", "reject", string(rejectPacket), "--home", home, "--reason", "no", "--yes")
	if err != nil {
		t.Fatalf("dependency reject: %v\n%s", err, out)
	}

	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB().Close()
	for packetID, want := range map[domain.ID]string{
		approvePacket: string(attention.StatusApproved),
		rejectPacket:  string(attention.StatusRejected),
	} {
		var status string
		if err := store.DB().QueryRowContext(ctx, `SELECT status FROM owner_decision_packets WHERE packet_id = ?`, packetID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("packet %s status = %s, want %s", packetID, status, want)
		}
	}

	var ownerPublicKey []byte
	if err := store.DB().QueryRowContext(ctx, `
		SELECT p.public_key FROM collective_metadata m
		JOIN principals p ON p.principal_id = m.owner_principal_id
		WHERE m.singleton = 1`).Scan(&ownerPublicKey); err != nil {
		t.Fatal(err)
	}
	evStore, err := evidence.New(store, cfg.EvidencePath, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	attn := attention.NewService(store, clock.System{}, cfg.OwnerPrincipalID)
	for packetID, want := range map[domain.ID]attention.PacketStatus{
		approvePacket: attention.StatusApproved,
		rejectPacket:  attention.StatusRejected,
	} {
		decision, _, found, err := attn.DependencyDecisionForPacket(ctx, evStore, packetID)
		if err != nil || !found {
			t.Fatalf("DependencyDecisionForPacket(%s): found=%v err=%v", packetID, found, err)
		}
		if decision.Decision != want || decision.Repository != "o/r" || decision.Scope != "major" {
			t.Fatalf("recorded decision for %s = %+v, want %s for o/r major scope", packetID, decision, want)
		}
		if !ed25519.Verify(ed25519.PublicKey(ownerPublicKey),
			attention.DependencyDecisionSigningMessage(cfg.CollectiveID, decision), decision.Signature) {
			t.Fatalf("recorded decision for %s does not verify against the Owner key", packetID)
		}
	}

	out, err = runCLIOutput(t, "dependency", "list", "--home", home)
	if err != nil {
		t.Fatalf("dependency list after decisions: %v\n%s", err, out)
	}
	if strings.Contains(out, string(approvePacket)) || strings.Contains(out, string(rejectPacket)) {
		t.Fatalf("decided packets still listed as pending:\n%s", out)
	}
}
