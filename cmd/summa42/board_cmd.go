package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/spf13/cobra"
)

type boardReport struct {
	ProjectID string       `json:"project_id,omitempty"`
	Total     int          `json:"total"`
	Cards     []board.Card `json:"cards"`
}

func newBoardCommand(jsonOutput *bool) *cobra.Command {
	var home, projectRef string
	command := &cobra.Command{
		Use:   "board",
		Short: "Print the Collective work queue board columns",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := loadBoardReport(cmd.Context(), home, projectRef)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if *jsonOutput {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			byCol := make(map[board.Column][]board.Card)
			for _, card := range report.Cards {
				byCol[card.Column] = append(byCol[card.Column], card)
			}
			for _, col := range board.AllColumns() {
				cards := byCol[col]
				fmt.Fprintf(out, "%s (%d)\n", col, len(cards))
				if len(cards) == 0 {
					continue
				}
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for _, c := range cards {
					title := c.Title
					if title == "" {
						title = "-"
					}
					fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", c.ID, c.ProjectID, c.SourceID, c.RevisionID, oneLine(title, 80))
				}
				if err := tw.Flush(); err != nil {
					return err
				}
			}
			return nil
		},
	}
	command.Flags().StringVar(&home, "home", "", "Collective home directory (default ~/.summa42)")
	command.Flags().StringVar(&projectRef, "project", "", "filter cards to one Project slug or ID")
	return command
}

func loadBoardReport(ctx context.Context, home, projectRef string) (boardReport, error) {
	resolvedHome, err := localconfig.ResolveHome(home)
	if err != nil {
		return boardReport{}, err
	}
	cfg, err := localconfig.Load(resolvedHome)
	if err != nil {
		return boardReport{}, fmt.Errorf("load local config: %w", err)
	}
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return boardReport{}, err
	}
	defer store.DB().Close()

	clk := clock.System{}
	purposes := purpose.New(store, clk)
	evStore, err := evidence.New(store, cfg.EvidencePath, clk)
	if err != nil {
		return boardReport{}, err
	}
	var projectID domain.ID
	if ref := strings.TrimSpace(projectRef); ref != "" {
		proj, err := project.New(store, clk).Get(ctx, ref)
		if err != nil {
			return boardReport{}, err
		}
		projectID = proj.ID
	}
	cards, err := board.NewService(store, clk, purposes, evStore).ListCardsByProject(ctx, projectID, "")
	if err != nil {
		return boardReport{}, err
	}
	return boardReport{ProjectID: string(projectID), Total: len(cards), Cards: cards}, nil
}
