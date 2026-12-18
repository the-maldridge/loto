// Command loto is the lock-out/tag-out service: a server that holds
// the locks and a CLI that talks to it, in one binary.
package main

import (
	"fmt"
	"os"

	"github.com/the-maldridge/loto/cmd"
)

func main() {
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "loto:", err)
		os.Exit(cmd.ExitCode(err))
	}
}
