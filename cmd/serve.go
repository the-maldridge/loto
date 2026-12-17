package cmd

import (
	"context"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/server"
)

// reapInterval is how often the reaper runs. It is bookkeeping only:
// held-ness is derived from the clock, so a reaper that lags arbitrarily
// changes no acquisition semantics.
const reapInterval = 30 * time.Second

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "run the loto server",
	Long: "serve runs the loto API and, with it, the reaper that records\n" +
		"expirations. Configuration comes from the LOTO environment:\n" +
		"see the framework's database and TLS variables, plus\n" +
		"LOTO_APITOKEN_FILE, LOTO_BOOTSTRAP_IDENTITY,\n" +
		"LOTO_BOOTSTRAP_PASSWORD, LOTO_CERT_DOMAINS, and\n" +
		"LOTO_CERT_HOST_SUFFIX. Setting AUTHWARE_LDAP_URL enables LDAP\n" +
		"logins, with AUTHWARE_LDAP_BASEDN, AUTHWARE_LDAP_BIND_TEMPLATE,\n" +
		"and AUTHWARE_LDAP_GROUPATTR (usually memberOf).",
	RunE: func(cmd *cobra.Command, args []string) error {
		a, e, err := server.New()
		if err != nil {
			return err
		}
		defer a.Close()

		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		go reap(ctx, e)
		return a.Run()
	},
}

func init() {
	rootCmd.AddCommand(serveCmd)
}

// reap expires lapsed locks on a ticker until the context is done.
func reap(ctx context.Context, e *core.Engine) {
	t := time.NewTicker(reapInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.ReapExpired(ctx)
		}
	}
}
