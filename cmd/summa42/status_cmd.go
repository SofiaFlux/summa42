package main

import (
	"encoding/json"
	"fmt"

	"github.com/SofiaFlux/summa42/internal/control"
	"github.com/spf13/cobra"
)

func newStatusCommand(api control.API, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show Collective status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			status, err := api.Status(cmd.Context())
			if err != nil {
				return err
			}
			if *jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
			}
			out := cmd.OutOrStdout()
			if _, err = fmt.Fprintf(out, "Collective %s: %s\n", status.CollectiveID, status.State); err != nil || status.UndeliveredCount == 0 {
				return err
			}
			fmt.Fprintf(out, "%d notifications may not have reached you; only the PENDING ones are tried again (latest %d):\n", status.UndeliveredCount, len(status.Undelivered))
			for _, n := range status.Undelivered {
				fmt.Fprintf(out, "  %s  %-7s  %s  %s\n", n.UpdatedAt, n.State, n.EventKey, n.LastError)
			}
			return nil
		},
	}
}
