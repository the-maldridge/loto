package cmd

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

var statusMachine string

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "list held locks",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}
		locks, err := c.ListLocks(cmd.Context(), statusMachine)
		if err != nil {
			return err
		}
		printLocks(cmd, locks)
		return nil
	},
}

var (
	eventsMachine string
	eventsLimit   int
)

var eventsCmd = &cobra.Command{
	Use:   "events",
	Short: "show the audit trail",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}
		events, err := c.Events(cmd.Context(), eventsMachine, eventsLimit)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "no events")
			return nil
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tWHEN\tMACHINE\tACTION\tACTOR\tDETAIL")
		for _, e := range events {
			detail := e.Detail
			if len(detail) > 60 {
				detail = detail[:57] + "..."
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n",
				e.ID, e.At.Format(time.RFC3339), e.Machine, e.Action, e.Actor, detail)
		}
		return w.Flush()
	},
}

func init() {
	statusCmd.Flags().StringVar(&statusMachine, "machine", "", "only locks on this machine")
	eventsCmd.Flags().StringVar(&eventsMachine, "machine", "", "only events for this machine")
	eventsCmd.Flags().IntVar(&eventsLimit, "limit", 50, "maximum events to show")

	rootCmd.AddCommand(statusCmd, eventsCmd)
}
