// Package cmd is the loto command line: one binary that serves the
// API and talks to it, reading cleanly as a series of instructions.
package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/the-maldridge/loto/client"
)

var (
	flagServer string
	flagToken  string
	flagUser   string
	flagPWFile string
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
	rootCmd.PersistentFlags().StringVar(&flagUser, "user",
		os.Getenv("LOTO_USER"), "sign in as this person (password from LOTO_PASSWORD, --password-file, or a prompt)")
	rootCmd.PersistentFlags().StringVar(&flagPWFile, "password-file",
		os.Getenv("LOTO_PASSWORD_FILE"), "file holding the password for --user")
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
	if flagUser != "" {
		if flagToken != "" {
			return nil, errors.New("--user and --token are different credentials; use one")
		}
		if flagCert != "" || flagKey != "" {
			return nil, errors.New("--user and --cert are different credentials; use one")
		}
		pw, err := password(flagUser)
		if err != nil {
			return nil, err
		}
		c.User, c.Password = flagUser, pw
	}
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

// password finds the password for user without ever taking it from the
// command line, where it would show in the process list and shell history:
// the environment, then a file, then a prompt on the terminal.
func password(user string) (string, error) {
	if pw := os.Getenv("LOTO_PASSWORD"); pw != "" {
		return pw, nil
	}
	if flagPWFile != "" {
		b, err := os.ReadFile(flagPWFile)
		if err != nil {
			return "", fmt.Errorf("password file: %w", err)
		}
		pw, _, _ := strings.Cut(string(b), "\n")
		if pw == "" {
			return "", fmt.Errorf("password file %s is empty", flagPWFile)
		}
		return pw, nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", errors.New("no password for --user: set LOTO_PASSWORD, give --password-file, or run from a terminal")
	}
	defer tty.Close()
	fmt.Fprintf(tty, "Password for %s: ", user)
	b, err := term.ReadPassword(int(tty.Fd()))
	fmt.Fprintln(tty)
	if err != nil {
		return "", fmt.Errorf("reading password: %w", err)
	}
	return string(b), nil
}
