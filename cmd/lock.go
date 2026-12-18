package cmd

import (
	"errors"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/client"
)

var (
	lockMode   string
	lockClass  string
	lockReason string
	lockTTL    time.Duration
	lockForce  bool
)

var lockCmd = &cobra.Command{
	Use:   "lock <machine...>",
	Short: "lock machines",
	Long: "lock takes an all-or-nothing lock on every named machine. A\n" +
		"refusal reports every check that failed in one answer, because\n" +
		"an operator mid-incident should not learn violations one at a\n" +
		"time.\n\n" +
		"Exit status: 0 granted; 3 refused, and waiting may change that\n" +
		"(a limit is full, the machine is held); 4 refused, and waiting\n" +
		"cannot (an unknown machine, a host locking another); 1 any\n" +
		"other failure, such as an unreachable server.",
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		params := api.AcquireParams{
			Machines:  args,
			Mode:      loto.Mode(lockMode),
			WorkClass: lockClass,
			Reason:    lockReason,
			Force:     lockForce,
		}
		if lockTTL > 0 {
			params.TTLSeconds = int64(lockTTL.Seconds())
		}

		c, err := newClient()
		if err != nil {
			return err
		}
		resp, err := c.Acquire(cmd.Context(), params)
		var refusals *client.Refusals
		if errors.As(err, &refusals) {
			for _, r := range refusals.Refusals {
				fmt.Fprintf(cmd.ErrOrStderr(), "refused: %s\n", formatRefusal(r))
			}
			return err
		}
		if err != nil {
			return err
		}

		for _, l := range resp.Cancelled {
			fmt.Fprintf(cmd.OutOrStdout(), "cancelled lock %d (%s held by %s)\n",
				l.ID, l.Machine, l.Holder)
		}
		printLocks(cmd, resp.Locks)
		return nil
	},
}

var (
	unlockAny     bool
	unlockMachine string
	unlockReason  string
)

var unlockCmd = &cobra.Command{
	Use:   "unlock [<lock-id>]",
	Short: "release a lock",
	Long: "unlock releases a lock you hold, named by its ID, or every lock\n" +
		"on --machine whose reason is exactly --reason, for a caller that\n" +
		"did not keep the ID. Finding none that way is not an error.\n" +
		"Releasing someone else's lock requires its ID, --any, and\n" +
		"LOTO:RELEASE-ANY.",
	Args: func(cmd *cobra.Command, args []string) error {
		switch {
		case unlockMachine == "" && unlockReason == "":
			return cobra.ExactArgs(1)(cmd, args)
		case unlockMachine == "" || unlockReason == "":
			return errors.New("--machine and --reason go together")
		case unlockAny:
			return errors.New("--any takes a lock ID")
		}
		return cobra.NoArgs(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}
		var ids []uint
		if unlockMachine == "" {
			id, err := parseLockID(args[0])
			if err != nil {
				return err
			}
			ids = []uint{id}
		} else {
			locks, err := c.ListLocks(cmd.Context(), unlockMachine)
			if err != nil {
				return err
			}
			for _, l := range locks {
				if l.Reason == unlockReason {
					ids = append(ids, l.ID)
				}
			}
		}
		for _, id := range ids {
			if err := c.Release(cmd.Context(), id, unlockAny); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "released lock %d\n", id)
		}
		return nil
	},
}

var (
	renewTTL     time.Duration
	renewMachine string
	renewReason  string
)

