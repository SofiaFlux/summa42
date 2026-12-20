package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/attention"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/identity"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/spf13/cobra"
)

// newDependencyCommand holds the Owner's answers to dependency packets
// (F24a). Like `summa42 emergency` it works on the local store directly:
// the decision is signed with keys/owner.key and recorded as evidence the
// dependency gate re-verifies on every read.
func newDependencyCommand(jsonOutput *bool) *cobra.Command {
	command := &cobra.Command{
		Use:   "dependency",
		Short: "Answer held new-dependency packets with an Owner signature",
	}
	var home, ownerKey string
	command.PersistentFlags().StringVar(&home, "home", "", "Collective home directory (default ~/.summa42)")
	command.PersistentFlags().StringVar(&ownerKey, "owner-key", "", "path to the Owner Ed25519 private key (default: <home>/keys/owner.key)")

	open := func(ctx context.Context) (localconfig.Config, string, *attention.Service, *evidence.Store, func(), error) {
		resolvedHome, err := localconfig.ResolveHome(home)
		if err != nil {
			return localconfig.Config{}, "", nil, nil, nil, err
		}
		cfg, err := localconfig.Load(resolvedHome)
		if err != nil {
			return localconfig.Config{}, "", nil, nil, nil, fmt.Errorf("load local config: %w", err)
		}
		store, err := state.Open(ctx, cfg.DatabasePath)
		if err != nil {
			return localconfig.Config{}, "", nil, nil, nil, err
		}
		evStore, err := evidence.New(store, cfg.EvidencePath, clock.System{})
		if err != nil {
			_ = store.DB().Close()
			return localconfig.Config{}, "", nil, nil, nil, err
		}
		attn := attention.NewService(store, clock.System{}, cfg.OwnerPrincipalID)
		return cfg, resolvedHome, attn, evStore, func() { _ = store.DB().Close() }, nil
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List pending dependency packets awaiting the Owner",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, _, attn, _, closeStore, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer closeStore()
			packets, err := pendingDependencyPackets(cmd.Context(), attn)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if *jsonOutput {
				rows := make([]dependencyPacketDTO, 0, len(packets))
				for _, pkt := range packets {
					rows = append(rows, dependencyPacketDTOOf(pkt))
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(rows)
			}
			if len(packets) == 0 {
				_, err := fmt.Fprintln(out, "No pending dependency packets.")
				return err
			}
			for _, pkt := range packets {
				row := dependencyPacketDTOOf(pkt)
				if _, err := fmt.Fprintf(out, "%s %s %s %s@%s scope=%s %s licence=%s vulnerabilities=%s manifest=%s\n",
					row.PacketID, row.Repository, row.Ecosystem, row.Name, row.Version,
					row.Scope, row.scopeDetail(), row.Licence, row.KnownVulnerabilities, row.ManifestPath); err != nil {
					return err
				}
			}
			return nil
		},
	}

	decide := func(verb string, decision attention.PacketStatus) *cobra.Command {
		var reason string
		var assumeYes bool
		sub := &cobra.Command{
			Use:   verb + " <packet-id>",
			Short: strings.ToUpper(verb[:1]) + verb[1:] + " a held dependency packet with an Owner signature",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				reason = strings.TrimSpace(reason)
				if reason == "" {
					return errors.New("--reason is required")
				}
				tty := stdinIsTTY()
				if assumeYes && (tty || os.Getenv("SUMMA42_APPROVE_NONINTERACTIVE") != "1") {
					return errors.New("--yes is accepted only when stdin is not a TTY and SUMMA42_APPROVE_NONINTERACTIVE=1")
				}
				if !assumeYes && !tty {
					return errors.New("dependency decision needs confirmation on a TTY (non-interactive: --yes with SUMMA42_APPROVE_NONINTERACTIVE=1)")
				}
				cfg, resolvedHome, attn, evStore, closeStore, err := open(cmd.Context())
				if err != nil {
					return err
				}
				defer closeStore()

				keyPath := strings.TrimSpace(ownerKey)
				if keyPath == "" {
					keyPath = filepath.Join(resolvedHome, "keys", "owner.key")
				}
				if _, err := os.Stat(keyPath); err != nil {
					return fmt.Errorf("Owner key must already exist: %w", err)
				}
				signer, err := identity.NewLocalEd25519(keyPath, "owner")
				if err != nil {
					return fmt.Errorf("load Owner key: %w", err)
				}

				packetID := domain.ID(args[0])
				packets, err := pendingDependencyPackets(cmd.Context(), attn)
				if err != nil {
					return err
				}
				var packet *attention.DecisionPacket
				for idx := range packets {
					if packets[idx].PacketID == packetID {
						packet = &packets[idx]
						break
					}
				}
				if packet == nil {
					// A packet with a linked decision is already answered:
					// the same decision is a no-op, a different one is
					// refused (RecordDependencyDecision enforces both for
					// a pending packet).
					existing, existingID, found, err := attn.DependencyDecisionForPacket(cmd.Context(), evStore, packetID)
					if err != nil {
						return err
					}
					if found && existing.Decision == decision {
						return printDependencyDecision(cmd, *jsonOutput, packetID, decision, existingID)
					}
					if found {
						return fmt.Errorf("packet %s already has a %s dependency decision (%s); a different decision is refused",
							packetID, existing.Decision, existingID)
					}
					return fmt.Errorf("dependency packet %s is not pending", packetID)
				}

				describeDependencyPacket(cmd.ErrOrStderr(), verb, *packet)
				if !assumeYes {
					fmt.Fprintf(cmd.ErrOrStderr(), "Type 'yes' to %s: ", verb)
					line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
					if strings.TrimSpace(line) != "yes" {
						return errors.New("dependency decision not confirmed")
					}
				}
				signed, err := attention.NewDependencyDecision(signer, cfg.CollectiveID, *packet, decision, reason, time.Now().UTC())
				if err != nil {
					return err
				}
				evidenceID, err := attn.RecordDependencyDecision(cmd.Context(), evStore, signed)
				if err != nil {
					if evidenceID != "" {
						return fmt.Errorf("dependency decision %s recorded, packet not resolved: %w", evidenceID, err)
					}
					return err
				}
				return printDependencyDecision(cmd, *jsonOutput, packetID, decision, evidenceID)
			},
		}
		sub.Flags().StringVar(&reason, "reason", "", "why the dependency is approved or rejected (recorded in the signed decision)")
		sub.Flags().BoolVar(&assumeYes, "yes", false, "skip confirmation (only when stdin is not a TTY and SUMMA42_APPROVE_NONINTERACTIVE=1)")
		return sub
	}

	command.AddCommand(list, decide("approve", attention.StatusApproved), decide("reject", attention.StatusRejected))
	return command
}

