// Package cmd is the loto command line: one binary that serves the
// API and talks to it, reading cleanly as a series of instructions.
package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/the-maldridge/loto/client"
)

var (
	flagServer string
	flagToken  string
	flagCert   string
	flagKey    string
	flagCA     string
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
	rootCmd.PersistentFlags().StringVar(&flagCert, "cert",
		os.Getenv("LOTO_CLIENT_CERT"), "host certificate file, with --key")
	rootCmd.PersistentFlags().StringVar(&flagKey, "key",
		os.Getenv("LOTO_CLIENT_KEY"), "host certificate key file")
	rootCmd.PersistentFlags().StringVar(&flagCA, "cacert",
		os.Getenv("LOTO_CA"), "authority that signed the server's certificate")
}

// Execute runs the CLI.
func Execute() error {
	return rootCmd.Execute()
}

// newClient builds the client from the persistent flags.
func newClient() (*client.Client, error) {
	c := &client.Client{BaseURL: flagServer, Token: flagToken}
	if flagCert == "" && flagKey == "" && flagCA == "" {
		return c, nil
	}
	// A certificate is only ever presented over TLS; sending the request
	// in the clear instead would fail with a puzzling 401.
	if !strings.HasPrefix(flagServer, "https://") {
		return nil, fmt.Errorf("certificates need an https server, not %q", flagServer)
	}
	var err error
	c.HTTP, err = client.TLSClient(flagCert, flagKey, flagCA)
	return c, err
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