var renewCmd = &cobra.Command{
	Use:   "renew [<lock-id>]",
	Short: "extend a lock",
	Long: "renew extends a lock you hold, named by its ID, or every lock on\n" +
		"--machine whose reason is exactly --reason, for a caller that did\n" +
		"not keep the ID. Unlike unlock, finding none that way is an error:\n" +
		"a lock that is gone cannot be extended, and the caller must know.\n" +
		"There is no grace window: the renewal re-passes the liveness and\n" +
		"holder checks, and the scope limits were never bypassed by the\n" +
		"original acquisition.",
	Args: func(cmd *cobra.Command, args []string) error {
		switch {
		case renewMachine == "" && renewReason == "":
			return cobra.ExactArgs(1)(cmd, args)
		case renewMachine == "" || renewReason == "":
			return errors.New("--machine and --reason go together")
		}
		return cobra.NoArgs(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if renewTTL <= 0 {
			return errors.New("--ttl must be positive")
		}
		c, err := newClient()
		if err != nil {
			return err
		}
		var ids []uint
		if renewMachine == "" {
			id, err := parseLockID(args[0])
			if err != nil {
				return err
			}
			ids = []uint{id}
		} else {
			locks, err := c.ListLocks(cmd.Context(), renewMachine)
			if err != nil {
				return err
			}
			for _, l := range locks {
				if l.Reason == renewReason {
					ids = append(ids, l.ID)
				}
			}
			if len(ids) == 0 {
				return fmt.Errorf("no lock on %s with reason %q", renewMachine, renewReason)
			}
		}
		var renewed []api.Lock
		for _, id := range ids {
			lock, err := c.Renew(cmd.Context(), id, renewTTL)
			if err != nil {
				return err
			}
			renewed = append(renewed, *lock)
		}
		printLocks(cmd, renewed)
		return nil
	},
}

func init() {
	lockCmd.Flags().StringVar(&lockMode, "mode", string(loto.ModeWrite), "lock mode: read, write, or write_exclusive")
	lockCmd.Flags().StringVar(&lockClass, "class", "", "work class (write locks only)")
	lockCmd.Flags().StringVar(&lockReason, "reason", "", "why the work is happening (mandatory)")
	lockCmd.Flags().DurationVar(&lockTTL, "ttl", 0, "lock lifetime; required for machine holders, ignored for humans")
	lockCmd.Flags().BoolVar(&lockForce, "force", false, "cancel conflicting locks instead of refusing (humans, LOTO:FORCE)")
	_ = lockCmd.MarkFlagRequired("reason")

	unlockCmd.Flags().StringVar(&unlockMachine, "machine", "", "release by machine, with --reason")
	unlockCmd.Flags().StringVar(&unlockReason, "reason", "", "release locks with exactly this reason")
	unlockCmd.Flags().BoolVar(&unlockAny, "any", false, "release another holder's lock (LOTO:RELEASE-ANY)")

	renewCmd.Flags().DurationVar(&renewTTL, "ttl", time.Hour, "new lifetime for the lock")
	renewCmd.Flags().StringVar(&renewMachine, "machine", "", "renew by machine, with --reason")
	renewCmd.Flags().StringVar(&renewReason, "reason", "", "renew locks with exactly this reason")

	rootCmd.AddCommand(lockCmd, unlockCmd, renewCmd)
}

func parseLockID(s string) (uint, error) {
	id, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed lock id %q", s)
	}
	return uint(id), nil
}

func formatRefusal(r api.Refusal) string {
	switch {
	case r.Machine != "" && r.Scope != "":
		return fmt.Sprintf("%s/%s: %s", r.Machine, r.Scope, r.Reason)
	case r.Machine != "":
		return fmt.Sprintf("%s: %s", r.Machine, r.Reason)
	case r.Scope != "":
		return fmt.Sprintf("scope %s: %s", r.Scope, r.Reason)
	}
	return r.Reason
}

// printLocks renders locks as a table an operator can scan.
func printLocks(cmd *cobra.Command, locks []api.Lock) {
	if len(locks) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no locks")
		return
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tMACHINE\tMODE\tCLASS\tHOLDER\tKIND\tREASON\tEXPIRES")
	for _, l := range locks {
		expires := "until released"
		if l.ExpiresAt != nil {
			expires = l.ExpiresAt.Format(time.RFC3339)
		}
		class := l.WorkClass
		if class == "" {
			class = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			l.ID, l.Machine, l.Mode, class, l.Holder, l.HolderKind, l.Reason, expires)
	}
	w.Flush()
}
