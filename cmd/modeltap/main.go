// Command modeltap serves the Anthropic Messages API on this computer through the claude, codex, agy, and opencode CLIs.
package main

import (
	"os"

	"modeltap/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
