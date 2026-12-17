// Package cmd is the loto command line: one binary that serves the
// API and talks to it, reading cleanly as a series of instructions.
package cmd

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/the-maldridge/loto/client"
)

var (
	flagServer string
	flagToken  string
)

var rootCmd = &cobra.Command{
	Use:   "loto",
	Short: "lock-out/tag-out for machines",
	Long: "loto is a lock-out/tag-out service: machines are locked before\n" +
		"impacting work, and the locks are the record of who is allowed to\n" +
		"touch what, until when, and why.",
	SilenceUsage: true,
}

func init() {
	rootCmd.PersistentFlags().StringVar(&flagServer, "server",
		envOr("LOTO_SERVER", "http://localhost:8080"), "loto server URL")
	rootCmd.PersistentFlags().StringVar(&flagToken, "token",
		os.Getenv("LOTO_TOKEN"), "API bearer token (automation)")
}

// Execute runs the CLI.
func Execute() error {
	return rootCmd.Execute()
}

// newClient builds the client from the persistent flags.
func newClient() *client.Client {
	return &client.Client{BaseURL: flagServer, Token: flagToken}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
