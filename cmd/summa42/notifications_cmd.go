package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/SofiaFlux/summa42/internal/control"
	"github.com/spf13/cobra"
)

func newNotificationsCommand(api control.API, jsonOutput *bool) *cobra.Command {
	command := &cobra.Command{Use: "notifications", Short: "Answer for Owner notifications whose arrival is not known"}
	var arrived, missing bool
	settle := &cobra.Command{
		Use: "settle <event-key>", Short: "Say whether a message from `summa42 status` is in the channel", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if arrived == missing {
				return errors.New("give either --arrived or --missing")
			}
			if err := api.SettleNotification(cmd.Context(), args[0], arrived); err != nil {
				return err
			}
			if *jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(control.SettleNotificationRequest{EventKey: args[0], Arrived: &arrived})
			}
			answer := "is recorded as delivered"
			if missing {
				answer = "will be sent once more"
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Notification %s %s.\n", args[0], answer)
			return err
		},
	}
	settle.Flags().BoolVar(&arrived, "arrived", false, "the message is in the channel")
	settle.Flags().BoolVar(&missing, "missing", false, "the message is not in the channel: send it once more")
	command.AddCommand(settle)
	return command
}