func pendingDependencyPackets(ctx context.Context, attn *attention.Service) ([]attention.DecisionPacket, error) {
	summary, err := attn.GetOwnerSummary(ctx)
	if err != nil {
		return nil, err
	}
	var packets []attention.DecisionPacket
	for _, pkt := range summary.PendingSovereignItems {
		if pkt.ProposedAction.ActionType == "APPROVE_DEPENDENCY" {
			packets = append(packets, pkt)
		}
	}
	return packets, nil
}

type dependencyPacketDTO struct {
	PacketID             domain.ID `json:"packet_id"`
	Repository           string    `json:"repository"`
	Ecosystem            string    `json:"ecosystem"`
	Name                 string    `json:"name"`
	CanonicalName        string    `json:"canonical_name"`
	Version              string    `json:"version"`
	Scope                string    `json:"approval_scope"`
	Major                int       `json:"approval_major"`
	ChangeKind           string    `json:"change_kind"`
	ManifestPath         string    `json:"manifest_path"`
	Licence              string    `json:"licence"`
	KnownVulnerabilities string    `json:"known_vulnerabilities"`
	HoldEvidenceID       string    `json:"hold_evidence_id"`
}

func (row dependencyPacketDTO) scopeDetail() string {
	if row.Scope == attention.DependencyScopeMajor {
		return fmt.Sprintf("major=%d", row.Major)
	}
	return "spec=" + row.Version
}

func dependencyPacketDTOOf(pkt attention.DecisionPacket) dependencyPacketDTO {
	params := pkt.ProposedAction.Parameters
	str := func(key string) string {
		if value, ok := params[key].(string); ok {
			return value
		}
		return ""
	}
	row := dependencyPacketDTO{
		PacketID:             pkt.PacketID,
		Repository:           str("repository"),
		Ecosystem:            str("ecosystem"),
		Name:                 str("name"),
		CanonicalName:        str("canonical_name"),
		Version:              str("version"),
		Scope:                str("approval_scope"),
		ChangeKind:           str("change_kind"),
		ManifestPath:         str("manifest_path"),
		Licence:              str("licence"),
		KnownVulnerabilities: str("known_vulnerabilities"),
		HoldEvidenceID:       str("hold_evidence_id"),
	}
	if major, ok := params["approval_major"].(float64); ok {
		row.Major = int(major)
	}
	return row
}

// describeDependencyPacket writes what the Owner is about to sign.
func describeDependencyPacket(w io.Writer, verb string, pkt attention.DecisionPacket) {
	row := dependencyPacketDTOOf(pkt)
	fmt.Fprintf(w, "Dependency packet %s: %s\n", row.PacketID, verb)
	fmt.Fprintf(w, "Repository: %s\nEcosystem: %s\nDependency: %s (canonical %s) version %s (%s in %s)\n",
		row.Repository, row.Ecosystem, row.Name, row.CanonicalName, row.Version, row.ChangeKind, row.ManifestPath)
	fmt.Fprintf(w, "Approval scope: %s (%s)\nLicence: %s\nKnown vulnerabilities: %s\nHold evidence: %s\n",
		row.Scope, row.scopeDetail(), row.Licence, row.KnownVulnerabilities, row.HoldEvidenceID)
	if usedFor, ok := pkt.ProposedAction.Parameters["used_for"].(string); ok && usedFor != "" {
		fmt.Fprintf(w, "Used for: %s\n", usedFor)
	}
}

func printDependencyDecision(cmd *cobra.Command, asJSON bool, packetID domain.ID, decision attention.PacketStatus, evidenceID domain.ID) error {
	out := cmd.OutOrStdout()
	if asJSON {
		return json.NewEncoder(out).Encode(map[string]any{
			"packet_id":   packetID,
			"decision":    decision,
			"evidence_id": evidenceID,
		})
	}
	_, err := fmt.Fprintf(out, "Dependency packet %s: %s (decision evidence %s)\n", packetID, decision, evidenceID)
	return err
}
