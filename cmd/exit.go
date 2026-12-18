package cmd

import (
	"errors"

	"github.com/the-maldridge/loto/client"
)

// Exit codes. A script that retries must be able to tell a busy fleet
// from a request that will never succeed, and both from a broken
// connection, without reading the message.
const (
	exitFailure    = 1 // anything else: the server is unreachable, the credential is wrong...
	exitRefused    = 3 // the acquisition was refused and waiting may change that
	exitImpossible = 4 // the acquisition was refused for a reason waiting cannot cure
)

// ExitCode is the process status for an error from Execute.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var refused *client.Refusals
	if errors.As(err, &refused) {
		if refused.Retryable() {
			return exitRefused
		}
		return exitImpossible
	}
	return exitFailure
}
